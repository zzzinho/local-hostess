package workerctl

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/server"
	"github.com/zzzinho/squidward/internal/store"
	"github.com/zzzinho/squidward/internal/worker"
)

const fakeClaude = `#!/bin/sh
case "$1" in
--version) echo "9.9 (fake)" ;;
auth) echo '{"email":"someone@example.com"}' ;;
*) cat >/dev/null; echo '{"type":"result","is_error":false,"result":"RESULT-TEXT"}' ;;
esac
`

// 실제 워커를 가짜 claude 로 돌려 종료 방식과 남는 파일을 확인.
func TestRunCommand(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		token   string
		claude  bool
		wantErr bool
		cause   worker.Cause
		job     api.Status
	}{
		{name: "작업을 처리하고 종료 신호에 정상 종료", token: testToken, claude: true, cause: worker.CauseShutdown, job: api.Succeeded},
		{name: "터미널에서 토큰 거절은 오류", token: "bad-token", claude: true, wantErr: true, cause: worker.CauseToken, job: api.Queued},
		{name: "서비스에서 토큰 거절은 exit 0", args: []string{"--service"}, token: "bad-token", claude: true, cause: worker.CauseToken, job: api.Queued},
		{name: "터미널에서 claude 없음은 오류", token: testToken, wantErr: true, cause: worker.CauseRunner, job: api.Queued},
		{name: "서비스에서 claude 없음은 exit 0", args: []string{"--service"}, token: testToken, cause: worker.CauseRunner, job: api.Queued},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"), store.Options{Lease: time.Minute, TTL: time.Hour, MaxAttempts: 3})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			handler, err := server.New(st, server.Config{Callers: []server.Caller{{Name: "blog", Token: "c"}}, WorkerToken: testToken}, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(handler)
			defer srv.Close()
			id, err := st.Create(context.Background(), "blog", api.JobRequest{Model: "m", Prompt: "PROMPT-TEXT"}, "")
			if err != nil {
				t.Fatal(err)
			}

			w := newWorld(t)
			bin := filepath.Join(t.TempDir(), "claude")
			if tt.claude {
				if err := os.WriteFile(bin, []byte(fakeClaude), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			w.cli.LookPath = lookPath
			w.save(Config{Server: srv.URL, Token: tt.token, Name: "box"})

			ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			// 작업이 끝나면 종료 신호.
			go func() {
				for ctx.Err() == nil {
					if job, _ := st.Get(ctx, "blog", id); job.Status == api.Succeeded {
						stop()
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
			err = w.cli.Command(ctx, append([]string{"run", "--claude", bin}, tt.args...))
			if (err != nil) != tt.wantErr {
				t.Fatalf("run = %v", err)
			}
			state, err := readState(w.cli.Paths)
			if err != nil || state == nil {
				t.Fatal(state, err)
			}
			job, err := st.Get(context.Background(), "blog", id)
			if err != nil {
				t.Fatal(err)
			}
			if state.State != api.Stopped || state.Cause != tt.cause || job.Status != tt.job || locked(w.cli.Paths) {
				t.Errorf("state = %+v, job = %s", state, job.Status)
			}
			for _, path := range []string{w.cli.Paths.State(), w.cli.Paths.Log()} {
				b, _ := os.ReadFile(path)
				for _, secret := range []string{testToken, "bad-token", "PROMPT-TEXT", "RESULT-TEXT", "someone@example.com"} {
					if strings.Contains(string(b), secret) {
						t.Errorf("%s 에 %q:\n%s", filepath.Base(path), secret, b)
					}
				}
			}
		})
	}
}
