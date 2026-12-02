package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/agent"
	"github.com/vimarsh244/vidhikosh/internal/app"
	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/web"
)

func serve() error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(log)
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if cfg.Mode == "agent" {
		return runAgent(ctx, cfg, log)
	}
	a, err := app.New(cfg, version, log)
	if err != nil {
		return err
	}
	h, err := web.New(a)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: cfg.ListenAddr, Handler: h, ReadHeaderTimeout: 15 * time.Second, ReadTimeout: 5 * time.Minute, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	// Answer health checks while a large database is being restored.
	fail := make(chan error, 2)
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			fail <- err
		}
	}()
	log.Info("starting", "version", version, "storage", a.Store.Name(), "address", cfg.BaseURL)
	started := make(chan error, 1)
	go func() { started <- a.Start(ctx) }()
	select {
	case err := <-started:
		if err != nil {
			return err
		}
	case err := <-fail:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
	log.Info("ready", "role", a.Replica.Status().Role)
	var out error
	select {
	case <-ctx.Done():
		log.Info("stopping")
	case out = <-fail:
	case out = <-a.Fatal:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := a.Stop(sctx); err != nil {
		log.Error("stop", "err", err)
		out = errors.Join(out, err)
	}
	hctx, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := srv.Shutdown(hctx); err != nil {
		srv.Close()
	}
	log.Info("stopped")
	return out
}

// runAgent fetches for an app elsewhere.
func runAgent(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	c, err := httpx.New(httpx.Options{UserAgent: cfg.FetchUserAgent})
	if err != nil {
		return err
	}
	log.Info("agent started", "app", cfg.AgentURL)
	return (&agent.Agent{App: cfg.AgentURL, Token: cfg.AgentToken, Fetch: c.Direct(), Log: log, Work: 4}).Run(ctx)
}

func healthcheck() error {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	c := http.Client{Timeout: 4 * time.Second}
	r, err := c.Get("http://127.0.0.1:" + port + "/readyz")
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("not ready: %s", r.Status)
	}
	return nil
}
