package admin

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/server"
	"github.com/zzzinho/squidward/internal/store"
)

const evil = `<script>alert("x")</script>`

type harness struct {
	t      *testing.T
	st     *store.Store
	h      http.Handler
	now    time.Time
	cookie *http.Cookie
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	now := func() time.Time { return h.now }
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"), store.Options{Lease: time.Minute, TTL: time.Hour, MaxAttempts: 3, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h.st = st
	h.h, err = New(st, Config{Token: "admin", WorkerToken: "worker", Now: now}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// do 는 로그인했다면 세션 쿠키를 싣는 요청. header 는 이름과 값의 쌍.
func (h *harness) do(method, path string, form url.Values, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	if h.cookie != nil {
		r.AddCookie(h.cookie)
	}
	w := httptest.NewRecorder()
	h.h.ServeHTTP(w, r)
	return w
}

func (h *harness) login() {
	w := h.do("POST", "/login", url.Values{"token": {"admin"}})
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 {
		h.t.Fatalf("login: %d %v", w.Code, cookies)
	}
	h.cookie = cookies[0]
}

// job 은 지정한 상태의 작업을 하나 만듦.
func (h *harness) job(status api.Status, req api.JobRequest, result, reason string) string {
	ctx := context.Background()
	id, err := h.st.Create(ctx, "blog", req, "")
	if err != nil {
		h.t.Fatal(err)
	}
	if status == api.Queued {
		return id
	}
	claim, _, err := h.st.Claim(ctx, cmp.Or(req.Target, api.TargetWorker), "", "w1")
	if err != nil || claim.ID != id {
		h.t.Fatalf("claim: %v %v", claim, err)
	}
	if status == api.Running {
		return id
	}
	kind := api.Success
	if status == api.Failed {
		kind = api.TaskError
	}
	if _, err := h.st.Finish(ctx, id, claim.LeaseToken, api.Outcome{Kind: kind, Result: result, Reason: reason}); err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *harness) status(id string) api.Status {
	job, err := h.st.Get(context.Background(), "blog", id)
	if err != nil {
		h.t.Fatal(err)
	}
	return job.Status
}

var request = api.JobRequest{Model: "m", Prompt: "p"}

func TestNewRequiresDistinctToken(t *testing.T) {
	tests := []struct {
		name    string
		token   string
		wantErr bool
	}{
		{"워커 토큰과 다른 관리자 토큰", "admin", false},
		{"관리자 토큰 없음", "", true},
		{"워커 토큰과 같음", "worker", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(nil, Config{Token: tt.token, WorkerToken: "worker"}, slog.New(slog.DiscardHandler))
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestRequiresLogin(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		cookie string
	}{
		{"개요", "GET", "/", ""},
		{"작업 목록", "GET", "/jobs", ""},
		{"작업 상세", "GET", "/jobs/{id}", ""},
		{"본문 전체 보기", "GET", "/jobs/{id}/raw/prompt", ""},
		{"작업 취소", "POST", "/jobs/{id}/cancel", ""},
		{"작업 다시 실행", "POST", "/jobs/{id}/retry", ""},
		{"API 키 목록", "GET", "/keys", ""},
		{"API 키 발급", "POST", "/keys", ""},
		{"API 키 폐기", "POST", "/keys/{key}/revoke", ""},
		{"지어낸 세션 ID", "POST", "/jobs/{id}/cancel", "forged"},
		{"관리자 토큰을 그대로 넣은 쿠키", "GET", "/", "admin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			id := h.job(api.Queued, api.JobRequest{Model: "m", Prompt: "secret-prompt"}, "", "")
			if tt.cookie != "" {
				h.cookie = &http.Cookie{Name: sessionCookie, Value: tt.cookie}
			}
			issued, err := h.st.IssueKey(context.Background(), "blog")
			if err != nil {
				t.Fatal(err)
			}
			path := strings.NewReplacer("{id}", id, "{key}", issued.ID).Replace(tt.path)
			w := h.do(tt.method, path, url.Values{"name": {"intruder"}})
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" || strings.Contains(w.Body.String(), "secret-prompt") {
				t.Errorf("got %d %q %q", w.Code, w.Header().Get("Location"), w.Body)
			}
			if got := h.status(id); got != api.Queued {
				t.Errorf("job status = %s", got)
			}
			keys, err := h.st.Keys(context.Background())
			if err != nil || len(keys) != 1 || !keys[0].RevokedAt.IsZero() {
				t.Errorf("keys changed: %+v %v", keys, err)
			}
		})
	}
}

func TestLogin(t *testing.T) {
	tests := []struct {
		name   string
		token  string
		header []string
		ok     bool
		secure bool
	}{
		{name: "관리자 토큰은 세션 발급", token: "admin", ok: true},
		{name: "TLS 를 끝낸 프록시 뒤에서는 Secure 쿠키", token: "admin", header: []string{"X-Forwarded-Proto", "https"}, ok: true, secure: true},
		{name: "발급한 API 키로는 로그인 거절", token: "{key}"},
		{name: "워커 토큰은 거절", token: "worker"},
		{name: "빈 토큰은 거절", token: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			issued, err := h.st.IssueKey(context.Background(), "blog")
			if err != nil {
				t.Fatal(err)
			}
			token := strings.ReplaceAll(tt.token, "{key}", issued.Secret)
			w := h.do("POST", "/login", url.Values{"token": {token}}, tt.header...)
			cookies := w.Result().Cookies()
			if !tt.ok {
				if w.Code != http.StatusUnauthorized || len(cookies) != 0 {
					t.Errorf("got %d %v", w.Code, cookies)
				}
				return
			}
			if w.Code != http.StatusSeeOther || len(cookies) != 1 {
				t.Fatalf("got %d %v", w.Code, cookies)
			}
			c := cookies[0]
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Secure != tt.secure || strings.Contains(c.Value, token) {
				t.Errorf("cookie = %+v", c)
			}
		})
	}
}

func TestSessionEnds(t *testing.T) {
	tests := []struct {
		name string
		then func(*harness)
		code int
	}{
		{"12시간 전까지 유효", func(h *harness) { h.now = h.now.Add(sessionTTL - time.Second) }, http.StatusOK},
		{"12시간 뒤 만료", func(h *harness) { h.now = h.now.Add(sessionTTL) }, http.StatusSeeOther},
		{"로그아웃한 세션은 거절", func(h *harness) { h.do("POST", "/logout", nil) }, http.StatusSeeOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			tt.then(h)
			if w := h.do("GET", "/", nil); w.Code != tt.code {
				t.Errorf("status = %d, want %d", w.Code, tt.code)
			}
		})
	}
}

