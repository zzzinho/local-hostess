package workerctl

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
	"time"
)

const (
	// 로그는 현재 파일과 직전 파일 하나만 보관.
	maxLog      = 5 << 20
	maxCrashLog = 1 << 20
	tailLines   = 100
	followEvery = 200 * time.Millisecond
)

// rotatingLog 는 max 를 넘기 전에 파일을 .1 로 옮기고 새로 씀.
type rotatingLog struct {
	path string
	max  int64

	mu   sync.Mutex
	file *os.File
	size int64
}

func (l *rotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil && l.size+int64(len(p)) > l.max {
		l.file.Close()
		l.file = nil
		if err := os.Rename(l.path, l.path+".1"); err != nil {
			return 0, err
		}
	}
	if l.file == nil {
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return 0, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return 0, err
		}
		l.file, l.size = f, st.Size()
	}
	n, err := l.file.Write(p)
	l.size += int64(n)
	return n, err
}

// lastLines 는 직전 파일까지 합친 마지막 n 줄.
func lastLines(path string, n int) ([]byte, error) {
	var all []byte
	for _, p := range []string{path + ".1", path} {
		b, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		all = append(all, b...)
	}
	lines := bytes.SplitAfter(all, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	return bytes.Join(lines[max(len(lines)-n, 0):], nil), nil
}

// showLogs 는 마지막 줄들을 출력하고, follow 면 ctx 가 끝날 때까지 이어서 출력.
func showLogs(ctx context.Context, out io.Writer, path string, follow bool) error {
	// 출력과 이어 읽기 시작점 사이의 누락이 없도록 먼저 열고 끝 위치를 기록.
	f, offset := openAtEnd(path)
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	tail, err := lastLines(path, tailLines)
	if err != nil {
		return err
	}
	if _, err := out.Write(tail); err != nil || !follow {
		return err
	}
	if f != nil {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(followEvery):
		}
		if f != nil {
			if _, err := io.Copy(out, f); err != nil {
				return err
			}
		}
		// 파일이 교체되면 남은 내용을 읽은 뒤 새 파일로 이동.
		now, err := os.Stat(path)
		if err != nil {
			continue
		}
		if f != nil {
			if opened, err := f.Stat(); err == nil && os.SameFile(opened, now) {
				continue
			}
			f.Close()
		}
		if f, err = os.Open(path); err != nil {
			f = nil
		}
	}
}

func openAtEnd(path string) (*os.File, int64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		f.Close()
		return nil, 0
	}
	return f, end
}
