package workerctl

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/zzzinho/squidward/internal/api"
	"github.com/zzzinho/squidward/internal/claude"
	"github.com/zzzinho/squidward/internal/worker"
)

type runOptions struct {
	config worker.Config
	claude string
	// service 는 서비스 관리자 아래의 실행. 로그는 파일로, 사람이 필요한 정지는 exit 0.
	service bool
}

func runFlags(fs *flag.FlagSet) *runOptions {
	var o runOptions
	fs.StringVar(&o.config.Server, "server", "", "server URL (default: setup value, "+defaultServer+")")
	fs.StringVar(&o.config.Name, "name", "", "worker name shown in the admin UI (default: setup value, hostname)")
	fs.DurationVar(&o.config.Heartbeat, "heartbeat", 30*time.Second, "heartbeat interval, shorter than the server lease")
	fs.DurationVar(&o.config.Timeout, "timeout", 10*time.Minute, "maximum run time of one job")
	fs.DurationVar(&o.config.RateLimitRest, "rate-limit-rest", 5*time.Minute, "rest after a rate limit")
	fs.StringVar(&o.claude, "claude", "claude", "claude executable")
	fs.BoolVar(&o.service, "service", false, "run under the service manager (used by start)")
	return &o
}

// run 은 워커를 이 프로세스에서 실행.
func (c *CLI) run(ctx context.Context, o runOptions) error {
	release, err := acquireLock(c.Paths)
	if err != nil {
		return err
	}
	var out io.Writer = os.Stderr
	if o.service {
		// launchd 가 이어 쓰는 파일이라 시작할 때만 비움.
		if st, err := os.Stat(c.Paths.CrashLog()); err == nil && st.Size() > maxCrashLog {
			os.Truncate(c.Paths.CrashLog(), 0)
		}
		out = &rotatingLog{path: c.Paths.Log(), max: maxLog}
	}
	log := slog.New(slog.NewTextHandler(out, nil))

	_, exeID, err := c.Executable()
	if err != nil {
		return err
	}
	state := State{PID: os.Getpid(), StartedAt: time.Now(), Service: o.service, Executable: exeID,
		Snapshot: worker.Snapshot{State: api.Idle, Version: worker.Version()}}
	// 상태 파일의 주인은 lock 을 쥔 워커 하나.
	save := func() {}
	if release != nil {
		defer release()
		save = func() {
			if err := writeState(c.Paths, state); err != nil {
				log.Warn("state file not written", "error", err)
			}
		}
	} else {
		log.Warn("another worker is running, status shows only that one")
	}

	err = c.work(ctx, o, log, &state, save)
	if !o.service {
		return err
	}
	// 다시 시작해도 같은 실패라 exit 0. 죽은 경우만 서비스 관리자가 다시 시작.
	if err != nil {
		log.Error("worker stopped", "reason", err.Error())
	}
	return nil
}

func (c *CLI) work(ctx context.Context, o runOptions, log *slog.Logger, state *State, save func()) error {
	// fail 은 워커를 만들기 전의 실패를 상태 파일에 남김.
	fail := func(cause worker.Cause, err error) error {
		state.State, state.Cause, state.Reason = api.Stopped, cause, err.Error()
		save()
		return err
	}
	saved, err := loadConfig(c.Paths)
	if err != nil {
		return fail("", err)
	}
	effective := saved.withEnv(c.Getenv)
	cfg := o.config
	cfg.Server = cmp.Or(cfg.Server, effective.Server, defaultServer)
	cfg.Name = cmp.Or(cfg.Name, effective.Name)
	cfg.Token = effective.Token
	if cfg.Name == "" {
		if cfg.Name, err = os.Hostname(); err != nil {
			cfg.Name = "worker"
		}
	}
	state.Server, state.ConfigRevision = cfg.Server, saved.Revision
	if cfg.Token == "" {
		return fail(worker.CauseToken, fmt.Errorf("%s 설정 또는 `squidward worker setup` 필요", tokenEnv))
	}
	path, err := c.LookPath(o.claude)
	if err != nil {
		return fail(worker.CauseRunner, errors.New("claude 실행 파일 없음: "+err.Error()))
	}
	state.Claude = path
	cfg.Observe = func(s worker.Snapshot) {
		state.Snapshot = s
		save()
	}
	w, err := worker.New(cfg, claude.Runner{Path: path}, log)
	if err != nil {
		return fail("", err)
	}
	log.Info("worker started", "server", cfg.Server)
	return w.Run(ctx)
}