func TestCrossOrigin(t *testing.T) {
	tests := []struct {
		name    string
		header  []string
		allowed bool
	}{
		{"같은 출처의 POST", []string{"Sec-Fetch-Site", "same-origin"}, true},
		{"Origin 이 Host 와 같은 POST", []string{"Origin", "http://example.com"}, true},
		{"다른 사이트의 POST", []string{"Sec-Fetch-Site", "cross-site"}, false},
		{"다른 포트 같은 사이트의 POST", []string{"Sec-Fetch-Site", "same-site"}, false},
		{"다른 Origin 의 POST", []string{"Origin", "http://evil.example"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			id := h.job(api.Queued, request, "", "")
			w := h.do("POST", "/jobs/"+id+"/cancel", nil, tt.header...)
			if canceled := h.status(id) == api.Failed; canceled != tt.allowed || (w.Code == http.StatusForbidden) == tt.allowed {
				t.Errorf("status = %d, canceled = %v", w.Code, canceled)
			}
		})
	}
}

func TestUntrustedTextIsEscaped(t *testing.T) {
	h := newHarness(t)
	h.login()
	if err := h.st.ReportWorker(context.Background(), api.WorkerStatus{ID: "w1", Name: evil, Version: evil, RunnerVersion: evil, State: api.Stopped, Reason: evil}); err != nil {
		t.Fatal(err)
	}
	ok := h.job(api.Succeeded, api.JobRequest{Model: evil, System: evil, Prompt: evil}, evil, "")
	failed := h.job(api.Failed, request, "", evil)
	tests := []struct {
		name string
		path string
	}{
		{"개요의 워커 이름과 멈춘 이유", "/"},
		{"목록의 모델 이름과 실패 이유", "/jobs"},
		{"상세의 프롬프트와 결과", "/jobs/" + ok},
		{"상세의 실패 이유와 시도 이력", "/jobs/" + failed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := h.do("GET", tt.path, nil).Body.String()
			if strings.Contains(body, "<script>alert") || !strings.Contains(body, "&lt;script&gt;alert") {
				t.Errorf("not escaped:\n%s", body)
			}
		})
	}
}

