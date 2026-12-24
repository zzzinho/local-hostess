// Command squidward 는 server, worker, mcp 하위 명령.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/zzzinho/squidward/internal/admin"
	"github.com/zzzinho/squidward/internal/server"
	"github.com/zzzinho/squidward/internal/store"
	"github.com/zzzinho/squidward/internal/workerctl"
)

const (
	callerTokensEnv = "SQUIDWARD_CALLER_TOKENS"
	// oldCallerTokenEnv 는 더는 읽지 않는 변수. 새 형식 안내에만 사용.
	oldCallerTokenEnv = "SQUIDWARD_CALLER_TOKEN"
	workerTokenEnv    = "SQUIDWARD_WORKER_TOKEN"
	adminTokenEnv     = "SQUIDWARD_ADMIN_TOKEN"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if !workerctl.Reported(err) {
			fmt.Fprintln(os.Stderr, "squidward:", err)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if len(args) > 0 {
		switch args[0] {
		case "server":
			return runServer(ctx, args[1:], log)
		case "worker":
			cli, err := workerctl.New()
			if err != nil {
				return err
			}
			return cli.Command(ctx, args[1:])
		case "mcp":
			cli, err := workerctl.New()
			if err != nil {
				return err
			}
			return cli.MCP(ctx, args[1:])
		}
	}
	return errors.New("usage: squidward server [flags] | squidward worker <command> | squidward mcp [flags]")
}

func runServer(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8080", "listen address")
	adminAddr := fs.String("admin-addr", "127.0.0.1:8081", "admin UI listen address, empty to disable")
	db := fs.String("db", "squidward.db", "SQLite database file")
	var opts store.Options
	fs.DurationVar(&opts.Lease, "lease", 2*time.Minute, "lease duration")
	fs.DurationVar(&opts.TTL, "ttl", 24*time.Hour, "expiry of queued jobs")
	fs.IntVar(&opts.MaxAttempts, "max-attempts", 3, "attempts before a job fails")
	fs.Parse(args)
	if opts.Lease <= 0 || opts.TTL <= 0 || opts.MaxAttempts <= 0 {
		return errors.New("lease, ttl and max-attempts must be positive")
	}
	callers, err := callersFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	cfg := server.Config{Callers: callers, WorkerToken: os.Getenv(workerTokenEnv)}
	if cfg.WorkerToken == "" {
		return fmt.Errorf("%s must be set", workerTokenEnv)
	}
	adminCfg := admin.Config{Token: os.Getenv(adminTokenEnv), WorkerToken: cfg.WorkerToken}
	for _, c := range callers {
		adminCfg.CallerTokens = append(adminCfg.CallerTokens, c.Token)
	}
	if *adminAddr != "" && adminCfg.Token == "" {
		return fmt.Errorf("%s must be set, or disable the admin UI with --admin-addr=\"\"", adminTokenEnv)
	}
	st, err := store.Open(*db, opts)
	if err != nil {
		return err
	}
	defer st.Close()
	handler, err := server.New(st, cfg, log)
	if err != nil {
		return err
	}
	listeners := []listener{{"listening", *addr, handler}}
	if *adminAddr != "" {
		ui, err := admin.New(st, adminCfg, log)
		if err != nil {
			return err
		}
		listeners = append(listeners, listener{"admin listening", *adminAddr, ui})
	}
	return serve(ctx, log, listeners)
}

func callersFromEnv(getenv func(string) string) ([]server.Caller, error) {
	spec := getenv(callerTokensEnv)
	if spec == "" {
		hint := fmt.Sprintf("형식: %s=이름=토큰,이름=토큰 (예: blog=<토큰>,report=<토큰>)", callerTokensEnv)
		if getenv(oldCallerTokenEnv) != "" {
			return nil, fmt.Errorf("%s 은 더는 지원하지 않음. %s", oldCallerTokenEnv, hint)
		}
		return nil, fmt.Errorf("%s must be set. %s", callerTokensEnv, hint)
	}
	callers, err := server.ParseCallers(spec)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", callerTokensEnv, err)
	}
	return callers, nil
}

type listener struct {
	message string
	addr    string
	handler http.Handler
}

// serve 는 모든 listener 를 연 뒤 ctx 가 끝나거나 하나가 실패할 때까지 제공.
func serve(ctx context.Context, log *slog.Logger, listeners []listener) error {
	var servers []*http.Server
	var opened []net.Listener
	for _, l := range listeners {
		ln, err := net.Listen("tcp", l.addr)
		if err != nil {
			return err
		}
		defer ln.Close()
		opened = append(opened, ln)
		servers = append(servers, &http.Server{
			Handler:           l.handler,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       time.Minute,
			IdleTimeout:       2 * time.Minute,
			// 종료 신호에 long poll 도 함께 종료.
			BaseContext: func(net.Listener) context.Context { return ctx },
		})
	}
	errc := make(chan error, len(servers))
	for i, srv := range servers {
		log.Info(listeners[i].message, "addr", opened[i].Addr().String())
		go func() { errc <- srv.Serve(opened[i]) }()
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var failed []error
	for _, srv := range servers {
		failed = append(failed, srv.Shutdown(shutdown))
	}
	return errors.Join(failed...)
}
