// Command localhostess 는 server 와 worker 하위 명령.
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
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zzzinho/local-hostess/internal/admin"
	"github.com/zzzinho/local-hostess/internal/claude"
	"github.com/zzzinho/local-hostess/internal/server"
	"github.com/zzzinho/local-hostess/internal/store"
	"github.com/zzzinho/local-hostess/internal/worker"
)

const (
	callerTokenEnv = "LOCALHOSTESS_CALLER_TOKEN"
	workerTokenEnv = "LOCALHOSTESS_WORKER_TOKEN"
	adminTokenEnv  = "LOCALHOSTESS_ADMIN_TOKEN"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "localhostess:", err)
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
			return runWorker(ctx, args[1:], log)
		}
	}
	return errors.New("usage: localhostess server|worker [flags]")
}

func runServer(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8080", "listen address")
	adminAddr := fs.String("admin-addr", "127.0.0.1:8081", "admin UI listen address, empty to disable")
	db := fs.String("db", "localhostess.db", "SQLite database file")
	var opts store.Options
	fs.DurationVar(&opts.Lease, "lease", 2*time.Minute, "lease duration")
	fs.DurationVar(&opts.TTL, "ttl", 24*time.Hour, "expiry of queued jobs")
	fs.IntVar(&opts.MaxAttempts, "max-attempts", 3, "attempts before a job fails")
	fs.Parse(args)
	if opts.Lease <= 0 || opts.TTL <= 0 || opts.MaxAttempts <= 0 {
		return errors.New("lease, ttl and max-attempts must be positive")
	}
	cfg := server.Config{CallerToken: os.Getenv(callerTokenEnv), WorkerToken: os.Getenv(workerTokenEnv)}
	if cfg.CallerToken == "" || cfg.WorkerToken == "" {
		return fmt.Errorf("%s and %s must be set", callerTokenEnv, workerTokenEnv)
	}
	adminCfg := admin.Config{Token: os.Getenv(adminTokenEnv), CallerToken: cfg.CallerToken, WorkerToken: cfg.WorkerToken}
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

func runWorker(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("worker", flag.ExitOnError)
	var cfg worker.Config
	fs.StringVar(&cfg.Server, "server", "http://127.0.0.1:8080", "server URL")
	fs.DurationVar(&cfg.Heartbeat, "heartbeat", 30*time.Second, "heartbeat interval, shorter than the server lease")
	fs.DurationVar(&cfg.Timeout, "timeout", 10*time.Minute, "maximum run time of one job")
	fs.DurationVar(&cfg.RateLimitRest, "rate-limit-rest", 5*time.Minute, "rest after a rate limit")
	bin := fs.String("claude", "claude", "claude executable")
	host, err := os.Hostname()
	if err != nil {
		host = "worker"
	}
	fs.StringVar(&cfg.Name, "name", host, "worker name shown in the admin UI")
	fs.Parse(args)
	cfg.Token = os.Getenv(workerTokenEnv)
	if cfg.Token == "" {
		return fmt.Errorf("%s must be set", workerTokenEnv)
	}
	path, err := exec.LookPath(*bin)
	if err != nil {
		return err
	}
	// 작업 디렉터리를 바꿔 실행하므로 절대 경로.
	if path, err = filepath.Abs(path); err != nil {
		return err
	}
	w, err := worker.New(cfg, claude.Runner{Path: path}, log)
	if err != nil {
		return err
	}
	log.Info("worker started", "server", cfg.Server)
	return w.Run(ctx)
}
