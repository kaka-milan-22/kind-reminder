package monitor

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/pipeline"
	"crontab-reminder/internal/store"
)

type fakeNotifier func(context.Context, model.NotificationPayload, string) error

func (f fakeNotifier) Send(ctx context.Context, p model.NotificationPayload, target string) error {
	return f(ctx, p, target)
}

func setup(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, id := range []string{"ops", "work"} {
		if err := st.CreateChannelResource(t.Context(), &model.ChannelResource{ID: id, Type: model.ChannelTelegram, Config: []byte(`{"chat_id":"` + id + `"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func TestWatchdogStartupCadenceDisabledAndCancellation(t *testing.T) {
	st := setup(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for name, expr := range map[string]string{
		"minute": "* * * * *", "five": "*/5 * * * *", "weekday": "*/5 9-17 * * MON-FRI",
		"disabled": "*/6 * * * *", "next": "0 * * * *", "unmonitored": "0 * * * *",
	} {
		start := now
		if name != "next" {
			start = now.Add(-time.Hour)
		}
		job := model.Job{ID: name, Title: "fixture", Enabled: name != "disabled", CronExpr: expr, Timezone: "UTC", NextRunAt: now, UpdatedAt: start, CreatedAt: start}
		if name != "unmonitored" {
			job.Watchdog = &model.Watchdog{MaxSuccessInterval: "1m", Channels: []string{"ops"}}
		}
		if err := st.CreateJob(t.Context(), &job); err != nil {
			t.Fatal(err)
		}
	}
	events := make(chan model.NotificationPayload, 4)
	stopped := make(chan struct{})
	send := fakeNotifier(func(ctx context.Context, p model.NotificationPayload, target string) error {
		if target != "ops" {
			t.Errorf("wrong target %s", target)
		}
		events <- p
		if p.JobID == "next" {
			defer close(stopped)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	m := New(st, notifier.Registry{"telegram": send}, slog.New(slog.DiscardHandler))
	ticks := make(chan time.Time, 2)
	m.now = func() time.Time { return now }
	m.ticker = func(d time.Duration) (<-chan time.Time, func()) {
		if d != 300*time.Second {
			t.Errorf("ticker period %s", d)
		}
		return ticks, func() {}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	defer func() { cancel(); <-done }()
	nextEvent := func() model.NotificationPayload {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(2 * time.Second):
			t.Fatal("watchdog event timed out")
		}
		return model.NotificationPayload{}
	}
	if e := nextEvent(); e.JobID != "disabled" || !strings.Contains(e.Message, "disabled") || !e.TriggeredAt.Equal(now) {
		t.Fatalf("unexpected startup alert: %+v", e)
	}
	ticks <- now.Add(5 * time.Minute)
	if e := nextEvent(); e.JobID != "next" || !e.TriggeredAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("unexpected check: %+v", e)
	}
	// The notifier still blocks. SQLite and the independent check must remain available.
	read, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := st.CheckWatchdogs(read, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if a, err := st.TakeAlert(read); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("repeat alert", a, err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("monitor ignored cancellation")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("shutdown did not join notification")
	}
	if len(events) != 0 {
		t.Fatal("unexpected duplicate notification")
	}
}

func TestWatchdogPendingBeforeCronChange(t *testing.T) {
	for _, order := range []string{"failure-before-drain", "failure-after-drain", "return-to-hourly"} {
		t.Run(order, func(t *testing.T) {
			st := setup(t)
			ctx := t.Context()
			now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			job := model.Job{ID: "j", Title: "fixture", CronExpr: "0 * * * *", Timezone: "UTC", Enabled: true,
				UpdatedAt: now.Add(-time.Hour), CreatedAt: now.Add(-time.Hour), NextRunAt: now,
				Watchdog:      &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"ops"}},
				FailurePolicy: &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"ops"}, AutoDisable: true}}
			if err := st.CreateJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			var sent []string
			send := fakeNotifier(func(_ context.Context, p model.NotificationPayload, target string) error {
				sent = append(sent, target+"/"+p.Title)
				return nil
			})
			m := New(st, notifier.Registry{"telegram": send}, slog.New(slog.DiscardHandler))
			m.now = func() time.Time { return now }
			drain := func(want string) {
				t.Helper()
				m.drain(ctx)
				if strings.Join(sent, ",") != want {
					t.Fatalf("sent %v, want %q", sent, want)
				}
				sent = nil
			}
			if err := st.CheckWatchdogs(ctx, now); err != nil {
				t.Fatal(err)
			}
			select {
			case <-st.AlertsReady():
			default:
				t.Fatal("expected queued watchdog alert")
			}
			job.CronExpr = "*/5 * * * *"
			job.UpdatedAt = now
			if err := st.UpdateJob(ctx, &job); err != nil {
				t.Fatal(err)
			}
			if order != "failure-before-drain" {
				drain("")
			}
			if order == "return-to-hourly" {
				now = now.Add(5 * time.Minute)
				job.CronExpr, job.UpdatedAt = "0 * * * *", now
				if err := st.UpdateJob(ctx, &job); err != nil {
					t.Fatal(err)
				}
				if err := st.CheckWatchdogs(ctx, now); err != nil {
					t.Fatal(err)
				}
				drain("ops/Kind Reminder watchdog")
				return
			}
			fail := func(id string, after time.Duration) {
				t.Helper()
				now = now.Add(after)
				if ok, err := st.InsertRunningExecution(ctx, id, job.ID, nil, model.TriggerTypeManual, "", ""); err != nil || !ok {
					t.Fatal(ok, err)
				}
				if err := st.MarkExecutionFinished(ctx, id, model.ExecutionFailed, now, "fixture"); err != nil {
					t.Fatal(err)
				}
			}
			fail("threshold", time.Minute)
			drain("ops/Kind Reminder failure")
			if got, err := st.GetJob(ctx, job.ID); err != nil || got.Enabled {
				t.Fatal("expected auto_disable", got, err)
			}
			fail("inside-cooldown", 59*time.Minute)
			drain("")
			fail("cooldown-expired", time.Minute)
			drain("ops/Kind Reminder failure")
		})
	}
}

func TestFailurePolicyCountsExecutionsNotRetriesOrAlerts(t *testing.T) {
	st := setup(t)
	ctx := t.Context()
	job := model.Job{ID: "j", Title: "fixture", CronExpr: "* * * * *", Timezone: "UTC", Enabled: true, NextRunAt: time.Now(),
		Watchdog:      &model.Watchdog{MaxSuccessInterval: "1m", Channels: []string{"ops"}},
		FailurePolicy: &model.FailurePolicy{ConsecutiveFailures: 2, AlertChannels: []string{"ops"}, NotifyOnRecovery: true},
		Steps:         []model.Step{{ID: "one", StepID: "one", Type: "notification", Retry: 3, Config: []byte(`{"channels":["work"]}`)}}}
	if err := st.CreateJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	var sends int
	var alerts []string
	send := fakeNotifier(func(ctx context.Context, p model.NotificationPayload, target string) error {
		if target == "work" {
			sends++
			if sends <= 6 {
				return errors.New("synthetic failure")
			}
			return nil
		}
		alerts = append(alerts, p.Title)
		return errors.New("alert transport unavailable")
	})
	reg := notifier.Registry{"telegram": send}
	log := slog.New(slog.DiscardHandler)
	runner := pipeline.New(st, reg, log)
	runner.Backoff = func(int) time.Duration { return 0 }
	m := New(st, reg, log)
	if err := st.CheckWatchdogs(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"fail1", "fail2", "success", "success2"} {
		if ok, err := st.InsertRunningExecution(ctx, id, job.ID, nil, model.TriggerTypeManual, "", ""); !ok || err != nil {
			t.Fatal(ok, err)
		}
		e, err := runner.Run(ctx, model.RunContext{ExecutionID: id, JobID: job.ID, Job: &job}, job.Steps)
		if err != nil || (e.Status == model.ExecutionFailed) != (i < 2) {
			t.Fatal(e, err)
		}
		m.drain(ctx)
		if len(alerts) != []int{0, 1, 2, 2}[i] {
			t.Fatalf("incorrect incident count: %v", alerts)
		}
	}
	if sends != 8 || !strings.Contains(alerts[0], "failure") || !strings.Contains(alerts[1], "recovery") {
		t.Fatal(sends, alerts)
	}
	rows, err := st.ListExecutionsOpts(ctx, store.ListExecutionsOpts{IncludeAdhoc: true})
	if err != nil || len(rows) != 4 {
		t.Fatal("alerts created executions", len(rows), err)
	}
}
