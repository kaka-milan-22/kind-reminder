package scheduler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/queue"
)

func TestNoCatchupAfterWeeksAndAtLatenessBoundary(t *testing.T) {
	now := time.Date(2026, 3, 8, 13, 0, 30, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		delay time.Duration
		count int
	}{
		{"outage", 30*24*time.Hour + 30*time.Second, 0},
		{"exact tolerance", 90 * time.Second, 1},
		{"outside tolerance", 150 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTestStore(t)
			s := New(st, nil, slog.Default(), Config{MaxLateness: 90 * time.Second})
			ctx := t.Context()
			job := makeJob("every-minute", "* * * * *", "America/New_York", now.Add(-tc.delay))
			if err := st.CreateJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			s.runOnce(ctx, now)
			s.runOnce(ctx, now)
			got, err := st.GetJob(ctx, job.ID)
			if err != nil || !got.NextRunAt.Equal(now.Add(30*time.Second)) || (got.LastRunAt != nil) != (tc.count == 1) {
				t.Fatalf("schedule after restart: %+v, %v", got, err)
			}
			execs, err := st.ListExecutions(ctx, job.ID)
			if err != nil || len(execs) != tc.count || s.QueueLen() != tc.count {
				t.Fatalf("executions=%v, queue=%d err=%v", execs, s.QueueLen(), err)
			}
		})
	}
}

