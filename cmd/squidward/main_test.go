package main

import (
	"strings"
	"testing"
)

func TestCallersFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		// want 는 오류 문구의 일부. 빈 값은 성공.
		want string
	}{
		{"새 변수의 해석", map[string]string{callerTokensEnv: "blog=secret123"}, ""},
		{"새 변수가 있으면 옛 변수는 무시", map[string]string{callerTokensEnv: "blog=secret123", oldCallerTokenEnv: "secret456"}, ""},
		{"둘 다 없으면 새 형식 안내", nil, "SQUIDWARD_CALLER_TOKENS must be set"},
		{"옛 변수만 있으면 새 형식 안내", map[string]string{oldCallerTokenEnv: "secret123"}, "SQUIDWARD_CALLER_TOKENS=이름=토큰"},
		{"해석 오류에는 변수 이름", map[string]string{callerTokensEnv: "secret123"}, "SQUIDWARD_CALLER_TOKENS: 1번째 항목"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callers, err := callersFromEnv(func(name string) string { return tt.env[name] })
			if tt.want == "" {
				if err != nil || len(callers) != 1 {
					t.Errorf("got %d callers, %v", len(callers), err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "secret") {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}
