package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
)

const blog, report api.Caller = "blog", "report"

type harness struct {
	t      *testing.T
	s      *Store
	now    time.Time
	id     string
	leases []string
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"), Options{
		Lease: 2 * time.Minute, TTL: 24 * time.Hour, MaxAttempts: 3,
		Now: func() time.Time { return h.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h.s = s
	h.id, err = s.Create(context.Background(), blog, api.JobRequest{Model: "m", Prompt: "p"}, "")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

type step func(*harness)

func claim(h *harness) {
	c, _, err := h.s.Claim(context.Background(), api.TargetWorker, "", "")
	if err != nil || c == nil {
		h.t.Fatalf("claim: %v, %v", c, err)
	}
	h.leases = append(h.leases, c.LeaseToken)
}

func noClaim(h *harness) {
	c, _, err := h.s.Claim(context.Background(), api.TargetWorker, "", "")
	if err != nil || c != nil {
		h.t.Fatalf("expected nothing to claim: %v, %v", c, err)
	}
}

func advance(d time.Duration) step { return func(h *harness) { h.now = h.now.Add(d) } }

// finish 의 lease 는 몇 번째 claim 의 토큰인지를 지정.
func finish(lease int, kind api.OutcomeKind, want error) step {
	return func(h *harness) {
		_, err := h.s.Finish(context.Background(), h.id, h.leases[lease], api.Outcome{Kind: kind, Result: "r", Reason: "why"})
		if !errors.Is(err, want) {
			h.t.Fatalf("finish: got %v, want %v", err, want)
		}
	}
}

func heartbeat(lease int, want error) step {
	return func(h *harness) {
		if err := h.s.Heartbeat(context.Background(), h.id, h.leases[lease]); !errors.Is(err, want) {
			h.t.Fatalf("heartbeat: got %v, want %v", err, want)
		}
	}
}

func TestTransitions(t *testing.T) {
	const lease = 2 * time.Minute
	tests := []struct {
		name     string
		steps    []step
		status   api.Status
		reason   string
		attempts int
	}{
		{"성공 보고는 succeeded", []step{claim, finish(0, api.Success, nil)}, api.Succeeded, "", 0},
		{"작업 오류는 바로 failed", []step{claim, finish(0, api.TaskError, nil), noClaim}, api.Failed, "why", 0},
		{"일시 오류는 시도를 차감하고 queued", []step{claim, finish(0, api.TransientError, nil)}, api.Queued, "why", 1},
		{"일시 오류 3회는 failed", []step{
			claim, finish(0, api.TransientError, nil),
			claim, finish(1, api.TransientError, nil),
			claim, finish(2, api.TransientError, nil), noClaim,
		}, api.Failed, "3회 시도 소진: why", 3},
		{"워커 오류는 횟수와 무관하게 차감 없이 queued", []step{
			claim, finish(0, api.WorkerError, nil),
			claim, finish(1, api.WorkerError, nil),
			claim, finish(2, api.WorkerError, nil),
			claim, finish(3, api.WorkerError, nil),
		}, api.Queued, "why", 0},
		{"임대 중인 작업은 다시 가져갈 수 없음", []step{claim, noClaim}, api.Running, "", 0},
		{"하트비트는 임대를 연장", []step{claim, advance(lease - time.Second), heartbeat(0, nil), advance(lease - time.Second), noClaim, finish(0, api.Success, nil)}, api.Succeeded, "", 0},
		{"임대 만료는 시도를 차감하고 queued", []step{claim, advance(lease)}, api.Queued, "임대 만료", 1},
		{"임대 만료 3회는 failed", []step{claim, advance(lease), claim, advance(lease), claim, advance(lease), noClaim}, api.Failed, "3회 시도 소진: 임대 만료", 3},
		{"임대가 끝난 뒤의 완료는 거절", []step{claim, advance(lease), finish(0, api.Success, ErrLeaseLost)}, api.Queued, "임대 만료", 1},
		{"늦은 워커의 완료와 하트비트는 새 임대를 덮지 못함", []step{claim, advance(lease), claim, finish(0, api.Success, ErrLeaseLost), heartbeat(0, ErrLeaseLost), finish(1, api.Success, nil)}, api.Succeeded, "", 1},
		{"queued 작업은 24시간 뒤 만료", []step{advance(24 * time.Hour), noClaim}, api.Failed, "expired", 0},
		{"running 작업은 만료 대상이 아님", []step{advance(24*time.Hour - time.Second), claim, advance(time.Minute), finish(0, api.Success, nil)}, api.Succeeded, "", 0},
		{"만료 시각이 지난 작업의 반납은 failed(expired)", []step{advance(24*time.Hour - time.Second), claim, advance(time.Minute), finish(0, api.WorkerError, nil)}, api.Failed, "expired", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			for _, s := range tt.steps {
				s(h)
			}
			job, err := h.s.Get(context.Background(), blog, h.id)
			if err != nil {
				t.Fatal(err)
			}
			var attempts int
			if err := h.s.db.QueryRow(`SELECT attempts FROM jobs WHERE id = ?`, h.id).Scan(&attempts); err != nil {
				t.Fatal(err)
			}
			if job.Status != tt.status || job.Reason != tt.reason || attempts != tt.attempts {
				t.Errorf("got (%s, %q, %d), want (%s, %q, %d)", job.Status, job.Reason, attempts, tt.status, tt.reason, tt.attempts)
			}
		})
	}
}

func TestCreateIdempotency(t *testing.T) {
	first := api.JobRequest{Model: "m", Prompt: "p"}
	tests := []struct {
		name    string
		caller  api.Caller
		key     string
		req     api.JobRequest
		sameID  bool
		wantErr error
	}{
		{"같은 키와 같은 내용은 같은 ID", blog, "k", first, true, nil},
		{"키가 없으면 매번 새 작업", blog, "", first, false, nil},
		{"다른 키는 새 작업", blog, "other", first, false, nil},
		{"생략한 target 과 worker 는 같은 요청", blog, "k", api.JobRequest{Target: api.TargetWorker, Model: "m", Prompt: "p"}, true, nil},
		{"다른 호출자의 같은 키와 같은 내용은 새 작업", report, "k", first, false, nil},
		{"다른 호출자의 같은 키와 다른 내용도 새 작업", report, "k", api.JobRequest{Model: "m", Prompt: "q"}, false, nil},
		{"같은 키에 다른 내용은 거절", blog, "k", api.JobRequest{Model: "m", Prompt: "q"}, false, ErrKeyConflict},
		{"같은 키에 다른 target 은 거절", blog, "k", api.JobRequest{Target: api.TargetSession, Model: "m", Prompt: "p"}, false, ErrKeyConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			id, err := h.s.Create(context.Background(), blog, first, "k")
			if err != nil {
				t.Fatal(err)
			}
			got, err := h.s.Create(context.Background(), tt.caller, tt.req, tt.key)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && (got == id) != tt.sameID {
				t.Errorf("same id = %v, want %v", got == id, tt.sameID)
			}
		})
	}
}

func TestClaimByTarget(t *testing.T) {
	// harness 의 첫 작업은 더 오래된 worker 작업.
	tests := []struct {
		name   string
		queued []api.Target
		claim  api.Target
		want   api.Target
	}{
		{"생략한 target 은 worker 작업", nil, api.TargetWorker, api.TargetWorker},
		{"세션은 더 오래된 worker 작업을 건너뜀", []api.Target{api.TargetSession}, api.TargetSession, api.TargetSession},
		{"세션은 worker 작업만 있으면 빈손", nil, api.TargetSession, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			for _, target := range tt.queued {
				if _, err := h.s.Create(context.Background(), blog, api.JobRequest{Target: target, Prompt: "p"}, ""); err != nil {
					t.Fatal(err)
				}
			}
			c, _, err := h.s.Claim(context.Background(), tt.claim, "", "")
			if err != nil {
				t.Fatal(err)
			}
			var got api.Target
			if c != nil {
				got = c.Request.Target
			}
			if got != tt.want {
				t.Errorf("claimed target = %q, want %q", got, tt.want)
			}
		})
	}
}
