package workerctl

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/service"
)

var errUnsupported = errors.New("백그라운드 실행은 macOS 만 지원. `squidward worker run` 으로 직접 실행")

func (c *CLI) start(ctx context.Context, bin string) error {
	if c.Service == nil {
		return errUnsupported
	}
	info, err := c.Service.Info(ctx)
	if err != nil {
		return err
	}
	if !info.Loaded && locked(c.Paths) {
		return errors.New("터미널의 `worker run` 이 실행 중. 종료 뒤 다시 실행")
	}
	exe, exeID, err := c.Executable()
	if err != nil {
		return err
	}
	path, lookErr := c.LookPath(bin)

	restart := ""
	if info.Loaded && info.PID > 0 {
		cfg, err := loadConfig(c.Paths)
		if err != nil {
			return err
		}
		st, err := readState(c.Paths)
		if err != nil {
			return err
		}
		if st != nil && st.PID == info.PID && st.State != api.Stopped && locked(c.Paths) {
			// claude 를 못 찾는 셸에서 부른 경우는 실행 중인 것을 그대로 둠.
			same := st.ConfigRevision == cfg.Revision && st.Executable == exeID && (lookErr != nil || st.Claude == path)
			if same {
				c.say("이미 실행 중 (pid %d). 상태: squidward worker status", info.PID)
				return nil
			}
			restart = "설정이나 실행 파일이 바뀌어 다시 시작"
			if st.JobID != "" {
				restart += ". 하던 작업은 서버에 반납"
			}
		}
	}

	cfg, err := c.preflight(ctx, path, lookErr)
	if err != nil {
		return err
	}
	if warning := plaintextWarning(cfg.Server); warning != "" {
		c.say("%s", warning)
	}
	if restart != "" {
		c.say("%s", restart)
	}

	since := time.Now()
	spec := service.Spec{
		Args:     []string{exe, "worker", "run", "--service", "--claude=" + path},
		Env:      c.serviceEnv(),
		ErrorLog: c.Paths.CrashLog(),
	}
	// launchd 가 만들면 0644 라 먼저 소유자 전용으로 만듦.
	if err := createPrivate(c.Paths.CrashLog()); err != nil {
		return err
	}
	if err := c.Service.Install(ctx, spec); err != nil {
		return err
	}
	return c.awaitStart(ctx, since)
}

// preflight 는 백그라운드 워커가 볼 설정으로 점검하고 처음 실패한 것을 알림.
// 셸의 환경 변수는 백그라운드에 전달되지 않으므로 저장된 값만 사용.
func (c *CLI) preflight(ctx context.Context, claudePath string, lookErr error) (Config, error) {
	cfg, err := loadConfig(c.Paths)
	if err != nil {
		return cfg, fmt.Errorf("%w\n다음: squidward worker setup", err)
	}
	if cfg.Server == "" || cfg.Token == "" {
		return cfg, errors.New("저장된 설정 없음\n다음: squidward worker setup")
	}
	saved := map[string]string{serverEnv: cfg.Server, tokenEnv: cfg.Token, nameEnv: cfg.Name}
	for name := range maps.Keys(saved) {
		if v := c.Getenv(name); v != "" && v != saved[name] {
			c.say("주의: %s 는 백그라운드 워커에 전달되지 않음. 저장된 값 사용", name)
		}
	}
	if lookErr != nil {
		return cfg, errors.New("claude 실행 파일 없음\n다음: Claude Code 설치 (https://code.claude.com/docs/en/setup) 뒤 `squidward worker start`, 또는 `squidward worker start --claude <경로>`")
	}
	in, err := c.Claude(claudePath).LoggedIn(ctx)
	if err != nil {
		return cfg, fmt.Errorf("claude 로그인 확인 실패 (%s): %w\n다음: %s auth status", claudePath, err, claudePath)
	}
	if !in {
		return cfg, errors.New("claude 로그아웃 상태\n다음: claude auth login")
	}
	switch err := c.Ping(ctx, cfg.Server, cfg.Token); {
	case errors.Is(err, errTokenRejected):
		return cfg, fmt.Errorf("%w\n다음: squidward worker setup", err)
	case err != nil:
		return cfg, fmt.Errorf("%w\n다음: 서버 %s 실행 확인. 주소 변경은 squidward worker setup", err, cfg.Server)
	}
	return cfg, nil
}

// serviceEnv 는 launchd 의 기본 PATH 에 없는 실행 파일(node 등)을 위해 현재 셸의 PATH 를 전달.
func (c *CLI) serviceEnv() map[string]string {
	env := map[string]string{}
	var dirs []string
	for _, dir := range filepath.SplitList(c.Getenv("PATH")) {
		if filepath.IsAbs(dir) {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) > 0 {
		env["PATH"] = strings.Join(dirs, string(filepath.ListSeparator))
	}
	if c.Paths.Home != "" {
		env[homeEnv] = c.Paths.Home
	}
	return env
}

// awaitStart 는 새 워커가 서버에 접속하거나 멈출 때까지 대기.
func (c *CLI) awaitStart(ctx context.Context, since time.Time) error {
	deadline := time.Now().Add(c.StartWait)
	for {
		st, err := readState(c.Paths)
		if err != nil {
			return err
		}
		if st != nil && st.StartedAt.After(since) {
			if st.State == api.Stopped {
				return fmt.Errorf("워커가 바로 멈춤: %s\n다음: squidward worker status", st.Reason)
			}
			if st.Connected && locked(c.Paths) {
				c.say("워커 시작, 서버 접속 확인 (pid %d). 다음 로그인부터 자동 시작", st.PID)
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s 안에 서버 접속을 확인하지 못함\n다음: squidward worker status, squidward worker logs", c.StartWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *CLI) stop(ctx context.Context) error {
	if c.Service == nil {
		return errUnsupported
	}
	info, err := c.Service.Info(ctx)
	if err != nil {
		return err
	}
	// 등록이 없어도 남은 정의를 지워 다음 로그인의 자동 시작을 막음.
	if err := c.Service.Uninstall(ctx); err != nil {
		return err
	}
	switch {
	case info.Loaded:
		c.say("워커 정지. 자동 시작 해제")
	case locked(c.Paths):
		c.say("백그라운드 워커 없음. 터미널의 `worker run` 은 Ctrl-C 로 종료")
	default:
		c.say("워커가 실행 중이 아님")
	}
	return nil
}
