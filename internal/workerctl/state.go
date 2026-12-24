package workerctl

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/zzzinho/squidward/internal/worker"
)

// State 는 워커가 남기는 상태 파일.
type State struct {
	worker.Snapshot
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
	// Service 는 서비스 관리자 아래에서 실행했다는 표시. 로그가 파일에 남음.
	Service        bool   `json:"service"`
	Server         string `json:"server"`
	Claude         string `json:"claude"`
	Executable     string `json:"executable"`
	ConfigRevision string `json:"config_revision"`
}

func readState(p Paths) (*State, error) {
	b, err := os.ReadFile(p.State())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, nil
	}
	return &s, nil
}

func writeState(p Paths, s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(p.State(), append(b, '\n'))
}

// 워커는 살아 있는 동안 lock 파일의 flock 을 보유. 프로세스가 어떻게 죽어도 풀려
// 상태 파일만 남은 경우를 구분.

// acquireLock 은 다른 워커가 이미 쥐고 있으면 nil.
func acquireLock(p Paths) (release func(), err error) {
	if err := ensureDir(p.Dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p.Lock(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// locked 의 짧은 확인과 겹칠 수 있어 잠시 재시도.
	for range 10 {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil
	}
	return nil, err
}

// locked 는 살아 있는 워커의 존재 여부. 파일을 만들지 않음.
func locked(p Paths) bool {
	f, err := os.Open(p.Lock())
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}
