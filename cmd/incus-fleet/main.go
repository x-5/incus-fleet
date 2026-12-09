// Command incus-fleet runs the multi-cluster Incus management service.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/app"
	"github.com/mickeyzzc/incus-fleet/internal/config"
	"github.com/mickeyzzc/incus-fleet/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("incus-fleet", flag.ContinueOnError)
	flags.SetOutput(stderr)

	defaultConfig := os.Getenv("INCUS_FLEET_CONFIG")
	if defaultConfig == "" {
		defaultConfig = "/etc/incus-fleet/config.yaml"
	}
	defaultHealthURL := strings.TrimSpace(os.Getenv("INCUS_FLEET_HEALTH_URL"))
	if defaultHealthURL == "" {
		defaultHealthURL = "http://127.0.0.1:8080/api/v1/healthz"
	}

	configPath := flags.String("config", defaultConfig, "path to the YAML configuration file")
	showVersion := flags.Bool("version", false, "print version and exit")
	check := flags.Bool("check", false, "validate configuration and exit")
	healthcheck := flags.Bool("healthcheck", false, "probe the health endpoint and exit")
	healthURL := flags.String("health-url", defaultHealthURL, "URL probed by -healthcheck")

	if err := flags.Parse(args); err != nil {
		return 2
	}

	if *showVersion {
		_, _ = fmt.Fprintf(stdout, "incus-fleet %s (commit %s, built %s)\n", version.Version, version.Commit, version.BuildDate)
		return 0
	}

	if *healthcheck {
		if err := runHealthcheck(*healthURL); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	if *check {
		_, _ = fmt.Fprintf(stdout, "configuration valid: %d cluster(s), database %s\n", len(cfg.Clusters), cfg.Database.Driver)
		return 0
	}

	logger := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: parseLevel(cfg.Server.LogLevel)}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	application, err := app.New(ctx, cfg, logger)
	if err != nil {
		logger.Error("failed to initialize", "error", err)
		return 1
	}
	defer func() {
		if err := application.Close(); err != nil {
			logger.Warn("shutdown cleanup failed", "error", err)
		}
	}()

	if err := application.Run(ctx); err != nil {
		logger.Error("server stopped", "error", err)
		return 1
	}

	logger.Info("server stopped cleanly")
	return 0
}

func runHealthcheck(target string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil) //nolint:gosec // operator-configured local healthcheck URL
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req) //nolint:gosec // operator-configured local healthcheck URL
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("healthcheck: unexpected status %d", resp.StatusCode)
	}
	return nil
}

func parseLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