func TestOperatorActions(t *testing.T) {
	tests := []struct {
		name   string
		status api.Status
		action string
		want   api.Status
		notice string
		button bool
	}{
		{"대기 작업 취소", api.Queued, "cancel", api.Failed, "canceled", true},
		{"실행 중 작업은 취소 불가", api.Running, "cancel", api.Running, "changed", false},
		{"성공한 작업은 취소 불가", api.Succeeded, "cancel", api.Succeeded, "changed", false},
		{"실패 작업 다시 실행", api.Failed, "retry", api.Queued, "retried", true},
		{"대기 작업은 다시 실행 불가", api.Queued, "retry", api.Queued, "changed", false},
		{"성공한 작업은 다시 실행 불가", api.Succeeded, "retry", api.Succeeded, "changed", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			id := h.job(tt.status, request, "r", "why")
			path := "/jobs/" + id + "/" + tt.action
			if got := strings.Contains(h.do("GET", "/jobs/"+id, nil).Body.String(), path); got != tt.button {
				t.Errorf("button shown = %v", got)
			}
			w := h.do("POST", path, nil)
			location := w.Header().Get("Location")
			if w.Code != http.StatusSeeOther || location != "/jobs/"+id+"?notice="+tt.notice || h.status(id) != tt.want {
				t.Fatalf("got %d %q, job %s", w.Code, location, h.status(id))
			}
			if !strings.Contains(h.do("GET", location, nil).Body.String(), notices[tt.notice]) {
				t.Error("notice not shown")
			}
		})
	}
}

func TestLongBodyIsPreviewed(t *testing.T) {
	h := newHarness(t)
	h.login()
	long := strings.Repeat("가", previewBytes) + "tail-marker"
	id := h.job(api.Queued, api.JobRequest{Model: "m", Prompt: long}, "", "")
	tests := []struct {
		name string
		path string
		code int
		full bool
	}{
		{"상세는 앞부분만", "/jobs/" + id, 200, false},
		{"전체는 text/plain 링크", "/jobs/" + id + "/raw/prompt", 200, true},
		{"없는 본문 이름은 404", "/jobs/" + id + "/raw/result", 404, false},
		{"없는 작업은 404", "/jobs/none", 404, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := h.do("GET", tt.path, nil)
			if w.Code != tt.code || strings.Contains(w.Body.String(), "tail-marker") != tt.full {
				t.Errorf("got %d, full = %v", w.Code, !tt.full)
			}
			if tt.full && w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Errorf("content type = %q", w.Header().Get("Content-Type"))
			}
		})
	}
}

func TestHeadline(t *testing.T) {
	report := func(state api.WorkerState, reason string) func(*harness) {
		return func(h *harness) {
			until := h.now.Add(5 * time.Minute)
			err := h.st.ReportWorker(context.Background(), api.WorkerStatus{ID: "w1", Name: "box", State: state, Reason: reason, Until: &until})
			if err != nil {
				h.t.Fatal(err)
			}
		}
	}
	later := func(d time.Duration) func(*harness) { return func(h *harness) { h.now = h.now.Add(d) } }
	tests := []struct {
		name  string
		steps []func(*harness)
		want  []string
	}{
		{"워커가 없음", nil, []string{"접속한 워커 없음"}},
		{"대기 중인 워커", []func(*harness){report(api.Idle, "")}, []string{"처리 가능"}},
		{"실행 중인 워커", []func(*harness){report(api.Busy, "")}, []string{"작업 처리 중"}},
		{"한도로 쉬는 워커", []func(*harness){report(api.Resting, "429")}, []string{"한도 초과", "5분 후 재개"}},
		{"멈춘 워커는 이유와 밀린 작업", []func(*harness){
			func(h *harness) { h.job(api.Queued, request, "", "") }, report(api.Stopped, "로그인 필요"), later(30 * time.Minute),
		}, []string{"워커 멈춤 (로그인 필요)", "대기 작업 1개, 가장 오래된 것 30분"}},
		{"보고 없이 사라진 워커", []func(*harness){report(api.Idle, ""), later(store.WorkerTimeout + time.Second)}, []string{"연결 끊김, 마지막 접속 1분 전"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			for _, step := range tt.steps {
				step(h)
			}
			body := h.do("GET", "/", nil).Body.String()
			for _, want := range tt.want {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q\n%s", want, body)
				}
			}
		})
	}
}

func TestPortsServeOnlyTheirPaths(t *testing.T) {
	h := newHarness(t)
	h.login()
	apiHandler, err := server.New(h.st, server.Config{WorkerToken: "worker"}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		handler http.Handler
		method  string
		path    string
		want    int
	}{
		{"API 포트의 개요", apiHandler, "GET", "/", 404},
		{"API 포트의 로그인", apiHandler, "POST", "/login", 404},
		{"API 포트의 작업 목록 화면", apiHandler, "GET", "/jobs", 404},
		{"API 포트의 정적 파일", apiHandler, "GET", "/static/style.css", 404},
		{"관리자 포트의 작업 등록", h.h, "POST", "/v1/jobs", 404},
		{"관리자 포트의 작업 조회", h.h, "GET", "/v1/jobs/x", 404},
		{"관리자 포트의 claim", h.h, "POST", "/v1/worker/claim", 404},
		{"관리자 포트의 워커 보고", h.h, "POST", "/v1/worker/status", 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.path, nil)
			r.Header.Set("Authorization", "Bearer caller")
			r.AddCookie(h.cookie)
			w := httptest.NewRecorder()
			tt.handler.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Errorf("status = %d, want %d", w.Code, tt.want)
			}
		})
	}
}

