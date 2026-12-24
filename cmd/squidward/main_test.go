package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzzinho/squidward/internal/store"
)

// serverLog 는 마지막 listener 의 시작 기록에서 서버를 종료.
type serverLog struct {
	strings.Builder
	stop context.CancelFunc
}

func (l *serverLog) Write(p []byte) (int, error) {
	n, err := l.Builder.Write(p)
	if strings.Contains(string(p), `msg="admin listening"`) {
		l.stop()
	}
	return n, err
}

func TestServerStartsWithoutKeys(t *testing.T) {
	const hint = "issue one on the API keys page"
	tests := []struct {
		name   string
		keys   int
		revoke bool
		hinted bool
	}{
		{"키가 없으면 시작하고 발급 안내", 0, false, true},
		{"폐기한 키만 있으면 발급 안내", 1, true, true},
		{"유효한 키가 있으면 안내 없음", 1, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(workerTokenEnv, "worker")
			t.Setenv(adminTokenEnv, "admin")
			path := filepath.Join(t.TempDir(), "jobs.db")
			st, err := store.Open(path, store.Options{})
			if err != nil {
				t.Fatal(err)
			}
			for range tt.keys {
				k, err := st.IssueKey(context.Background(), "blog")
				if err != nil {
					t.Fatal(err)
				}
				if tt.revoke {
					if _, err := st.RevokeKey(context.Background(), k.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			logs := &serverLog{stop: cancel}
			err = runServer(ctx, []string{"--addr", "127.0.0.1:0", "--admin-addr", "127.0.0.1:0", "--db", path},
				slog.New(slog.NewTextHandler(logs, nil)))
			if err != nil || strings.Contains(logs.String(), hint) != tt.hinted {
				t.Errorf("err = %v, log:\n%s", err, logs)
			}
		})
	}
}
