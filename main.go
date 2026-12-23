// Command todo is a small To-Do app for CS312 activities: one static binary
// with SQLite and the page embedded, configured only by environment variables.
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
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck())
		case "version":
			fmt.Println(version)
			return
		default:
			fmt.Fprintf(os.Stderr, "usage: todo [healthcheck|version]\n")
			os.Exit(2)
		}
	}
	if err := run(); err != nil {
		newLogger(os.Stdout, slog.LevelInfo).Error("exiting", "error", err.Error())
		os.Exit(1)
	}
}

func run() error {
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	logger := newLogger(os.Stdout, cfg.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	hostname, _ := os.Hostname()
	srv, err := NewServer(ctx, cfg, logger, version, hostname)
	if err != nil {
		return err
	}
	defer srv.Close()

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ln, err := net.Listen("tcp", httpServer.Addr)
	if err != nil {
		return err
	}
	logger.Info("listening",
		"version", version,
		"port", cfg.Port,
		"db_path", cfg.DBPath,
		"seed", cfg.Seed,
		"allow_reset", cfg.AllowReset,
		"allow_faults", cfg.AllowFaults,
	)
	logger.Debug("initial faults", "faults", cfg.Faults)

	return serve(ctx, stop, httpServer, ln, logger, shutdownGrace)
}

// shutdownGrace is how long open requests get to finish after SIGTERM or
// Ctrl-C. It fits inside the 10 seconds that docker stop and Compose wait
// before SIGKILL, so the app exits on its own even with a request stuck open.
const shutdownGrace = 8 * time.Second

// serve runs the server until ctx ends (SIGINT or SIGTERM), then lets open
// requests finish for up to grace. A second signal during that wait stops the
// process at once. Requests still open when grace runs out are cut off; that
// is a normal stop, not an error.
func serve(ctx context.Context, stop context.CancelFunc, httpServer *http.Server, ln net.Listener, logger *slog.Logger, grace time.Duration) error {
	errc := make(chan error, 1)
	go func() { errc <- httpServer.Serve(ln) }()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	stop() // restore default signal handling, so a second Ctrl-C exits now

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		logger.Warn("requests still open after the grace period, closing them", "grace", grace.String())
		httpServer.Close()
	}
	logger.Info("stopped")
	return nil
}

// healthcheck lets a Compose healthcheck probe the app in an image that has
// no shell or curl: it exits 0 if /healthz answers 200.
func healthcheck() int {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthz returned", resp.Status)
		return 1
	}
	return 0
}
