package workerctl

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestRotatingLogStaysBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.log")
	log := &rotatingLog{path: path, max: 100}
	for range 50 {
		if _, err := log.Write([]byte("123456789\n")); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(path + "*")
	if err != nil || len(files) != 2 {
		t.Fatalf("files = %v, %v", files, err)
	}
	for _, f := range files {
		if st, err := os.Stat(f); err != nil || st.Size() > 100 {
			t.Errorf("%s = %d bytes", filepath.Base(f), st.Size())
		}
	}
}

func TestLastLines(t *testing.T) {
	tests := []struct {
		name    string
		old     string
		current string
		want    string
	}{
		{"마지막 n 줄", "", "a\nb\nc\n", "b\nc\n"},
		{"현재 파일이 짧으면 직전 파일에서 이어 붙임", "a\nb\n", "c\n", "b\nc\n"},
		{"파일이 없으면 빈 출력", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "worker.log")
			for p, content := range map[string]string{path + ".1": tt.old, path: tt.current} {
				if content != "" {
					os.WriteFile(p, []byte(content), 0o600)
				}
			}
			got, err := lastLines(path, 2)
			if err != nil || string(got) != tt.want {
				t.Errorf("lastLines = %q, %v", got, err)
			}
		})
	}
}

func TestFollowAcrossRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.log")
	log := &rotatingLog{path: path, max: 20}
	log.Write([]byte("first\n"))
	ctx, stop := context.WithCancel(context.Background())
	var out syncBuffer
	done := make(chan error)
	go func() { done <- showLogs(ctx, &out, path, true) }()
	want := "first\n"
	for _, line := range []string{"second\n", "third-after-rotation\n", "fourth\n"} {
		waitFor(t, &out, want)
		log.Write([]byte(line))
		want += line
	}
	waitFor(t, &out, want)
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, out *syncBuffer, want string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !strings.HasSuffix(out.String(), want); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("out = %q, want %q", out.String(), want)
		}
	}
}
