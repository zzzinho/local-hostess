package workerctl

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/zzzinho/squidward/internal/mcp"
)

// MCP 는 `squidward mcp`. Out 은 프로토콜 전용이라 say 를 쓰지 않음.
func (c *CLI) MCP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	maxHold := fs.Duration("max-hold", time.Hour, "return a claimed job after this long")
	heartbeat := fs.Duration("heartbeat", 30*time.Second, "heartbeat interval, shorter than the server lease")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return errors.New("usage: squidward mcp [flags]")
	}
	// 클라이언트가 먼저 끝나도 SIGPIPE 로 죽지 않고 작업을 반납.
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP)
	defer stop()
	return mcp.Serve(ctx, mcp.Config{
		In: c.In, Out: c.Out, Connect: c.connection,
		MaxHold: *maxHold, Heartbeat: *heartbeat,
		Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
	})
}

// connection 은 setup 이 저장한 서버 주소와 토큰. 환경 변수가 우선.
func (c *CLI) connection() (server, token string, err error) {
	saved, err := loadConfig(c.Paths)
	if err != nil {
		return "", "", fmt.Errorf("%w. 터미널에서 `squidward worker setup` 으로 다시 저장", err)
	}
	cfg := saved.withEnv(c.Getenv)
	if cfg.Token == "" {
		return "", "", errors.New("워커 토큰 설정 없음. 터미널에서 `squidward worker setup` 실행")
	}
	if server, err = parseServer(cmp.Or(cfg.Server, defaultServer)); err != nil {
		return "", "", fmt.Errorf("%w. 터미널에서 `squidward worker setup` 실행", err)
	}
	return server, cfg.Token, nil
}
