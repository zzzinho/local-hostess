// Package worker 는 서버에서 작업을 가져와 llm.Runner 로 실행하는 루프. 포트를 열지 않음.
package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/llm"
)

const (
	claimWait  = 30 * time.Second
	minBackoff = time.Second
	maxBackoff = 30 * time.Second

	// statusInterval 은 long poll 과 같은 간격. store.WorkerTimeout 보다 짧아야 함.
	statusInterval = 30 * time.Second
	// describeInterval 은 로그인 만료 시각을 다시 읽는 간격.
	describeInterval = 10 * time.Minute
	statusTimeout    = 10 * time.Second
)

var (
	errUnauthorized = errors.New("서버가 워커 토큰을 거절")
	errLeaseLost    = errors.New("lease lost")
)

// Cause 는 일하지 않는 까닭의 분류.
type Cause string

const (
	CauseShutdown  Cause = "shutdown"
	CauseToken     Cause = "token"
	CauseLogin     Cause = "login"
	CauseRunner    Cause = "runner"
	CauseRateLimit Cause = "rate_limit"
)

// Snapshot 은 이 머신에 남기는 워커 상태. 토큰, 프롬프트, 결과, 계정 정보 없음.
type Snapshot struct {
	State      api.WorkerState `json:"state"`
	Cause      Cause           `json:"cause,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Until      time.Time       `json:"until,omitzero"`
	JobID      string          `json:"job_id,omitempty"`
	JobStarted time.Time       `json:"job_started_at,omitzero"`
	// Connected 는 서버에 보낸 마지막 요청의 성공 여부.
	Connected      bool      `json:"connected"`
	Version        string    `json:"version"`
	RunnerVersion  string    `json:"runner_version,omitempty"`
	LoginExpiresAt time.Time `json:"login_expires_at,omitzero"`
}

// Version 은 빌드 정보의 모듈 버전.
func Version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}

type Config struct {
	// Observe 는 상태가 바뀔 때마다 호출. 호출은 겹치지 않음.
	Observe func(Snapshot)

	// Name 은 관리자 화면에 보이는 워커 이름.
	Name          string
	Server        string
	Token         string
	Heartbeat     time.Duration
	Timeout       time.Duration
	RateLimitRest time.Duration
}

type stopError struct {
	cause  Cause
	reason string
}

func (e *stopError) Error() string { return e.reason }

type Worker struct {
	cfg    Config
	runner llm.Runner
	log    *slog.Logger

	mu       sync.Mutex
	status   api.WorkerStatus
	snapshot Snapshot
	observed Snapshot
	// unsent 는 마지막 보고가 실패했다는 표시.
	unsent bool
	// sending 은 보고를 직렬화해 옛 상태가 새 상태를 덮지 않게 함.
	sending sync.Mutex
}

func New(cfg Config, runner llm.Runner, log *slog.Logger) (*Worker, error) {
	if cfg.Server == "" || cfg.Token == "" {
		return nil, errors.New("server URL and worker token are required")
	}
	if cfg.Heartbeat <= 0 || cfg.Timeout <= 0 || cfg.RateLimitRest <= 0 {
		return nil, errors.New("heartbeat, timeout and rate limit rest must be positive")
	}
	cfg.Server = strings.TrimRight(cfg.Server, "/")
	status := api.WorkerStatus{ID: rand.Text(), Name: cfg.Name, Version: Version(), State: api.Idle}
	w := &Worker{cfg: cfg, runner: runner, log: log, status: status}
	w.snapshot = Snapshot{State: api.Idle, Version: status.Version}
	return w, nil
}

// update 는 상태를 바꾸고, 바뀐 것이 있으면 Observe 에 전달.
func (w *Worker) update(change func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	change()
	if w.cfg.Observe != nil && w.snapshot != w.observed {
		w.observed = w.snapshot
		w.cfg.Observe(w.snapshot)
	}
}

func (w *Worker) connected(err error) {
	w.update(func() { w.snapshot.Connected = err == nil })
}

// Run 은 ctx 가 끝나면 nil, 워커가 더는 일할 수 없으면 이유를 담은 오류를 반환.
func (w *Worker) Run(ctx context.Context) error {
	w.update(func() {})
	w.describe(ctx)
	w.announce(ctx)

	tickCtx, stopTick := context.WithCancel(ctx)
	ticked := make(chan struct{})
	go func() {
		defer close(ticked)
		w.tick(tickCtx)
	}()

	err := w.loop(ctx)

	stopTick()
	<-ticked
	cause, reason := CauseShutdown, "워커 종료"
	var stopped *stopError
	switch {
	case errors.Is(err, errUnauthorized):
		cause, reason = CauseToken, err.Error()
	case errors.As(err, &stopped):
		cause, reason = stopped.cause, stopped.reason
	}
	w.setState(api.Stopped, time.Time{}, cause, reason)
	if cause != CauseToken {
		w.announce(context.WithoutCancel(ctx))
	}
	return err
}

func (w *Worker) loop(ctx context.Context) error {
	backoff := minBackoff
	for ctx.Err() == nil {
		if w.pending() {
			w.announce(ctx)
		}
		claim, err := w.claim(ctx)
		if ctx.Err() == nil {
			w.connected(err)
		}
		if errors.Is(err, errUnauthorized) {
			return err
		}
		if err != nil {
			if ctx.Err() == nil {
				w.log.Warn("claim failed", "error", err, "retry_in", backoff)
				sleep(ctx, backoff)
				backoff = min(backoff*2, maxBackoff)
			}
			continue
		}
		backoff = minBackoff
		if claim == nil {
			continue
		}
		w.update(func() { w.snapshot.JobID, w.snapshot.JobStarted = claim.ID, time.Now() })
		w.setState(api.Busy, time.Time{}, "", "")
		w.announce(ctx)
		result := w.handle(ctx, claim)
		w.update(func() { w.snapshot.JobID, w.snapshot.JobStarted = "", time.Time{} })
		switch result.Verdict {
		case llm.LoggedOut:
			return &stopError{CauseLogin, result.Reason}
		case llm.Unavailable:
			return &stopError{CauseRunner, result.Reason}
		case llm.RateLimited:
			w.log.Warn("rate limited, resting", "for", w.cfg.RateLimitRest)
			w.setState(api.Resting, time.Now().Add(w.cfg.RateLimitRest), CauseRateLimit, result.Reason)
			w.announce(ctx)
			sleep(ctx, w.cfg.RateLimitRest)
		}
		w.setState(api.Idle, time.Time{}, "", "")
		w.announce(ctx)
	}
	return nil
}

// tick 은 실행 중이거나 쉬는 동안에도 접속 시각과 상태를 갱신.
func (w *Worker) tick(ctx context.Context) {
	status := time.NewTicker(statusInterval)
	defer status.Stop()
	describe := time.NewTicker(describeInterval)
	defer describe.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-describe.C:
			w.describe(ctx)
		case <-status.C:
		}
		w.announce(ctx)
	}
}

func (w *Worker) describe(ctx context.Context) {
	info := w.runner.Describe(ctx)
	w.update(func() {
		w.status.RunnerVersion = info.Version
		w.status.LoginExpiresAt = optional(info.LoginExpiresAt)
		w.snapshot.RunnerVersion, w.snapshot.LoginExpiresAt = info.Version, info.LoginExpiresAt
	})
}

// setState 의 reason 은 서버에 보고하는 문구. 한도 초과의 문구는 claude 출력이라 이 머신의 상태에는 남기지 않음.
func (w *Worker) setState(state api.WorkerState, until time.Time, cause Cause, reason string) {
	w.update(func() {
		w.status.State, w.status.Until, w.status.Reason = state, optional(until), reason
		if cause == CauseRateLimit {
			reason = "한도 초과"
		}
		w.snapshot.State, w.snapshot.Until, w.snapshot.Cause, w.snapshot.Reason = state, until, cause, reason
	})
}

func (w *Worker) pending() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.unsent
}

// announce 는 현재 상태를 서버에 보고. 실패는 작업 처리를 막지 않음.
func (w *Worker) announce(ctx context.Context) {
	w.sending.Lock()
	defer w.sending.Unlock()
	w.mu.Lock()
	status := w.status
	w.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	_, err := w.post(ctx, "/v1/worker/status", status, nil)
	w.mu.Lock()
	w.unsent = err != nil
	w.mu.Unlock()
	if !errors.Is(ctx.Err(), context.Canceled) {
		w.connected(err)
	}
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		w.log.Warn("status report failed", "error", err)
	}
}

func optional(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// handle 은 작업 하나를 실행하고 보고.
func (w *Worker) handle(ctx context.Context, claim *api.Claim) llm.Result {
	start := time.Now()
	w.log.Info("job started", "job", claim.ID, "model", claim.Request.Model)

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	// 종료 중에도 보고를 마칠 때까지 임대 유지.
	reportCtx, stopReport := context.WithCancel(context.WithoutCancel(ctx))
	defer stopReport()
	go w.heartbeat(reportCtx, claim, cancelRun)

	timeoutCtx, cancelTimeout := context.WithTimeout(runCtx, w.cfg.Timeout)
	result := w.runner.Run(timeoutCtx, claim.Request)
	cancelTimeout()

	log := w.log.With("job", claim.ID, "model", claim.Request.Model, "verdict", result.Verdict,
		"duration", time.Since(start).Round(time.Millisecond),
		"input_tokens", result.InputTokens, "output_tokens", result.OutputTokens)
	if errors.Is(context.Cause(runCtx), errLeaseLost) {
		log.Warn("lease lost, result discarded")
		return result
	}
	outcome := outcomeOf(result)
	if ctx.Err() != nil && result.Verdict != llm.Succeeded {
		outcome = api.Outcome{Kind: api.WorkerError, Reason: "워커 종료"}
	}
	outcome.InputTokens, outcome.OutputTokens = result.InputTokens, result.OutputTokens
	if err := w.report(reportCtx, claim, outcome); err != nil {
		log.Error("report failed", "error", err)
		return result
	}
	log.Info("job reported", "outcome", outcome.Kind)
	return result
}

func outcomeOf(r llm.Result) api.Outcome {
	switch r.Verdict {
	case llm.Succeeded:
		return api.Outcome{Kind: api.Success, Result: r.Output, StructuredOutput: r.StructuredOutput}
	case llm.TaskFailed:
		return api.Outcome{Kind: api.TaskError, Reason: r.Reason}
	case llm.LoggedOut, llm.Unavailable, llm.RateLimited:
		return api.Outcome{Kind: api.WorkerError, Reason: r.Reason}
	default:
		return api.Outcome{Kind: api.TransientError, Reason: r.Reason}
	}
}

func (w *Worker) heartbeat(ctx context.Context, claim *api.Claim, cancelRun context.CancelCauseFunc) {
	ticker := time.NewTicker(w.cfg.Heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// 멈춘 요청 하나가 다음 하트비트를 막아 임대를 잃지 않도록 간격만큼만 대기.
		reqCtx, cancel := context.WithTimeout(ctx, w.cfg.Heartbeat)
		_, err := w.post(reqCtx, "/v1/worker/jobs/"+claim.ID+"/heartbeat", api.Heartbeat{LeaseToken: claim.LeaseToken}, nil)
		cancel()
		if errors.Is(err, errLeaseLost) {
			cancelRun(errLeaseLost)
			return
		}
		if err != nil && ctx.Err() == nil {
			w.log.Warn("heartbeat failed", "job", claim.ID, "error", err)
		}
	}
}

// report 는 쓴 사용량을 버리지 않도록 일시적인 전송 실패를 재시도.
func (w *Worker) report(ctx context.Context, claim *api.Claim, outcome api.Outcome) error {
	body := api.Finish{LeaseToken: claim.LeaseToken, Outcome: outcome}
	backoff := minBackoff
	for attempt := 1; ; attempt++ {
		_, err := w.post(ctx, "/v1/worker/jobs/"+claim.ID+"/finish", body, nil)
		if err == nil || errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) || attempt == 4 {
			return err
		}
		sleep(ctx, backoff)
		backoff *= 2
	}
}

func (w *Worker) claim(ctx context.Context) (*api.Claim, error) {
	var claim api.Claim
	code, err := w.post(ctx, fmt.Sprintf("/v1/worker/claim?wait=%d", int(claimWait.Seconds())), nil, &claim)
	if err != nil || code == http.StatusNoContent {
		return nil, err
	}
	return &claim, nil
}

func (w *Worker) post(ctx context.Context, path string, in, out any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, claimWait+15*time.Second)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.Server+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+w.cfg.Token)
	// ID 는 New 이후 불변.
	req.Header.Set(api.WorkerHeader, w.status.ID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return resp.StatusCode, errUnauthorized
	case resp.StatusCode == http.StatusConflict:
		return resp.StatusCode, errLeaseLost
	case resp.StatusCode >= 300:
		return resp.StatusCode, fmt.Errorf("server responded %s", resp.Status)
	case out != nil && resp.StatusCode == http.StatusOK:
		return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, nil
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
