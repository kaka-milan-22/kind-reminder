package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"crontab-reminder/internal/config"
	"crontab-reminder/internal/model"
	"crontab-reminder/internal/store"
)

func serverFixture(t *testing.T) (config.Config, *store.Store, model.Job) {
	t.Helper()
	cfg := config.Config{
		DBPath:               filepath.Join(t.TempDir(), "startup.db"),
		SchedulerMaxLateness: time.Hour,
		QueueConfig:          config.QueueConfig{Workers: 1, Size: 1},
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().UTC().Truncate(time.Minute)
	job := model.Job{
		ID: "due", Title: "fixture", CronExpr: "0 0 * * *", Timezone: "UTC",
		Enabled: true, CreatedAt: now, UpdatedAt: now, NextRunAt: now,
	}
	return cfg, st, job
}

func TestBindFailureDoesNotRecoverOrSchedule(t *testing.T) {
	cfg, st, job := serverFixture(t)
	ctx := t.Context()
	if err := st.CreateJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.InsertRunningExecution(ctx, "live", "other", nil, model.TriggerTypeManual, "", ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	err = serve(ctx, cfg, occupied.Addr().String(), slog.New(slog.DiscardHandler))
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("expected bind failure, got %v", err)
	}
	rows, err := st.ListExecutions(ctx, "")
	if err != nil || len(rows) != 1 || rows[0].ID != "live" || rows[0].Status != model.ExecutionRunning || rows[0].FinishedAt != nil {
		t.Fatalf("failed startup touched execution history: %+v, %v", rows, err)
	}
	got, err := st.GetJob(ctx, job.ID)
	if err != nil || got.LastRunAt != nil || !got.NextRunAt.Equal(job.NextRunAt) || !got.UpdatedAt.Equal(job.UpdatedAt) {
		t.Fatalf("failed startup advanced the schedule: %+v, %v", got, err)
	}
}

func TestCanceledRecoveryReleasesListenerAndOwnership(t *testing.T) {
	cfg := config.Config{DBPath: filepath.Join(t.TempDir(), "fresh.db")}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := serveListener(ctx, cfg, ln, slog.New(slog.DiscardHandler)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled recovery, got %v", err)
	}
	rebound, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer rebound.Close()
	next, err := store.OpenForServer(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
}

type observedListener struct {
	net.Listener
	once   sync.Once
	closed chan struct{}
}

func (l *observedListener) Close() error {
	err := l.Listener.Close()
	l.once.Do(func() { close(l.closed) })
	return err
}

func TestOwnershipSurvivesHTTPShutdownUntilWorkerDrains(t *testing.T) {
	cfg, st, job := serverFixture(t)
	logger := slog.New(slog.DiscardHandler)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer webhook.Close()
	defer unblock()
	raw, err := json.Marshal(map[string]string{"url": webhook.URL})
	if err != nil {
		t.Fatal(err)
	}
	job.Steps = []model.Step{{ID: "step", StepID: "block", Type: "webhook", Config: raw}}
	if err := st.CreateJob(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	ln := &observedListener{Listener: listener, closed: make(chan struct{})}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	var firstErr error
	go func() {
		defer close(done)
		firstErr = serveListener(ctx, cfg, ln, logger)
	}()
	defer func() {
		stop()
		unblock()
		<-done
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("first server failed: %v", firstErr)
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start")
	}
	stop()
	select {
	case <-ln.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("listener did not close during drain")
	}

	// The HTTP port is free, but the original worker still owns its row.
	other := cfg
	other.DBPath = "file:" + cfg.DBPath + "?mode=rw"
	attempt, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := serve(attempt, other, addr, logger); !errors.Is(err, store.ErrDatabaseInUse) {
		t.Fatalf("second startup should refuse database ownership, got %v", err)
	}
	rows, err := st.ListExecutions(t.Context(), job.ID)
	if err != nil || len(rows) != 1 || rows[0].Status != model.ExecutionRunning || rows[0].FinishedAt != nil {
		t.Fatalf("takeover released a live execution: %+v, %v", rows, err)
	}
	unblock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("first server did not join the worker")
	}
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	e, err := st.GetExecution(t.Context(), rows[0].ID)
	if err != nil || e.Status != model.ExecutionSuccess || len(e.Steps) != 1 {
		t.Fatalf("drain lost terminal state: %+v, %v", e, err)
	}

	// A clean handoff must free both the port and the lock, and the new
	// owner must still recover rows left behind by an interrupted process.
	if ok, err := st.InsertRunningExecution(t.Context(), "stale", job.ID, nil, model.TriggerTypeManual, "", ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	next, cancelNext := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelNext()
	exited := make(chan error, 1)
	go func() { exited <- serve(next, cfg, addr, logger) }()
	for {
		select {
		case err := <-exited:
			t.Fatalf("new owner exited before recovery: %v", err)
		case <-time.After(5 * time.Millisecond):
			recovered, err := st.GetExecution(t.Context(), "stale")
			if err != nil {
				t.Fatal(err)
			}
			if recovered.Status == model.ExecutionFailed && recovered.FinishedAt != nil {
				cancelNext()
				if err := <-exited; err != nil {
					t.Fatal(err)
				}
				return
			}
		}
	}
}
