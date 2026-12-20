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
	"sync"
	"syscall"
	"time"

	"crontab-reminder/internal/api"
	"crontab-reminder/internal/config"
	"crontab-reminder/internal/monitor"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/scheduler"
	"crontab-reminder/internal/store"
)

func main() {
	// Database, journal and task-created files are private by default.
	syscall.Umask(0o077)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("load config", "err", err)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = serve(ctx, cfg, net.JoinHostPort("", cfg.ServerPort), logger)
	cancel()
	if err != nil {
		logger.Error("server failed", "err", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, cfg config.Config, addr string, logger *slog.Logger) error {
	// A bind failure must not touch the database or start any jobs.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return serveListener(ctx, cfg, ln, logger)
}

func serveListener(ctx context.Context, cfg config.Config, ln net.Listener, logger *slog.Logger) (err error) {
	defer ln.Close() // Includes errors before http.Server.Serve takes ownership.
	st, err := store.OpenForServer(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	// HTTP releases the port before draining. Keep the database lock until
	// the workers and handlers have joined and SQLite has closed.
	defer func() { err = errors.Join(err, st.Close()) }()

	const grace = 10 * time.Second
	notifiers := notifier.Registry{}
	if cfg.TelegramBotToken != "" {
		notifiers["telegram"] = notifier.NewTelegramNotifier(cfg.TelegramBotToken)
	}
	if cfg.SMTPHost != "" && cfg.SMTPFrom != "" {
		notifiers["email"] = notifier.NewEmailNotifier(notifier.EmailConfig{
			Host: cfg.SMTPHost,
			Port: cfg.SMTPPort,
			User: cfg.SMTPUser,
			Pass: cfg.SMTPPass,
			From: cfg.SMTPFrom,
		})
	}
	if cfg.Webhook.Enabled {
		notifiers["webhook"] = notifier.NewWebhookNotifier(cfg.Webhook.BaseURL, cfg.Webhook.Timeout)
	}

	s := scheduler.New(st, notifiers, logger, scheduler.Config{
		TickInterval:    30 * time.Second,
		Workers:         cfg.QueueConfig.Workers,
		QueueSize:       cfg.QueueConfig.Size,
		QueueType:       cfg.QueueConfig.Type,
		RateLimitPerSec: cfg.QueueConfig.RateLimitPerSec,
		MaxLateness:     cfg.SchedulerMaxLateness,
		ShutdownTimeout: grace,
	})

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := s.Prepare(ctx); err != nil {
		return fmt.Errorf("recover stale executions: %w", err)
	}

	apiServer := api.New(st, cfg.APIToken, api.StatsConfig{
		TelegramToken: cfg.TelegramBotToken,
		SMTPHost:      cfg.SMTPHost,
		SMTPPort:      cfg.SMTPPort,
		SMTPUser:      cfg.SMTPUser,
		SMTPPass:      cfg.SMTPPass,
		SMTPFrom:      cfg.SMTPFrom,
		Webhook:       cfg.Webhook,
		Scheduler:     s,
	}, notifiers, s)
	httpServer := &http.Server{
		Addr:    ln.Addr().String(),
		Handler: apiServer.Router(),
		// WriteTimeout is intentionally 0: synchronous endpoints (/send,
		// /jobs/{id}/trigger?wait=true) can legitimately run longer than any
		// fixed write deadline. Fast routes are bounded by a per-route
		// http.TimeoutHandler in the router; long handlers manage their own
		// ctx deadlines (per-step timeout / wait timeout).
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	var background sync.WaitGroup
	watch := monitor.New(st, notifiers, logger)
	background.Go(func() { watch.Run(ctx) })
	background.Go(func() { s.Start(ctx) })
	if cfg.HistoryRetention > 0 {
		background.Go(func() { st.RunRetention(ctx, cfg.HistoryRetention, logger) })
	}
	background.Go(func() {
		<-ctx.Done()
		apiServer.StopIntake()
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), grace)
		defer cancelShutdown()
		apiDone := make(chan struct{})
		go func() {
			defer close(apiDone)
			apiServer.Shutdown(shutdownCtx)
		}()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			logger.Warn("HTTP drain interrupted", "error", err)
			if err := httpServer.Close(); err != nil {
				logger.Error("close HTTP server", "error", err)
			}
		}
		<-apiDone
	})

	logger.Info("server started",
		"port", cfg.ServerPort,
		"dashboard", fmt.Sprintf("http://localhost:%s/ui", cfg.ServerPort))
	err = httpServer.Serve(ln)
	cancel() // Also stop workers on listener failure.
	background.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
