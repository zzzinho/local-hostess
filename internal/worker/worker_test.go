package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/llm"
	"github.com/zzzinho/squidward/internal/server"
	"github.com/zzzinho/squidward/internal/store"
)

type runnerFunc func(context.Context) llm.Result

func (f runnerFunc) Run(ctx context.Context, _ api.JobRequest) llm.Result { return f(ctx) }

func (f runnerFunc) Describe(context.Context) llm.Info { return llm.Info{Version: "fake 1"} }

func always(r llm.Result) runnerFunc { return func(context.Context) llm.Result { return r } }

func TestRun(t *testing.T) {
	// stop 은 워커를 외부에서 끝낸 상황.
	tests := []struct {
		name    string
		runner  func(stop context.CancelFunc) runnerFunc
		status  api.Status
		reason  string
		wantErr bool
	}{
		{
			name: "성공 결과 보고",
			runner: func(stop context.CancelFunc) runnerFunc {
				return func(context.Context) llm.Result { stop(); return llm.Result{Verdict: llm.Succeeded, Output: "ok"} }
			},
			status: api.Succeeded,
		},
		{
			name: "로그아웃이면 작업을 반납하고 오류로 종료",
			runner: func(context.CancelFunc) runnerFunc {
				return always(llm.Result{Verdict: llm.LoggedOut, Reason: "logged out"})
			},
			status: api.Queued, reason: "logged out", wantErr: true,
		},
		{
			name: "한도 초과면 작업을 반납하고 휴식",
			runner: func(stop context.CancelFunc) runnerFunc {
				return func(context.Context) llm.Result {
					time.AfterFunc(200*time.Millisecond, stop)
					return llm.Result{Verdict: llm.RateLimited, Reason: "429"}
				}
			},
			status: api.Queued, reason: "429",
		},
		{
			name: "실행 중 종료 신호를 받으면 작업을 반납",
			runner: func(stop context.CancelFunc) runnerFunc {
				return func(ctx context.Context) llm.Result {
					stop()
					<-ctx.Done()
					return llm.Result{Verdict: llm.Transient, Reason: "killed"}
				}
			},
			status: api.Queued, reason: "워커 종료",
		},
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
			w, err := New(Config{Server: srv.URL, Token: "w", Heartbeat: time.Hour, Timeout: time.Minute, RateLimitRest: time.Hour},
				tt.runner(stop), slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			if err := w.Run(ctx); (err != nil) != tt.wantErr {
				t.Fatalf("Run() = %v", err)
			}
			job, err := st.Get(context.Background(), "blog", id)
			if err != nil {
				t.Fatal(err)
			}
			if job.Status != tt.status || job.Reason != tt.reason {
				t.Errorf("job = (%s, %q), want (%s, %q)", job.Status, job.Reason, tt.status, tt.reason)
			}
		})
	}
}

// 워커의 자기 보고와 시도 이력이 서버에 남는지 확인.
func TestRunReports(t *testing.T) {
	tests := []struct {
		name   string
		result llm.Result
		reason string
		kind   api.OutcomeKind
	}{
		{"로그아웃 워커는 멈춘 이유를 남김", llm.Result{Verdict: llm.LoggedOut, Reason: "logged out"}, "logged out", api.WorkerError},
		{"종료한 워커는 토큰 수를 남기고 멈춤", llm.Result{Verdict: llm.Succeeded, InputTokens: 7, OutputTokens: 3}, "워커 종료", api.Success},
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
			runner := runnerFunc(func(context.Context) llm.Result {
				if tt.result.Verdict == llm.Succeeded {
					stop()
				}
				return tt.result
			})
			w, err := New(Config{Name: "box", Server: srv.URL, Token: "w", Heartbeat: time.Hour, Timeout: time.Minute, RateLimitRest: time.Hour},
				runner, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			w.Run(ctx)

			o, err := st.Overview(context.Background())
			if err != nil || len(o.Workers) != 1 {
				t.Fatalf("workers = %+v, %v", o.Workers, err)
			}
			got := o.Workers[0]
			if got.Name != "box" || got.State != api.Stopped || got.Reason != tt.reason || got.RunnerVersion != "fake 1" {
				t.Errorf("worker = %+v", got)
			}
			d, err := st.Detail(context.Background(), id)
			if err != nil || len(d.History) != 1 {
				t.Fatalf("history = %+v, %v", d.History, err)
			}
			a := d.History[0]
			if a.WorkerName != "box" || a.Kind != tt.kind || a.InputTokens != tt.result.InputTokens || a.OutputTokens != tt.result.OutputTokens {
				t.Errorf("attempt = %+v", a)
			}
		})
	}
}

func TestHeartbeatSurvivesStalledRequest(t *testing.T) {
	var claims, beats atomic.Int32
	second := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/worker/claim", func(rw http.ResponseWriter, _ *http.Request) {
		if claims.Add(1) > 1 {
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(rw).Encode(api.Claim{ID: "j", LeaseToken: "l"})
	})
	mux.HandleFunc("POST /v1/worker/jobs/j/heartbeat", func(rw http.ResponseWriter, r *http.Request) {
		// 본문을 읽어야 클라이언트의 연결 종료가 감지됨.
		var hb api.Heartbeat
		json.NewDecoder(r.Body).Decode(&hb)
		switch beats.Add(1) {
		case 1:
			<-r.Context().Done()
		case 2:
			close(second)
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/worker/jobs/j/finish", func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	runner := runnerFunc(func(context.Context) llm.Result {
		defer stop()
		select {
		case <-second:
		case <-time.After(5 * time.Second):
			t.Error("첫 요청이 멈춘 뒤 다음 하트비트 없음")
		}
		return llm.Result{Verdict: llm.Succeeded}
	})
	w, err := New(Config{Server: srv.URL, Token: "w", Heartbeat: 50 * time.Millisecond, Timeout: time.Minute, RateLimitRest: time.Hour},
		runner, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Run(ctx); err != nil {
		t.Fatal(err)
	}
}
