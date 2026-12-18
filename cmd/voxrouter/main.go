// Command voxrouter runs the speech-to-text gateway.
package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/providers"
	"github.com/bykclk/voxrouter/internal/router"
	"github.com/bykclk/voxrouter/internal/server"
	"github.com/bykclk/voxrouter/internal/store"
)

func main() {
	configPath := flag.String("config", cmp.Or(os.Getenv("VOXROUTER_CONFIG"), "voxrouter.yaml"), "config file")
	envFile := flag.String("env-file", ".env", "optional KEY=VALUE file loaded before the config (existing env wins)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := loadEnvFile(*envFile); err != nil {
		log.Error("could not read env file", "file", *envFile, "error", err)
		os.Exit(1)
	}
	if err := run(*configPath, log); err != nil {
		log.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run(configPath string, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("config %s: %w", configPath, err)
	}
	st, err := store.Open(cfg.Storage.Path)
	if err != nil {
		return fmt.Errorf("storage %s: %w", cfg.Storage.Path, err)
	}
	defer st.Close()

	entries, err := providers.Entries(ctx, cfg.Providers)
	if err != nil {
		return err
	}
	rc := cfg.Routing
	rt := router.New(entries, router.Options{
		Strategy:    router.Strategy(rc.Strategy),
		MaxAttempts: rc.MaxAttempts,
		Timeout:     rc.Timeout.Std(),
		Weights:     rc.Weights,
		Health: router.HealthConfig{
			FailureThreshold: rc.Circuit.FailureThreshold,
			OpenFor:          rc.Circuit.OpenFor.Std(),
			MaxOpenFor:       rc.Circuit.MaxOpenFor.Std(),
		},
	}, router.Deps{Recorder: st, Log: log})

	hist, err := st.QuotaHistory(ctx, time.Now())
	if err != nil {
		return fmt.Errorf("restoring quota state: %w", err)
	}
	rt.Restore(hist)

	usable := 0
	for _, e := range entries {
		if e.Disabled != "" {
			log.Warn("provider disabled", "id", e.ID, "type", e.Type, "reason", e.Disabled)
			continue
		}
		usable++
		log.Info("provider ready", "id", e.ID, "type", e.Type, "model", e.Model, "costPerMinute", e.CostPerMinute)
	}
	if usable == 0 {
		log.Warn("no usable providers: every request will fail until one is configured")
	}

	srv := server.New(cfg, rt, st, log)
	if !srv.AuthEnabled() {
		log.Warn("no project API keys configured: the gateway is open to anyone who can reach it")
	}
	hs := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Minute, // room for large uploads on slow links
		IdleTimeout:       2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("voxrouter listening", "addr", cfg.Server.Addr, "strategy", rc.Strategy, "db", cfg.Storage.Path)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down, waiting for in-flight requests")
	sctx, cancel := context.WithTimeout(context.Background(), cmp.Or(rc.Timeout.Std(), time.Minute)+5*time.Second)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// loadEnvFile sets KEY=VALUE pairs from path, never overriding variables
// that are already set. A missing file is fine.
func loadEnvFile(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return sc.Err()
}