func TestSecurityHeaders(t *testing.T) {
	w := newHarness(t).do("GET", "/login", nil)
	tests := []struct {
		name, header, want string
	}{
		{"인라인 코드를 막는 CSP", "Content-Security-Policy", "default-src 'none'"},
		{"프레임 삽입 차단", "Content-Security-Policy", "frame-ancestors 'none'"},
		{"MIME 추측 차단", "X-Content-Type-Options", "nosniff"},
		{"다른 출처에는 referrer 미전달", "Referrer-Policy", "same-origin"},
		{"본문 캐시 금지", "Cache-Control", "no-store"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := w.Header().Get(tt.header); !strings.Contains(got, tt.want) {
				t.Errorf("%s = %q", tt.header, got)
			}
		})
	}
}

func TestTargetIsShown(t *testing.T) {
	session := api.JobRequest{Target: api.TargetSession, Prompt: "p"}
	tests := []struct {
		name   string
		req    api.JobRequest
		status api.Status
		path   string
		want   []string
		absent []string
	}{
		{"목록의 세션 대상", session, api.Queued, "/jobs", []string{`data-label="대상" class="nowrap">세션<`}, nil},
		{"목록의 워커 대상", request, api.Queued, "/jobs", []string{`data-label="대상" class="nowrap">워커<`}, nil},
		{"세션 작업의 상세에는 모델 없음", session, api.Queued, "/jobs/{id}", []string{"<dt>대상</dt><dd>세션</dd>"}, []string{"<dt>모델</dt>"}},
		{"세션 작업의 시도 이력은 세션이 처리", session, api.Succeeded, "/jobs/{id}", []string{`data-label="워커">세션<`}, []string{"알 수 없음"}},
		{"개요의 세션 대기는 워커 대기와 별도", session, api.Queued, "/", []string{"세션 대기 작업 1개", "<p>대기 작업 없음</p>"}, nil},
		{"세션 대기가 없으면 워커 대기만", request, api.Queued, "/", []string{"<p>대기 작업 1개"}, []string{"세션 대기"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			id := h.job(tt.status, tt.req, "r", "")
			body := h.do("GET", strings.ReplaceAll(tt.path, "{id}", id), nil).Body.String()
			for _, want := range tt.want {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q\n%s", want, body)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(body, absent) {
					t.Errorf("unexpected %q", absent)
				}
			}
		})
	}
}

func TestCallerIsShown(t *testing.T) {
	h := newHarness(t)
	h.login()
	create := func(caller api.Caller, model string) string {
		id, err := h.st.Create(context.Background(), caller, api.JobRequest{Model: model, Prompt: "p"}, "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// 첫 쪽을 넘기는 report 의 대기 작업과 blog 의 대기 작업 하나.
	blogJob := create("blog", "blog-model")
	for range store.PageSize + 1 {
		create("report", "report-model")
	}
	tests := []struct {
		name   string
		path   string
		want   []string
		absent []string
	}{
		{"목록의 호출자", "/jobs?caller=blog", []string{`data-label="호출자">blog<`}, []string{`data-label="호출자">report<`}},
		{"상세의 호출자", "/jobs/" + blogJob, []string{`<dt>호출자</dt><dd class="reason">blog</dd>`}, nil},
		{"호출자 거르기는 상태 링크와 다음 쪽에도 유지", "/jobs?status=queued&caller=report", []string{
			`href="/jobs?caller=report&amp;status=failed"`, `href="/jobs?caller=report&amp;page=2&amp;status=queued"`, `href="/jobs?status=queued"`,
		}, []string{"blog-model"}},
		{"호출자와 상태를 함께 거름", "/jobs?status=failed&caller=blog", []string{"해당하는 작업 없음"}, nil},
		{"모르는 호출자는 전체", "/jobs?caller=nobody", []string{`data-label="호출자">report<`}, []string{"nobody"}},
		{"개요의 호출자별 대기 수", "/", []string{
			`href="/jobs?caller=blog&amp;status=queued">blog <b>1</b>`, fmt.Sprintf("report <b>%d</b>", store.PageSize+1),
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := h.do("GET", tt.path, nil).Body.String()
			for _, want := range tt.want {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q\n%s", want, body)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(body, absent) {
					t.Errorf("unexpected %q", absent)
				}
			}
		})
	}
}
