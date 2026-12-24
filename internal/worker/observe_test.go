package worker

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/llm"
	"github.com/zzzinho/squidward/internal/server"
	"github.com/zzzinho/squidward/internal/store"
)

func TestObserve(t *testing.T) {
	tests := []struct {
		name      string
		token     string
		result    llm.Result
		cause     Cause
		reason    string
		ran       bool
		connected bool
	}{
		{name: "작업 중에는 작업 ID 를, 종료 뒤에는 종료를 알림", token: "w",
			result: llm.Result{Verdict: llm.Succeeded}, cause: CauseShutdown, reason: "워커 종료", ran: true, connected: true},
		{name: "로그아웃은 login", token: "w",
			result: llm.Result{Verdict: llm.LoggedOut, Reason: "logged out"}, cause: CauseLogin, reason: "logged out", ran: true, connected: true},
		{name: "claude 실행 불가는 runner", token: "w",
			result: llm.Result{Verdict: llm.Unavailable, Reason: "no claude"}, cause: CauseRunner, reason: "no claude", ran: true, connected: true},
		{name: "토큰 거절은 token", token: "wrong", cause: CauseToken, reason: "서버가 워커 토큰을 거절"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"), store.Options{Lease: time.Minute, TTL: time.Hour, MaxAttempts: 3})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			handler, err := server.New(st, server.Config{Callers: []server.Caller{{Name: "blog", Token: "c"}}, WorkerToken: "w"}, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(handler)
			defer srv.Close()
			id, err := st.Create(context.Background(), "blog", api.JobRequest{Model: "m", Prompt: "p"}, "")
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			var seen []Snapshot
			runner := runnerFunc(func(context.Context) llm.Result {
				if tt.result.Verdict == llm.Succeeded {
					stop()
				}
				return tt.result
			})
			w, err := New(Config{Server: srv.URL, Token: tt.token, Heartbeat: time.Hour, Timeout: time.Minute, RateLimitRest: time.Hour,
				Observe: func(s Snapshot) { seen = append(seen, s) }}, runner, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			w.Run(ctx)

			ran := false
			for _, s := range seen {
				ran = ran || s.State == api.Busy && s.JobID == id && !s.JobStarted.IsZero()
			}
			last := seen[len(seen)-1]
			if ran != tt.ran || last.State != api.Stopped || last.Cause != tt.cause || last.Reason != tt.reason ||
				last.Connected != tt.connected || last.JobID != "" {
				t.Errorf("ran = %v, last = %+v", ran, last)
			}
		})
	}
}
