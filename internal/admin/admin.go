// Package admin 은 관리자 웹 UI. 작업 API 와 다른 listener 에서 제공.
package admin

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/store"
)

//go:embed templates static
var files embed.FS

const (
	sessionCookie = "squidward_session"
	sessionTTL    = 12 * time.Hour
	maxForm       = 4 << 10
	// previewBytes 를 넘는 본문은 앞부분만 표시.
	previewBytes = 4000
	csp          = "default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; img-src 'self'; " +
		"form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
)

// notices 는 조작 결과 안내. 요청의 글자를 화면에 되비추지 않도록 고정 목록.
var notices = map[string]string{
	"canceled": "작업 취소 완료",
	"retried":  "다시 실행 대기열에 등록 완료",
	"changed":  "그 사이 작업 상태가 바뀌어 아무것도 변경하지 않음",
	"revoked":  "키 폐기 완료",
	"gone":     "이미 폐기한 키라 아무것도 변경하지 않음",
}

type Config struct {
	Token       string
	WorkerToken string
	// Now 가 nil 이면 time.Now.
	Now func() time.Time
}

type admin struct {
	store *store.Store
	log   *slog.Logger
	token [sha256.Size]byte
	now   func() time.Time
	pages map[string]*template.Template

	mu sync.Mutex
	// sessions 는 세션 ID 의 해시와 만료 시각.
	sessions map[[sha256.Size]byte]time.Time
}

func New(st *store.Store, cfg Config, log *slog.Logger) (http.Handler, error) {
	switch {
	case cfg.Token == "":
		return nil, errors.New("admin token is required")
	case cfg.Token == cfg.WorkerToken:
		return nil, errors.New("admin token must differ from the worker token")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	a := &admin{store: st, log: log, token: sha256.Sum256([]byte(cfg.Token)), now: cfg.Now,
		pages: map[string]*template.Template{}, sessions: map[[sha256.Size]byte]time.Time{}}
	for _, page := range []string{"login", "overview", "jobs", "job", "keys", "issued"} {
		t, err := template.ParseFS(files, "templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return nil, err
		}
		a.pages[page] = t
	}

	mux := http.NewServeMux()
	mux.Handle("GET /static/{file}", http.FileServerFS(files))
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.logout)
	mux.Handle("GET /{$}", a.signedIn(a.overview))
	mux.Handle("GET /jobs", a.signedIn(a.jobs))
	mux.Handle("GET /jobs/{id}", a.signedIn(a.job))
	mux.Handle("GET /jobs/{id}/raw/{field}", a.signedIn(a.raw))
	mux.Handle("POST /jobs/{id}/cancel", a.signedIn(a.act("canceled", st.Cancel)))
	mux.Handle("POST /jobs/{id}/retry", a.signedIn(a.act("retried", st.Retry)))
	mux.Handle("GET /keys", a.signedIn(a.keys))
	mux.Handle("POST /keys", a.signedIn(a.issueKey))
	mux.Handle("POST /keys/{id}/revoke", a.signedIn(a.revokeKey))
	return secure(http.NewCrossOriginProtection().Handler(mux)), nil
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		// no-referrer 는 평문 HTTP 의 폼 전송에서 Origin 을 null 로 만들어 교차 출처 검사에 걸림.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (a *admin) signedIn(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.valid(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	})
}

func (a *admin) valid(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.now().Before(a.sessions[sha256.Sum256([]byte(c.Value))])
}

type view struct {
	Title    string
	Nav      string
	SignedIn bool
	// Refresh 는 자동 갱신 대상 화면.
	Refresh bool
	Data    any
}

func (a *admin) render(w http.ResponseWriter, page string, code int, v view) {
	var b bytes.Buffer
	if err := a.pages[page].ExecuteTemplate(&b, "layout", v); err != nil {
		a.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	w.Write(b.Bytes())
}

func (a *admin) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "작업 없음", http.StatusNotFound)
		return
	}
	a.log.Error("admin request failed", "error", err)
	http.Error(w, "내부 오류", http.StatusInternalServerError)
}

func (a *admin) loginPage(w http.ResponseWriter, r *http.Request) {
	if a.valid(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	a.render(w, "login", http.StatusOK, view{Title: "로그인", Data: false})
}

func (a *admin) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	given := sha256.Sum256([]byte(r.PostFormValue("token")))
	if subtle.ConstantTimeCompare(given[:], a.token[:]) != 1 {
		a.log.Warn("admin login rejected")
		a.render(w, "login", http.StatusUnauthorized, view{Title: "로그인", Data: true})
		return
	}
	id := rand.Text()
	now := a.now()
	a.mu.Lock()
	for key, expiry := range a.sessions {
		if !now.Before(expiry) {
			delete(a.sessions, key)
		}
	}
	a.sessions[sha256.Sum256([]byte(id))] = now.Add(sessionTTL)
	a.mu.Unlock()
	setCookie(w, r, id, int(sessionTTL.Seconds()))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *admin) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, sha256.Sum256([]byte(c.Value)))
		a.mu.Unlock()
	}
	setCookie(w, r, "", -1)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func setCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

