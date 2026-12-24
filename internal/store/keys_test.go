package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
)

func issue(t *testing.T, s *Store, caller api.Caller) IssuedKey {
	t.Helper()
	k, err := s.IssueKey(context.Background(), caller)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestIssueKeyNames(t *testing.T) {
	tests := []struct {
		name     string
		caller   api.Caller
		want     error
		existing bool
	}{
		{"처음 쓰는 이름은 새 프로그램", "news", nil, false},
		{"작업만 남은 이름은 기존 프로그램", blog, nil, true},
		{"폐기된 키만 있는 이름은 기존 프로그램", report, nil, true},
		{"영문, 숫자, 점, 밑줄, 붙임표 32자", api.Caller("a" + strings.Repeat("._-9", 7) + "abc"), nil, false},
		{"빈 이름 거절", "", ErrInvalidName, false},
		{"33자 거절", api.Caller(strings.Repeat("a", 33)), ErrInvalidName, false},
		{"공백 거절", "my blog", ErrInvalidName, false},
		{"기호로 시작하는 이름 거절", "-blog", ErrInvalidName, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if _, err := h.s.RevokeKey(context.Background(), issue(t, h.s, report).ID); err != nil {
				t.Fatal(err)
			}
			k, err := h.s.IssueKey(context.Background(), tt.caller)
			if !errors.Is(err, tt.want) || k.Existing != tt.existing {
				t.Errorf("existing = %v, err = %v", k.Existing, err)
			}
		})
	}
}

func TestAuthenticate(t *testing.T) {
	tests := []struct {
		name   string
		secret func(first, second IssuedKey) string
		revoke bool
		want   api.Caller
		err    error
	}{
		{"발급한 키의 주인", func(a, _ IssuedKey) string { return a.Secret }, false, blog, nil},
		{"같은 이름의 두 번째 키", func(_, b IssuedKey) string { return b.Secret }, false, blog, nil},
		{"폐기한 키 거절", func(a, _ IssuedKey) string { return a.Secret }, true, "", ErrUnknownKey},
		{"폐기하지 않은 다른 키는 유효", func(_, b IssuedKey) string { return b.Secret }, true, blog, nil},
		{"없는 키 거절", func(a, _ IssuedKey) string { return a.Secret + "x" }, false, "", ErrUnknownKey},
		{"빈 값 거절", func(_, _ IssuedKey) string { return "" }, false, "", ErrUnknownKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			first, second := issue(t, h.s, blog), issue(t, h.s, blog)
			if tt.revoke {
				if _, err := h.s.RevokeKey(context.Background(), first.ID); err != nil {
					t.Fatal(err)
				}
			}
			got, err := h.s.Authenticate(context.Background(), tt.secret(first, second))
			if got != tt.want || !errors.Is(err, tt.err) {
				t.Errorf("got %q, %v, want %q, %v", got, err, tt.want, tt.err)
			}
		})
	}
}

func TestLastUsedInterval(t *testing.T) {
	tests := []struct {
		name string
		// after 는 첫 사용 뒤 두 번째 사용까지의 시간.
		after   time.Duration
		updated bool
	}{
		{"1분 안의 사용은 갱신하지 않음", 59 * time.Second, false},
		{"1분이 지난 사용은 갱신", time.Minute, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			k := issue(t, h.s, blog)
			use := func() time.Time {
				if _, err := h.s.Authenticate(context.Background(), k.Secret); err != nil {
					t.Fatal(err)
				}
				keys, err := h.s.Keys(context.Background())
				if err != nil || len(keys) != 1 {
					t.Fatalf("keys: %v, %v", keys, err)
				}
				return keys[0].LastUsedAt
			}
			first := use()
			if !first.Equal(h.now) {
				t.Fatalf("first use = %v, want %v", first, h.now)
			}
			h.now = h.now.Add(tt.after)
			if got := use(); got.Equal(h.now) != tt.updated {
				t.Errorf("last used = %v after %s", got, tt.after)
			}
		})
	}
}

func TestRevokeKey(t *testing.T) {
	tests := []struct {
		name  string
		id    func(IssuedKey) string
		twice bool
		want  error
	}{
		{"유효한 키 폐기", func(k IssuedKey) string { return k.ID }, false, nil},
		{"이미 폐기한 키", func(k IssuedKey) string { return k.ID }, true, ErrStateChanged},
		{"없는 키", func(IssuedKey) string { return "none" }, false, ErrKeyNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			k := issue(t, h.s, blog)
			if tt.twice {
				if _, err := h.s.RevokeKey(context.Background(), k.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.s.RevokeKey(context.Background(), tt.id(k)); !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

// 원문은 DB 파일 어디에도 남지 않음. 대조군은 같은 방법으로 찾는 프로그램 이름.
func TestKeySecretIsNotStored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path, Options{Lease: time.Minute, TTL: time.Hour, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	k := issue(t, s, "canary-program")
	if _, err := s.Authenticate(context.Background(), k.Secret); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		value string
		found bool
	}{
		{"프로그램 이름은 파일에 있음", "canary-program", true},
		{"키 원문은 없음", k.Secret, false},
		{"접두어를 뺀 원문도 없음", strings.TrimPrefix(k.Secret, keyPrefix), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Contains(string(file), tt.value); got != tt.found {
				t.Errorf("found = %v", got)
			}
		})
	}
}
