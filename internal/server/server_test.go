package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/store"
)

var callers = []Caller{{"blog", "caller"}, {"report", "other"}}

func newServer(t *testing.T) http.Handler {
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"), store.Options{Lease: time.Minute, TTL: time.Hour, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h, err := New(st, Config{Callers: callers, WorkerToken: "worker"}, slog.New(slog.DiscardHandler))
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
		{"두 번째 호출자의 토큰으로 등록", "POST", "/v1/jobs", "other", "", job, 202},
		{"다른 호출자가 쓴 멱등 키와 다른 내용은 새 작업", "POST", "/v1/jobs", "other", "used", `{"model":"m","prompt":"other"}`, 202},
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
				// used 키는 blog 가 먼저 사용.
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
		{"호출자 둘과 워커 토큰", Config{callers, "w"}, false},
		{"호출자 없음", Config{nil, "w"}, true},
		{"워커 토큰 없음", Config{callers, ""}, true},
		{"두 번째 호출자의 토큰이 워커 토큰과 같음", Config{callers, "other"}, true},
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

func TestParseCallers(t *testing.T) {
	tests := []struct {
		name string
		spec string
		want []Caller
	}{
		{"이름=토큰 하나", "blog=abc", []Caller{{"blog", "abc"}}},
		{"쉼표로 여럿, 항목 둘레의 공백과 줄바꿈 무시", "blog=abc,\n report = def ", []Caller{{"blog", "abc"}, {"report", "def"}}},
		{"첫 \"=\" 에서만 나눠 base64 토큰 보존", "blog=a+b/c==", []Caller{{"blog", "a+b/c=="}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseCallers(tt.spec)
			if err != nil || !slices.Equal(got, tt.want) {
				t.Errorf("got %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

// 모든 토큰 자리에 secret 을 써서 오류 문구의 노출을 확인.
func TestParseCallersRejects(t *testing.T) {
	tests := []struct {
		name string
		spec string
		want string
	}{
		{"빈 설정", " ", "호출자 없음"},
		{"이름 없이 토큰만", "secret123", `1번째 항목: "=" 없음`},
		{"끝에 남은 쉼표", "blog=secret123,", `2번째 항목: "=" 없음`},
		{"빈 이름", "=secret123", "1번째 항목: 이름은"},
		{"이름에 공백", "my blog=secret123", "1번째 항목: 이름은"},
		{"32자를 넘는 이름 자리의 토큰", strings.Repeat("secret123", 4) + "=blog", "1번째 항목: 이름은"},
		{"빈 토큰", "blog=", "1번째 항목: 토큰 없음"},
		{"토큰 안의 공백", "blog=secret123 secret123", "1번째 항목: 토큰에 공백"},
		{"이름 중복", "blog=secret123,blog=secret456", "1번째와 2번째 항목의 이름 중복"},
		{"토큰 중복", "blog=secret123,report=secret123", "1번째와 2번째 항목의 토큰 중복"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseCallers(tt.spec)
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "secret") {
				t.Errorf("got %v, %v, want error with %q", got, err, tt.want)
			}
		})
	}
}

// 다른 호출자의 작업은 long poll 중에도 없는 작업과 상태 코드와 본문까지 같음.
func TestOtherCallersJobLooksMissing(t *testing.T) {
	h := newServer(t)
	do := func(method, path, token, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	_, created := do("POST", "/v1/jobs", "caller", `{"model":"m","prompt":"p"}`)
	var job api.Created
	if err := json.Unmarshal([]byte(created), &job); err != nil {
		t.Fatal(err)
	}
	missingCode, missing := do("GET", "/v1/jobs/none", "other", "")
	tests := []struct {
		name  string
		token string
		path  string
		code  int
	}{
		{"등록한 호출자는 조회 가능", "caller", "/v1/jobs/" + job.ID, 200},
		{"다른 호출자는 404", "other", "/v1/jobs/" + job.ID, 404},
		{"다른 호출자의 long poll 은 기다리지 않고 404", "other", "/v1/jobs/" + job.ID + "?wait=30", 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			code, body := do("GET", tt.path, tt.token, "")
			if code != tt.code || time.Since(start) > 5*time.Second {
				t.Fatalf("got %d %s after %s", code, body, time.Since(start))
			}
			if tt.code == 404 && (code != missingCode || body != missing) {
				t.Errorf("distinguishable from a missing job: %d %q, want %d %q", code, body, missingCode, missing)
			}
		})
	}
}