func (a *admin) overview(w http.ResponseWriter, r *http.Request) {
	o, err := a.store.Overview(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	a.render(w, "overview", http.StatusOK,
		view{Title: "개요", Nav: "overview", SignedIn: true, Refresh: true, Data: overviewOf(o, a.now())})
}

func (a *admin) jobs(w http.ResponseWriter, r *http.Request) {
	status := api.Status(r.URL.Query().Get("status"))
	switch status {
	case "", api.Queued, api.Running, api.Succeeded, api.Failed:
	default:
		status = ""
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 1<<30)
	callers, err := a.store.Callers(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	// 모르는 이름은 모르는 상태와 같이 전체.
	caller := api.Caller(r.URL.Query().Get("caller"))
	if !slices.Contains(callers, caller) {
		caller = ""
	}
	filter := store.Filter{Status: status, Caller: caller}
	jobs, more, err := a.store.List(r.Context(), filter, page)
	if err != nil {
		a.fail(w, err)
		return
	}
	a.render(w, "jobs", http.StatusOK,
		view{Title: "작업", Nav: "jobs", SignedIn: true, Refresh: true, Data: listOf(jobs, filter, callers, page, more, a.now())})
}

func (a *admin) job(w http.ResponseWriter, r *http.Request) {
	d, err := a.store.Detail(r.Context(), r.PathValue("id"))
	if err != nil {
		a.fail(w, err)
		return
	}
	data := detailOf(d, a.now())
	data.Notice = notices[r.URL.Query().Get("notice")]
	done := d.Status == api.Succeeded || d.Status == api.Failed
	a.render(w, "job", http.StatusOK,
		view{Title: "작업 " + d.ID, Nav: "jobs", SignedIn: true, Refresh: !done, Data: data})
}

// raw 는 본문 하나 전체를 text/plain 으로 제공.
func (a *admin) raw(w http.ResponseWriter, r *http.Request) {
	d, err := a.store.Detail(r.Context(), r.PathValue("id"))
	if err != nil {
		a.fail(w, err)
		return
	}
	body, ok := bodies(d)[r.PathValue("field")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.Copy(w, strings.NewReader(body))
}

func (a *admin) act(done string, apply actFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		notice := done
		caller, err := apply(r.Context(), id)
		switch {
		case errors.Is(err, store.ErrStateChanged):
			notice = "changed"
		case err != nil:
			a.fail(w, err)
			return
		default:
			a.log.Info("job changed by admin", "job", id, "caller", caller, "action", done)
		}
		http.Redirect(w, r, "/jobs/"+url.PathEscape(id)+"?notice="+notice, http.StatusSeeOther)
	}
}

func (a *admin) keys(w http.ResponseWriter, r *http.Request) {
	a.renderKeys(w, r, http.StatusOK, keysPage{Notice: notices[r.URL.Query().Get("notice")]})
}

func (a *admin) renderKeys(w http.ResponseWriter, r *http.Request, code int, p keysPage) {
	keys, err := a.store.Keys(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	p.Keys = keysOf(keys, a.now())
	a.render(w, "keys", code, view{Title: "API 키", Nav: "keys", SignedIn: true, Data: p})
}

// issueKey 는 리디렉션 없이 응답 화면에 원문을 한 번만 표시. URL 과 서버 어디에도 남지 않음.
func (a *admin) issueKey(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	issued, err := a.store.IssueKey(r.Context(), api.Caller(strings.TrimSpace(r.PostFormValue("name"))))
	if errors.Is(err, store.ErrInvalidName) {
		a.renderKeys(w, r, http.StatusBadRequest, keysPage{
			Error: `이름은 영문이나 숫자로 시작하는 32자 이하의 영문, 숫자, ".", "_", "-"`,
		})
		return
	}
	if err != nil {
		a.fail(w, err)
		return
	}
	a.log.Info("api key issued", "key", issued.ID, "caller", issued.Caller)
	a.render(w, "issued", http.StatusOK, view{Title: "API 키 발급", Nav: "keys", SignedIn: true, Data: issued})
}

func (a *admin) revokeKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	notice := "revoked"
	caller, err := a.store.RevokeKey(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrStateChanged):
		notice = "gone"
	case errors.Is(err, store.ErrKeyNotFound):
		http.Error(w, "키 없음", http.StatusNotFound)
		return
	case err != nil:
		a.fail(w, err)
		return
	default:
		a.log.Info("api key revoked", "key", id, "caller", caller)
	}
	http.Redirect(w, r, "/keys?notice="+notice, http.StatusSeeOther)
}
