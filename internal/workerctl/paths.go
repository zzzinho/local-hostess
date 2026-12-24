// Package workerctl 은 `squidward worker` 하위 명령.
package workerctl

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
)

const (
	homeEnv     = "SQUIDWARD_HOME"
	serviceName = "io.github.zzzinho.squidward.worker"
)

// Paths 는 워커가 쓰는 파일과 서비스 이름.
type Paths struct {
	// Home 은 SQUIDWARD_HOME 의 절대 경로. 없으면 빈 값.
	Home  string
	Dir   string
	Plist string
	Label string
}

func (p Paths) Config() string   { return filepath.Join(p.Dir, "config.json") }
func (p Paths) State() string    { return filepath.Join(p.Dir, "state.json") }
func (p Paths) Lock() string     { return filepath.Join(p.Dir, "worker.lock") }
func (p Paths) Log() string      { return filepath.Join(p.Dir, "worker.log") }
func (p Paths) CrashLog() string { return filepath.Join(p.Dir, "crash.log") }

// ResolvePaths 는 SQUIDWARD_HOME 이 있으면 모든 파일을 그 아래에 두고 서비스 이름에 구분자를 붙임.
func ResolvePaths(getenv func(string) string) (Paths, error) {
	if home := getenv(homeEnv); home != "" {
		abs, err := filepath.Abs(home)
		if err != nil {
			return Paths{}, err
		}
		sum := sha256.Sum256([]byte(abs))
		label := serviceName + "." + hex.EncodeToString(sum[:4])
		return Paths{Home: abs, Dir: abs, Plist: filepath.Join(abs, label+".plist"), Label: label}, nil
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return Paths{}, err
	}
	user, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, errors.New("HOME 환경 변수 필요")
	}
	return Paths{
		Dir:   filepath.Join(config, "squidward"),
		Plist: filepath.Join(user, "Library", "LaunchAgents", serviceName+".plist"),
		Label: serviceName,
	}, nil
}

// ensureDir 는 토큰이 든 디렉터리를 소유자 전용으로 만듦.
func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// createPrivate 은 내용을 두고 파일만 0600 으로 준비.
func createPrivate(path string) error {
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// writeFile 은 읽는 쪽이 반쯤 쓴 내용을 보지 않도록 임시 파일 뒤 rename. 권한은 0600.
func writeFile(path string, data []byte) error {
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Chmod(0o600), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