func TestFailedEnqueueReleasesJobAndNeverReplays(t *testing.T) {
	st := newTestStore(t)
	s := New(st, nil, slog.Default(), Config{})
	q := s.dispatchQ.(*queue.MemoryQueue[task])
	q.CloseAndWait()
	now := time.Now().UTC().Truncate(time.Minute)
	job := makeJob("enqueue", "* * * * *", "UTC", now)
	ctx := t.Context()
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	s.runOnce(ctx, now)
	s.runOnce(ctx, now)
	execs, err := st.ListExecutions(ctx, job.ID)
	if err != nil || len(execs) != 1 || execs[0].Status != model.ExecutionFailed || execs[0].FinishedAt == nil || !strings.Contains(execs[0].Error, "enqueue") {
		t.Fatalf("failed dispatch: %+v, %v", execs, err)
	}
	if ok, err := st.InsertRunningExecution(ctx, "same", job.ID, &now, model.TriggerTypeCron, "", ""); ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := st.InsertRunningExecution(ctx, "manual", job.ID, nil, model.TriggerTypeManual, "", ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
}

type testStep func(context.Context) model.StepResult

func (f testStep) Execute(ctx context.Context, _ *model.RunContext, _ model.Step) model.StepResult {
	return f(ctx)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(until) {
			t.Fatal("condition timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestShutdownDrainsOrFinalizesEveryClaim(t *testing.T) {
	for _, tc := range []struct {
		name  string
		jobs  int
		grace time.Duration
		want  model.ExecutionStatus
	}{
		{"drain", 2, time.Second, model.ExecutionSuccess},
		{"cancel active buffered and blocked enqueue", 3, 50 * time.Millisecond, model.ExecutionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTestStore(t)
			s := New(st, nil, slog.Default(), Config{Workers: 1, QueueSize: 1, TickInterval: time.Hour, MaxLateness: time.Hour, ShutdownTimeout: tc.grace})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const ids = "abc"
			now := time.Now().UTC().Truncate(time.Minute)
			for i := 0; i < tc.jobs; i++ {
				id := ids[i : i+1]
				job := makeJob(id, "* * * * *", "UTC", now)
				job.Steps = []model.Step{{ID: id, StepID: "block", Type: "controlled", Retry: 3}}
				if err := st.CreateJob(ctx, job); err != nil {
					t.Fatal(err)
				}
			}
			release := make(chan struct{})
			var calls atomic.Int32
			s.pipeline.Executors["controlled"] = testStep(func(ctx context.Context) model.StepResult {
				calls.Add(1)
				select {
				case <-release:
					return model.StepResult{Status: "success"}
				case <-ctx.Done():
					return model.StepResult{Status: "failed", Error: ctx.Err().Error()}
				}
			})
			done := make(chan struct{})
			go func() { defer close(done); s.Start(ctx) }()
			// DB access while the third enqueue is blocked must be possible
			// with the store's single SQLite connection.
			readCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			waitFor(t, func() bool {
				execs, err := st.ListExecutions(readCtx, "")
				return err == nil && len(execs) == tc.jobs && s.QueueLen() == 1 && calls.Load() == 1
			})
			cancel()
			if tc.want == model.ExecutionSuccess {
				close(release)
			}
			select {
			case <-done:
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("shutdown blocked on worker or retry backoff")
			}
			execs, err := st.ListExecutions(t.Context(), "")
			if err != nil || len(execs) != tc.jobs || s.QueueLen() != 0 || s.IsRunning() {
				t.Fatalf("incomplete shutdown: %v, %v", execs, err)
			}
			steps, enqueueFailures := 0, 0
			for _, e := range execs {
				if e.Status != tc.want || e.FinishedAt == nil {
					t.Fatalf("execution not terminal: %+v", e)
				}
				steps += len(e.Steps)
				if strings.Contains(e.Error, "enqueue") {
					enqueueFailures++
				}
				if ok, err := st.InsertRunningExecution(t.Context(), "again-"+e.JobID, e.JobID, nil, model.TriggerTypeManual, "", ""); !ok || err != nil {
					t.Fatal(ok, err)
				}
			}
			if tc.want == model.ExecutionFailed && (steps != 1 || calls.Load() != 1 || enqueueFailures != 1) {
				t.Fatalf("steps=%d, calls=%d, blocked enqueue failures=%d", steps, calls.Load(), enqueueFailures)
			}
			if tc.want == model.ExecutionSuccess && (steps != 2 || calls.Load() != 2) {
				t.Fatal("did not drain buffered job")
			}
		})
	}
}

func TestStartupRecoveryRunsOnlyBeforeAdmission(t *testing.T) {
	st := newTestStore(t)
	s := New(st, nil, slog.Default(), Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if ok, err := st.InsertRunningExecution(ctx, "stale", "j", nil, model.TriggerTypeManual, "", ""); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := s.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.InsertRunningExecution(ctx, "new", "j", nil, model.TriggerTypeManual, "", ""); err != nil || !ok {
		t.Fatal(ok, err)
	}
	done := make(chan struct{})
	go func() { defer close(done); s.Start(ctx) }()
	waitFor(t, s.IsRunning)
	cancel()
	<-done
	for id, want := range map[string]model.ExecutionStatus{"stale": model.ExecutionFailed, "new": model.ExecutionRunning} {
		got, err := st.GetExecution(t.Context(), id)
		if err != nil || got.Status != want {
			t.Fatalf("%s: %+v %v", id, got, err)
		}
	}
}

func TestFinalizeErrorIsLogged(t *testing.T) {
	var log bytes.Buffer
	s := New(newTestStore(t), nil, slog.New(slog.NewTextHandler(&log, nil)), Config{})
	s.RunExecution(t.Context(), &model.Job{ID: "missing-job"}, "unknown-execution", nil, nil)
	if !strings.Contains(log.String(), "finalize execution failed") || !strings.Contains(log.String(), "unknown-execution") {
		t.Fatal(log.String())
	}
}

type fakeDelivery func(model.NotificationPayload, string) error

func (f fakeDelivery) Send(_ context.Context, p model.NotificationPayload, target string) error {
	return f(p, target)
}

func TestNotificationRetryAcrossCronAndManualExecutions(t *testing.T) {
	ctx := t.Context()
	st := newTestStore(t)
	for _, id := range []string{"ok", "flaky", "broken"} {
		if err := st.CreateChannelResource(ctx, &model.ChannelResource{ID: id, Type: model.ChannelTelegram, Config: []byte(`{"chat_id":"` + id + `"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	calls := map[string]map[string]int{}
	send := fakeDelivery(func(p model.NotificationPayload, target string) error {
		if calls[p.ExecutionID] == nil {
			calls[p.ExecutionID] = map[string]int{}
		}
		calls[p.ExecutionID][target]++
		if target == "broken" || (target == "flaky" && calls[p.ExecutionID][target] == 1) {
			return errors.New("unavailable")
		}
		return nil
	})
	s := New(st, notifier.Registry{"telegram": send}, slog.New(slog.NewTextHandler(io.Discard, nil)), Config{Workers: 1})
	s.pipeline.Backoff = func(int) time.Duration { return time.Millisecond }
	now := time.Now().UTC().Truncate(time.Minute)
	job := makeJob("notify", "* * * * *", "UTC", now)
	job.Steps = []model.Step{
		{ID: "one", StepID: "one", OrderIndex: 1, Type: "notification", Retry: 2, Config: []byte(`{"channels":["ok","flaky"]}`)},
		{ID: "two", StepID: "two", OrderIndex: 2, Type: "notification", Retry: 2, Config: []byte(`{"channels":["ok","broken"]}`), ContinueOnError: true},
		{ID: "three", StepID: "three", OrderIndex: 3, Type: "notification", Config: []byte(`{"channels":["ok"]}`)},
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	q := s.dispatchQ.(*queue.MemoryQueue[task])
	q.StartWorkers(ctx, func(c context.Context, x task) error { s.handleTask(c, x); return nil })
	s.runOnce(ctx, now)
	q.CloseAndWait()
	if ok, err := st.InsertRunningExecution(ctx, "manual", job.ID, nil, model.TriggerTypeManual, "", ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	s.RunExecution(ctx, job, "manual", nil, nil)
	execs, err := st.ListExecutions(ctx, job.ID)
	if err != nil || len(execs) != 2 {
		t.Fatal(execs, err)
	}
	for _, e := range execs {
		got := calls[e.ID]
		if got["ok"] != 3 || got["flaky"] != 2 || got["broken"] != 2 {
			t.Fatalf("delivery counts: %v", got)
		}
		if e.Status != model.ExecutionFailed || len(e.Steps) != 3 || e.Steps[0].Status != "success" ||
			e.Steps[0].Stdout != "2/2 channels sent" || e.Steps[0].Error != "" || e.Steps[1].Stdout != "1/2 channels sent" ||
			!strings.Contains(e.Error, "broken") || strings.Contains(e.Error, "flaky") || e.Steps[2].Status != "success" {
			t.Fatalf("aggregate result: %+v", e)
		}
	}
}
