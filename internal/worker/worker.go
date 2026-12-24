// Package worker 는 서버에서 작업을 가져와 llm.Runner 로 실행하는 루프. 포트를 열지 않음.
package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/zzzinho/local-hostess/internal/api"
	"github.com/zzzinho/local-hostess/internal/llm"
)

const (
	claimWait  = 30 * time.Second
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

var (
	errUnauthorized = errors.New("서버가 워커 토큰을 거절")
	errLeaseLost    = errors.New("lease lost")
)

type Config struct {
	Server        string
	Token         string
	Heartbeat     time.Duration
	Timeout       time.Duration
	RateLimitRest time.Duration
}

type Worker struct {
	cfg    Config
	runner llm.Runner
	log    *slog.Logger
}

func New(cfg Config, runner llm.Runner, log *slog.Logger) (*Worker, error) {
	if cfg.Server == "" || cfg.Token == "" {
		return nil, errors.New("server URL and worker token are required")
	}
	if cfg.Heartbeat <= 0 || cfg.Timeout <= 0 || cfg.RateLimitRest <= 0 {
		return nil, errors.New("heartbeat, timeout and rate limit rest must be positive")
	}
	cfg.Server = strings.TrimRight(cfg.Server, "/")
	return &Worker{cfg: cfg, runner: runner, log: log}, nil
}

// Run 은 ctx 가 끝나면 nil, 워커가 더는 일할 수 없으면 이유를 담은 오류를 반환.
func (w *Worker) Run(ctx context.Context) error {
	backoff := minBackoff
	for ctx.Err() == nil {
		claim, err := w.claim(ctx)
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
		result := w.handle(ctx, claim)
		switch result.Verdict {
		case llm.LoggedOut, llm.Unavailable:
			return errors.New(result.Reason)
		case llm.RateLimited:
			w.log.Warn("rate limited, resting", "for", w.cfg.RateLimitRest)
			sleep(ctx, w.cfg.RateLimitRest)
		}
	}
	return nil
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
