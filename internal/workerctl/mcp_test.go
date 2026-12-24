package workerctl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConnection(t *testing.T) {
	saved := Config{Server: "https://saved.example", Token: "saved-token"}
	tests := []struct {
		name    string
		file    *Config
		raw     string
		env     map[string]string
		server  string
		token   string
		wantErr string
	}{
		{name: "setup 이 저장한 값", file: &saved, server: "https://saved.example", token: "saved-token"},
		{name: "환경 변수가 우선", file: &saved, env: map[string]string{serverEnv: "https://env.example", tokenEnv: "env-token"}, server: "https://env.example", token: "env-token"},
		{name: "토큰만 있으면 기본 서버", env: map[string]string{tokenEnv: "t"}, server: defaultServer, token: "t"},
		{name: "설정이 없으면 setup 안내", wantErr: "worker setup"},
		{name: "깨진 설정 파일은 내용 없이 setup 안내", raw: `{"token":"leak`, wantErr: "worker setup"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &CLI{Paths: Paths{Dir: t.TempDir()}, Getenv: func(k string) string { return tt.env[k] }}
			if tt.file != nil {
				if err := saveConfig(c.Paths, *tt.file); err != nil {
					t.Fatal(err)
				}
			}
			if tt.raw != "" {
				if err := os.WriteFile(filepath.Join(c.Paths.Dir, "config.json"), []byte(tt.raw), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			server, token, err := c.connection()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || strings.Contains(err.Error(), "leak") {
					t.Errorf("err = %v", err)
				}
				return
			}
			if err != nil || server != tt.server || token != tt.token {
				t.Errorf("got (%q, %q, %v)", server, token, err)
			}
		})
	}
}

func TestMCPWithoutSetupConnects(t *testing.T) {
	in, stdin, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var out bytes.Buffer
	c := &CLI{Paths: Paths{Dir: t.TempDir()}, Getenv: func(string) string { return "" }, In: in, Out: &out}
	io.WriteString(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"claude-code","version":"2.1.358"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"next_job"}}
`)
	stdin.Close()
	if err := c.MCP(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	for _, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Errorf("not a protocol message: %q", line)
		}
	}
	if len(lines) != 2 || !strings.Contains(lines[1], `"isError":true`) || !strings.Contains(lines[1], "squidward worker setup") {
		t.Errorf("output = %s", out.String())
	}
}
