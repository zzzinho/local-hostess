package admin

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var secretPattern = regexp.MustCompile(`sqw_[A-Z2-7]{26}`)

func TestIssueKey(t *testing.T) {
	tests := []struct {
		name  string
		input string
		code  int
		want  []string
		// issued 는 새로 생긴 키의 수.
		issued int
	}{
		{"새 이름은 새 프로그램", "news", 200, []string{"새 프로그램 <b>news</b>", "다시 볼 수 없음", `curl -sS "$SQUIDWARD_URL/v1/jobs"`}, 1},
		{"있는 이름은 키 추가", "blog", 200, []string{"기존 프로그램 <b>blog</b> 에 키 추가"}, 1},
		{"이름 앞뒤의 공백 무시", " blog ", 200, []string{"기존 프로그램 <b>blog</b>"}, 1},
		{"빈 이름은 같은 폼에 이유 표시", "", 400, []string{`role="alert">이름은`, `action="/keys"`}, 0},
		{"규칙에 어긋난 이름 거절", evil, 400, []string{`role="alert">이름은`}, 0},
		{"상한을 넘는 요청 거절", strings.Repeat("a", maxForm), 400, []string{`role="alert">이름은`}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			if _, err := h.st.IssueKey(context.Background(), "blog"); err != nil {
				t.Fatal(err)
			}
			w := h.do("POST", "/keys", url.Values{"name": {tt.input}})
			body := w.Body.String()
			if w.Code != tt.code || w.Header().Get("Location") != "" || strings.Contains(body, "data-refresh") || strings.Contains(body, evil) {
				t.Errorf("got %d %v\n%s", w.Code, w.Header(), body)
			}
			for _, want := range tt.want {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q\n%s", want, body)
				}
			}
			keys, err := h.st.Keys(context.Background())
			if err != nil || len(keys) != 1+tt.issued {
				t.Fatalf("keys = %d, %v", len(keys), err)
			}
			secret := secretPattern.FindString(body)
			if (secret != "") != (tt.issued == 1) {
				t.Fatalf("secret shown = %q", secret)
			}
			if tt.issued == 0 {
				return
			}
			if _, err := h.st.Authenticate(context.Background(), secret); err != nil {
				t.Errorf("shown key does not work: %v", err)
			}
			if list := h.do("GET", "/keys", nil).Body.String(); strings.Contains(list, secret) || !strings.Contains(list, "…"+secret[len(secret)-4:]) {
				t.Errorf("list must show the hint only\n%s", list)
			}
		})
	}
}

func TestRevokeKey(t *testing.T) {
	tests := []struct {
		name string
		// path 의 {key} 는 발급한 키의 ID.
		path  string
		twice bool
		code  int
		want  string
	}{
		{"폐기하면 안내와 함께 목록으로", "/keys/{key}/revoke", false, 303, "키 폐기 완료"},
		{"이미 폐기한 키", "/keys/{key}/revoke", true, 303, "이미 폐기한 키"},
		{"없는 키는 404", "/keys/none/revoke", false, 404, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			issued, err := h.st.IssueKey(context.Background(), "blog")
			if err != nil {
				t.Fatal(err)
			}
			path := strings.ReplaceAll(tt.path, "{key}", issued.ID)
			w := h.do("POST", path, nil)
			if tt.twice {
				w = h.do("POST", path, nil)
			}
			if w.Code != tt.code {
				t.Fatalf("got %d %s", w.Code, w.Body)
			}
			if tt.code != http.StatusSeeOther {
				return
			}
			body := h.do("GET", w.Header().Get("Location"), nil).Body.String()
			if !strings.Contains(body, tt.want) || !strings.Contains(body, "폐기됨") ||
				strings.Contains(body, issued.Secret) || strings.Contains(body, path) {
				t.Errorf("list after revoke\n%s", body)
			}
			if _, err := h.st.Authenticate(context.Background(), issued.Secret); err == nil {
				t.Error("revoked key still works")
			}
		})
	}
}

// 다른 출처의 폼 전송으로는 발급 불가.
func TestIssueKeyRejectsCrossOrigin(t *testing.T) {
	tests := []struct {
		name string
		site string
		code int
	}{
		{"같은 출처", "same-origin", 200},
		{"다른 출처", "cross-site", 403},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			if w := h.do("POST", "/keys", url.Values{"name": {"news"}}, "Sec-Fetch-Site", tt.site); w.Code != tt.code {
				t.Errorf("got %d, want %d", w.Code, tt.code)
			}
		})
	}
}
