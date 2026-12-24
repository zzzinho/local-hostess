package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/store"
)

func newServer(t *testing.T) http.Handler {
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"), store.Options{Lease: time.Minute, TTL: time.Hour, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h, err := New(st, Config{CallerToken: "caller", WorkerToken: "worker"}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRequests(t *testing.T) {
	const job = `{"model":"m","prompt":"p"}`
	tests := []struct {
		name   string
		method string
		path   string
		token  string
		key    string
		body   string
		want   int
	}{
		{"호출자의 작업 등록", "POST", "/v1/jobs", "caller", "", job, 202},
		{"워커의 claim 은 작업이 없으면 204", "POST", "/v1/worker/claim", "worker", "", "", 204},
		{"워커 토큰의 ping 은 204", "GET", "/v1/worker/ping", "worker", "", "", 204},
		{"호출자 토큰의 ping 은 거절", "GET", "/v1/worker/ping", "caller", "", "", 401},
		{"토큰이 없으면 거절", "POST", "/v1/jobs", "", "", job, 401},
		{"워커 토큰의 작업 등록은 거절", "POST", "/v1/jobs", "worker", "", job, 401},
		{"호출자 토큰의 claim 은 거절", "POST", "/v1/worker/claim", "caller", "", "", 401},
		{"호출자 토큰의 finish 는 거절", "POST", "/v1/worker/jobs/x/finish", "caller", "", "", 401},
		{"지원하지 않는 옵션은 거절", "POST", "/v1/jobs", "caller", "", `{"model":"m","prompt":"p","temperature":1}`, 400},
		{"빈 프롬프트는 거절", "POST", "/v1/jobs", "caller", "", `{"model":"m","prompt":" "}`, 400},
		{"worker 를 명시한 등록", "POST", "/v1/jobs", "caller", "", `{"target":"worker","model":"m","prompt":"p"}`, 202},
		{"prompt 만 있는 session 작업 등록", "POST", "/v1/jobs", "caller", "", `{"target":"session","prompt":"p"}`, 202},
		{"session 작업의 model 은 거절", "POST", "/v1/jobs", "caller", "", `{"target":"session","prompt":"p","model":"m"}`, 400},
		{"session 작업의 system 은 거절", "POST", "/v1/jobs", "caller", "", `{"target":"session","prompt":"p","system":"s"}`, 400},
		{"session 작업의 json_schema 는 거절", "POST", "/v1/jobs", "caller", "", `{"target":"session","prompt":"p","json_schema":{}}`, 400},
		{"session 작업의 빈 프롬프트는 거절", "POST", "/v1/jobs", "caller", "", `{"target":"session","prompt":" "}`, 400},
		{"모르는 target 은 거절", "POST", "/v1/jobs", "caller", "", `{"target":"other","model":"m","prompt":"p"}`, 400},
		{"모르는 target 의 claim 은 거절", "POST", "/v1/worker/claim?target=other", "worker", "", "", 400},
		{"상한을 넘는 요청은 거절", "POST", "/v1/jobs", "caller", "", `{"model":"m","prompt":"` + strings.Repeat("a", maxRequestBody) + `"}`, 413},
		{"같은 키에 다른 내용은 거절", "POST", "/v1/jobs", "caller", "used", `{"model":"m","prompt":"other"}`, 409},
		{"현재 것이 아닌 임대 토큰의 finish 는 거절", "POST", "/v1/worker/jobs/x/finish", "worker", "", `{"lease_token":"old","outcome":{"kind":"success"}}`, 409},
		{"없는 작업 조회는 404", "GET", "/v1/jobs/none", "caller", "", "", 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newServer(t)
			do := func(method, path, token, key, body string) int {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				if token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
				}
				r.Header.Set("Idempotency-Key", key)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Code
			}
			if tt.key != "" {
				do("POST", "/v1/jobs", "caller", tt.key, job)
			}
			if got := do(tt.method, tt.path, tt.token, tt.key, tt.body); got != tt.want {
				t.Errorf("status = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestNewRequiresTokens(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"서로 다른 두 토큰", Config{"a", "b"}, false},
		{"호출자 토큰 없음", Config{"", "b"}, true},
		{"워커 토큰 없음", Config{"a", ""}, true},
		{"같은 토큰", Config{"a", "a"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(nil, tt.cfg, slog.New(slog.DiscardHandler))
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v", err)
			}
		})
	}
}
