package workerctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"golang.org/x/term"

	"github.com/zzzinho/squidward/internal/claude"
	"github.com/zzzinho/squidward/internal/llm"
	"github.com/zzzinho/squidward/internal/service"
)

const usage = `usage: squidward worker <command>

  setup [--server URL] [--name NAME]   서버 주소와 워커 토큰 저장
  start [--claude PATH]                백그라운드 실행. 로그인 때 자동 시작 (macOS)
  stop                                 정지와 자동 시작 해제 (macOS)
  status                               동작 상태 확인
  logs [-f]                            로그 표시
  run [flags]                          터미널에서 직접 실행. 설정은 run -h`

// errReported 는 이유를 이미 출력한 실패. exit code 만 필요.
var errReported = errors.New("reported")

// Reported 는 더 출력할 것이 없는 오류인지 확인.
func Reported(err error) bool { return errors.Is(err, errReported) }

// Claude 는 사전 점검과 상태 표시에 쓰는 claude 확인.
type Claude interface {
	LoggedIn(context.Context) (bool, error)
	Describe(context.Context) llm.Info
}

// CLI 는 하위 명령이 쓰는 바깥 세계.
type CLI struct {
	Paths Paths
	// Service 가 nil 이면 백그라운드 실행을 지원하지 않는 운영체제.
	Service  service.Manager
	Claude   func(path string) Claude
	LookPath func(string) (string, error)
	Ping     func(ctx context.Context, server, token string) error
	Getenv   func(string) string
	In       *os.File
	Out      io.Writer
	// Executable 은 서비스가 실행할 squidward 와 그 파일의 식별값.
	Executable func() (path, id string, err error)
	// StartWait 는 start 가 워커의 서버 접속을 기다리는 상한.
	StartWait time.Duration
}

// New 는 실제 환경의 CLI.
func New() (*CLI, error) {
	paths, err := ResolvePaths(os.Getenv)
	if err != nil {
		return nil, err
	}
	c := &CLI{
		Paths:      paths,
		Claude:     func(path string) Claude { return claude.Runner{Path: path} },
		LookPath:   lookPath,
		Ping:       Ping,
		Getenv:     os.Getenv,
		In:         os.Stdin,
		Out:        os.Stdout,
		Executable: executable,
		StartWait:  15 * time.Second,
	}
	if runtime.GOOS == "darwin" {
		c.Service = service.NewLaunchd(paths.Label, paths.Plist)
	}
	return c, nil
}

// lookPath 는 절대 경로. 업데이트 뒤에도 쓰도록 심볼릭 링크는 풀지 않음.
func lookPath(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

func executable() (string, string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", "", err
	}
	return path, fmt.Sprintf("%s:%d:%d", path, st.Size(), st.ModTime().UnixNano()), nil
}

// Command 는 `squidward worker` 뒤의 인자를 처리.
func (c *CLI) Command(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	name, args := args[0], args[1:]
	fs := flag.NewFlagSet("worker "+name, flag.ExitOnError)
	parse := func() error {
		fs.Parse(args)
		if fs.NArg() > 0 {
			return errors.New(usage)
		}
		return nil
	}
	switch name {
	case "setup":
		server := fs.String("server", "", "server URL, asked if empty")
		worker := fs.String("name", "", "worker name, asked if empty")
		if err := parse(); err != nil {
			return err
		}
		return c.setup(ctx, *server, *worker)
	case "start":
		bin := fs.String("claude", "claude", "claude executable")
		if err := parse(); err != nil {
			return err
		}
		return c.start(ctx, *bin)
	case "stop":
		if err := parse(); err != nil {
			return err
		}
		return c.stop(ctx)
	case "status":
		if err := parse(); err != nil {
			return err
		}
		return c.status(ctx)
	case "logs":
		follow := fs.Bool("f", false, "follow")
		if err := parse(); err != nil {
			return err
		}
		return c.logs(ctx, *follow)
	case "run":
		opts := runFlags(fs)
		if err := parse(); err != nil {
			return err
		}
		return c.run(ctx, *opts)
	}
	return errors.New(usage)
}

func (c *CLI) say(format string, args ...any) { fmt.Fprintf(c.Out, format+"\n", args...) }

// interactive 는 입력이 터미널인지 확인.
func (c *CLI) interactive() bool { return term.IsTerminal(int(c.In.Fd())) }
