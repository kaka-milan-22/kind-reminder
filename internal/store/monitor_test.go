package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	cronx "crontab-reminder/internal/cron"
	"crontab-reminder/internal/model"
)

func terminal(t *testing.T, st *Store, id, job string, status model.ExecutionStatus, at time.Time) {
	t.Helper()
	ctx := t.Context()
	if ok, err := st.InsertRunningExecution(ctx, id, job, nil, model.TriggerTypeManual, "", ""); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := st.MarkExecutionFinished(ctx, id, status, at, ""); err != nil {
		t.Fatal(err)
	}
}

func assertAlerts(t *testing.T, st *Store, want ...string) {
	t.Helper()
	for _, expected := range want {
		a, err := st.TakeAlert(t.Context())
		if err != nil || a.Kind+"/"+a.ChannelID != expected {
			t.Fatalf("want %s got %+v, %v", expected, a, err)
		}
	}
	if a, err := st.TakeAlert(t.Context()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unexpected alert %+v, %v", a, err)
	}
}

func TestWatchdogScheduleEligibility(t *testing.T) {
	// Friday just before the last active slot. The next pair spans a weekend.
	friday := time.Date(2026, 1, 2, 9, 54, 0, 0, time.UTC)
	spring := time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		expr, zone string
		now        time.Time
		want       bool
	}{
		{"* * * * *", "UTC", friday, false},
		{"*/5 * * * *", "UTC", friday, false},
		{"*/6 * * * *", "UTC", friday, true},
		{"0 * * * *", "UTC", friday, true},
		{"*/5 9 * * MON-FRI", "UTC", friday, false},
		{"*/6 9 * * MON-FRI", "UTC", friday, true},
		{"2,7,45 9-17 * * 1-5", "Asia/Shanghai", friday, false},
		{"0,59 9 * * *", "UTC", friday, true},
		{"0,59 9,10 * * *", "UTC", friday, false},
		{"*/7 * * * *", "UTC", friday, false}, // :56 to :00 is four minutes
		{"*/7 9 * * *", "UTC", friday, true},
		// Local 01:55 to 03:00 on a spring-forward day takes five minutes.
		{"0,55 1,3 * * *", "America/New_York", spring, false},
		{"0,55 1,3 * * *", "UTC", spring, true},
	} {
		got, err := (watchdogSchedule{expr: tc.expr, zone: tc.zone}).eligible(tc.now)
		if err != nil || got != tc.want {
			t.Errorf("%q in %s: eligible=%v err=%v want %v", tc.expr, tc.zone, got, err, tc.want)
		}
	}
}

func TestWatchdogSkipsFrequentJobsWithoutChangingCronOrFailurePolicy(t *testing.T) {
	for _, expr := range []string{"* * * * *", "*/5 * * * *"} {
		t.Run(expr, func(t *testing.T) {
			st, j := dueJob(t)
			ctx := t.Context()
			j.CronExpr = expr
			j.Watchdog = &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"ops"}}
			j.FailurePolicy = &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"ops"}, Cooldown: "1h"}
			j.UpdatedAt = j.NextRunAt.Add(-time.Hour)
			if err := st.UpdateJob(ctx, &j); err != nil {
				t.Fatal(err)
			}
			for _, at := range []time.Time{j.NextRunAt, j.NextRunAt.Add(5 * time.Minute)} {
				if err := st.CheckWatchdogs(ctx, at); err != nil {
					t.Fatal(err)
				}
				assertAlerts(t, st)
			}
			next, err := cronx.NextRun(expr, j.Timezone, j.NextRunAt)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := st.ClaimDueJob(ctx, j, "cron", next, false); err != nil || !ok {
				t.Fatal("watchdog changed the due schedule", ok, err)
			}
			if err := st.MarkExecutionFinished(ctx, "cron", model.ExecutionFailed, j.NextRunAt, "fixture"); err != nil {
				t.Fatal(err)
			}
			assertAlerts(t, st, "failure/ops")
			terminal(t, st, "manual", j.ID, model.ExecutionFailed, next)
			assertAlerts(t, st)
			got, err := st.GetJob(ctx, j.ID)
			if err != nil || !got.Enabled || !got.NextRunAt.Equal(next) || got.Watchdog == nil {
				t.Fatal(got, err)
			}
		})
	}
}

func TestWatchdogCancelOnlyUnclaimedChannels(t *testing.T) {
	for _, mode := range []string{"cron-edit", "before-first-drain", "at-claim", "rearm", "invalid-legacy"} {
		t.Run(mode, func(t *testing.T) {
			st, j := dueJob(t)
			ctx := t.Context()
			now := j.NextRunAt.Add(time.Hour)
			j.CronExpr = "0 * * * *"
			j.Watchdog = &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"claimed", "pending"}}
			j.FailurePolicy = &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"claimed", "pending"}}
			if err := st.UpdateJob(ctx, &j); err != nil {
				t.Fatal(err)
			}
			if err := st.CheckWatchdogs(ctx, now); err != nil {
				t.Fatal(err)
			}
			if a, err := st.TakeAlertAt(ctx, now); err != nil || a.Kind != "watchdog" || a.ChannelID != "claimed" {
				t.Fatal(a, err)
			}
			j.CronExpr, j.UpdatedAt = "*/5 * * * *", now
			switch mode {
			case "cron-edit", "rearm":
				if err := st.UpdateJob(ctx, &j); err != nil {
					t.Fatal(err)
				}
				expectCount(t, st.db, "SELECT COUNT(*) FROM job_alerts", 0)
			default:
				// Simulate a DB from before queued alerts were revoked on edit.
				if mode == "invalid-legacy" {
					j.CronExpr = "invalid"
				}
				mustExec(t, st.db, "UPDATE jobs SET cron_expr=? WHERE id=?", j.CronExpr, j.ID)
				if mode == "at-claim" {
					assertAlerts(t, st)
				}
			}
			if mode == "rearm" {
				j.CronExpr, j.UpdatedAt = "0 * * * *", now.Add(5*time.Minute)
				if err := st.UpdateJob(ctx, &j); err != nil {
					t.Fatal(err)
				}
				if err := st.CheckWatchdogs(ctx, j.UpdatedAt); err != nil {
					t.Fatal(err)
				}
				assertAlerts(t, st, "watchdog/pending")
				return
			}
			terminal(t, st, "threshold", j.ID, model.ExecutionFailed, now.Add(time.Minute))
			assertAlerts(t, st, "failure/claimed", "failure/pending")
			terminal(t, st, "repeat", j.ID, model.ExecutionFailed, now.Add(2*time.Minute))
			assertAlerts(t, st)
		})
	}
}

func TestStaleWatchdogDoesNotReleaseNewIncidentCooldown(t *testing.T) {
	st, j := dueJob(t)
	ctx := t.Context()
	now := j.NextRunAt.Add(time.Hour)
	j.CronExpr = "0 * * * *"
	j.Watchdog = &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"ops"}}
	j.FailurePolicy = &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"ops"}}
	if err := st.UpdateJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckWatchdogs(ctx, now); err != nil {
		t.Fatal(err)
	}
	// A clock with coarse resolution can give two incidents the same timestamp.
	terminal(t, st, "success", j.ID, model.ExecutionSuccess, now)
	terminal(t, st, "new-failure", j.ID, model.ExecutionFailed, now)
	j.CronExpr, j.UpdatedAt = "*/5 * * * *", now
	if err := st.UpdateJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	assertAlerts(t, st, "failure/ops")
	terminal(t, st, "repeat", j.ID, model.ExecutionFailed, now.Add(time.Minute))
	assertAlerts(t, st)
}

func TestWatchdogClaimRollbackPreservesWholeBatch(t *testing.T) {
	st, j := dueJob(t)
	ctx := t.Context()
	now := j.NextRunAt.Add(time.Hour)
	j.CronExpr = "0 * * * *"
	j.Watchdog = &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"a", "b"}}
	j.FailurePolicy = &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"a", "b"}}
	if err := st.UpdateJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckWatchdogs(ctx, now); err != nil {
		t.Fatal(err)
	}
	mustExec(t, st.db, "UPDATE jobs SET cron_expr='*/5 * * * *' WHERE id=?", j.ID)
	mustExec(t, st.db, `CREATE TRIGGER block_cancel BEFORE UPDATE OF monitor_state ON jobs
BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
	if _, err := st.TakeAlertAt(ctx, now); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatal("expected cancellation write to fail", err)
	}
	expectCount(t, st.db, "SELECT COUNT(*) FROM job_alerts WHERE kind='watchdog'", 2)
	mustExec(t, st.db, "DROP TRIGGER block_cancel")
	// A single claim must undo both reservations before the next failure.
	if _, discarded, err := st.claimAlert(ctx, now); err != nil || !discarded {
		t.Fatal(discarded, err)
	}
	expectCount(t, st.db, "SELECT COUNT(*) FROM job_alerts", 0)
	terminal(t, st, "threshold", j.ID, model.ExecutionFailed, now.Add(time.Minute))
	assertAlerts(t, st, "failure/a", "failure/b")
}

func TestPolicyTerminalTransitionsSurviveRetentionAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "policy.db")
	openDB := func() *Store {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	st := openDB()
	start := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	j := &model.Job{ID: "policy", Title: "fixture", CronExpr: "*/15 * * * *", Timezone: "UTC", Enabled: true, UpdatedAt: start, CreatedAt: start, NextRunAt: start,
		FailurePolicy: &model.FailurePolicy{ConsecutiveFailures: 2, AlertChannels: []string{"shared"}, Cooldown: "1h", NotifyOnRecovery: true, AutoDisable: true},
		Watchdog:      &model.Watchdog{MaxSuccessInterval: "15m", Channels: []string{"shared", "watch"}}}
	if err := st.CreateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	terminal(t, st, "fail1", j.ID, model.ExecutionFailed, start)
	if err := st.MarkExecutionFinished(ctx, "fail1", model.ExecutionFailed, start, ""); err != nil {
		t.Fatal(err)
	}
	assertAlerts(t, st)
	if n, err := st.PruneHistory(ctx, start.Add(2*time.Minute), time.Minute); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openDB()
	terminal(t, st, "fail2", j.ID, model.ExecutionFailed, start.Add(5*time.Minute))
	job, err := st.GetJob(ctx, j.ID)
	if err != nil || job.Enabled {
		t.Fatal("auto-disable not applied", job, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openDB()
	a, err := st.TakeAlert(ctx)
	if err != nil || a.Kind != "failure" || a.Enabled || a.Failures != 2 || a.ChannelID != "shared" {
		t.Fatal(a, err)
	}
	terminal(t, st, "fail3", j.ID, model.ExecutionFailed, start.Add(10*time.Minute))
	assertAlerts(t, st)
	if err := st.CheckWatchdogs(ctx, start.Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	assertAlerts(t, st, "watchdog/watch")
	if err := st.CheckWatchdogs(ctx, start.Add(50*time.Minute)); err != nil {
		t.Fatal(err)
	}
	assertAlerts(t, st)
	terminal(t, st, "fail4", j.ID, model.ExecutionFailed, start.Add(65*time.Minute))
	assertAlerts(t, st, "failure/shared")
	terminal(t, st, "ok1", j.ID, model.ExecutionSuccess, start.Add(70*time.Minute))
	terminal(t, st, "ok2", j.ID, model.ExecutionSuccess, start.Add(71*time.Minute))
	assertAlerts(t, st, "recovery/shared")
	if _, err := st.PruneHistory(ctx, start.Add(74*time.Minute), time.Minute); err != nil {
		t.Fatal(err)
	}
	expectCount(t, st.db, "SELECT count(*) FROM executions", 0)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openDB()
	for _, minute := range []int{85, 86, 100} {
		if err := st.CheckWatchdogs(ctx, start.Add(time.Duration(minute)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if minute == 86 {
			assertAlerts(t, st, "watchdog/shared", "watchdog/watch")
		} else {
			assertAlerts(t, st)
		}
	}
	job, err = st.GetJob(ctx, j.ID)
	if err != nil || job.Enabled {
		t.Fatal("recovery unexpectedly enabled scheduling", err)
	}
}

func TestPolicyIsOptInAndStaleRecoveryCountsOnce(t *testing.T) {
	st, j := dueJob(t)
	ctx := t.Context()
	terminal(t, st, "before", j.ID, model.ExecutionFailed, j.CreatedAt)
	assertAlerts(t, st)
	j.FailurePolicy = &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"ops"}}
	if err := st.UpdateJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.InsertRunningExecution(ctx, "crash", j.ID, &j.NextRunAt, model.TriggerTypeCron, "", ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	for _, expected := range []int{1, 0} {
		if n, err := st.RecoverStaleExecutions(ctx); err != nil || n != expected {
			t.Fatal(n, err)
		}
	}
	assertAlerts(t, st, "failure/ops")
	terminal(t, st, "success", j.ID, model.ExecutionSuccess, time.Now())
	assertAlerts(t, st)
	job, err := st.GetJob(ctx, j.ID)
	if err != nil || !job.Enabled {
		t.Fatal("auto_disable must default off", err)
	}
}

func TestMonitorUpgradeBackfillsSuccessBeforeRetention(t *testing.T) {
	path, db, slot := oldDatabase(t, 5)
	for _, m := range []migration{{6, migration6UniqueCronSlots}, {7, migration7PipelineHistory}} {
		if err := applyMigration(db, m); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, db, `INSERT INTO jobs(id,cron_expr,timezone,title,next_run_at,created_at,updated_at) VALUES('j','0 * * * *','UTC','legacy',?,?,?)`, slot, slot, slot)
	mustExec(t, db, `UPDATE executions SET finished_at=? WHERE id='a'`, slot)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	if _, err := st.PruneHistory(ctx, slot.Add(24*time.Hour), time.Hour); err != nil {
		t.Fatal(err)
	}
	job, err := st.GetJob(ctx, "j")
	if err != nil || job.Watchdog != nil || job.FailurePolicy != nil {
		t.Fatal(job, err)
	}
	job.Watchdog = &model.Watchdog{MaxSuccessInterval: "2h", Channels: []string{"ops"}}
	job.UpdatedAt = slot.Add(24 * time.Hour)
	if err := st.UpdateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckWatchdogs(ctx, job.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	assertAlerts(t, st, "watchdog/ops")
}

func TestPolicyOptOutCancelsUnclaimedNotifications(t *testing.T) {
	st, j := dueJob(t)
	j.CronExpr = "*/15 * * * *"
	j.FailurePolicy = &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"a", "b"}, NotifyOnRecovery: true}
	j.Watchdog = &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"watch"}}
	ctx := t.Context()
	if err := st.UpdateJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	terminal(t, st, "failed", j.ID, model.ExecutionFailed, j.UpdatedAt)
	if err := st.CheckWatchdogs(ctx, j.UpdatedAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	expectCount(t, st.db, "SELECT COUNT(*) FROM job_alerts", 3)
	j.Watchdog = nil
	j.FailurePolicy.AlertChannels = []string{"b"}
	if err := st.UpdateJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	assertAlerts(t, st, "failure/b")
	terminal(t, st, "ok", j.ID, model.ExecutionSuccess, j.UpdatedAt.Add(2*time.Hour))
	j.FailurePolicy = nil
	if err := st.UpdateJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	assertAlerts(t, st)
}

func TestWatchdogNonuniformAcrossScanTimes(t *testing.T) {
	for _, tc := range []struct {
		expr     string
		eligible bool
	}{
		{"0,55 0,2,4,6,8,10,12,14,16,18,20,21 * * *", false},
		{"0,59 0,2,4,6,8,10,12,14,16,18,20,21 * * *", false},
		{"0,54 0,2,4,6,8,10,12,14,16,18,20,21 * * *", true},
		{"0,55 0,23 * * MON,THU,FRI", false},
		{"0,55 0,23 * * MON,THU", true},
		{"0,55 0,23 1 * *", true},
		{"0,55 0,23 1,31 * *", false},
	} {
		for _, hour := range []int{0, 20, 22} {
			now := time.Date(2026, 2, 22, hour, 0, 0, 0, time.UTC)
			got, err := (watchdogSchedule{expr: tc.expr, zone: "UTC"}).eligible(now)
			if err != nil || got != tc.eligible {
				t.Errorf("at %v schedule %q eligible=%v want %v, err=%v", now, tc.expr, got, tc.eligible, err)
			}
		}
	}
}

func TestWatchdogNeverSuppressesFirstFailure(t *testing.T) {
	for _, mode := range []string{"pending", "claimed", "removed", "no-watchdog", "legacy-watchdog"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "shared.db")
			open := func() *Store {
				st, err := Open(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { st.Close() })
				return st
			}
			st := open()
			now := time.Date(2026, 2, 22, 12, 0, 0, 0, time.UTC)
			start := now.Add(-time.Hour)
			j := model.Job{ID: "j", Title: "fixture", CronExpr: "0 * * * *", Timezone: "UTC", Enabled: true, CreatedAt: start, UpdatedAt: start, NextRunAt: now,
				FailurePolicy: &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"ops"}, Cooldown: "1h", NotifyOnRecovery: true, AutoDisable: true}}
			if mode != "no-watchdog" {
				j.Watchdog = &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"ops", "watch"}}
			}
			if err := st.CreateJob(ctx, &j); err != nil {
				t.Fatal(err)
			}
			if err := st.CheckWatchdogs(ctx, now); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "claimed", "legacy-watchdog":
				assertAlerts(t, st, "watchdog/ops", "watchdog/watch")
				if mode == "legacy-watchdog" {
					mustExec(t, st.db, `UPDATE jobs SET monitor_state='{"WatchdogFired":true,"Notified":{"ops":"2026-02-22T12:00:00Z"}}' WHERE id='j'`)
				}
			case "removed":
				j.Watchdog.Channels = []string{"watch"}
				j.UpdatedAt = now
				if err := st.UpdateJob(ctx, &j); err != nil {
					t.Fatal(err)
				}
			}
			terminal(t, st, "threshold", j.ID, model.ExecutionFailed, now.Add(time.Minute))
			if n, err := st.PruneHistory(ctx, now.Add(3*time.Minute), time.Minute); err != nil || n != 1 {
				t.Fatal(n, err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			st = open()
			got, err := st.GetJob(ctx, j.ID)
			if err != nil || got.Enabled {
				t.Fatal("auto_disable not applied", err)
			}
			if mode == "pending" || mode == "removed" {
				assertAlerts(t, st, "watchdog/watch", "failure/ops")
			} else {
				assertAlerts(t, st, "failure/ops")
			}
			terminal(t, st, "early", j.ID, model.ExecutionFailed, now.Add(time.Hour))
			assertAlerts(t, st)
			terminal(t, st, "repeat", j.ID, model.ExecutionFailed, now.Add(61*time.Minute))
			assertAlerts(t, st, "failure/ops")
			terminal(t, st, "ok", j.ID, model.ExecutionSuccess, now.Add(62*time.Minute))
			terminal(t, st, "ok2", j.ID, model.ExecutionSuccess, now.Add(63*time.Minute))
			assertAlerts(t, st, "recovery/ops")
		})
	}
}

func TestLegacyCooldownSeparatesPendingWatchdog(t *testing.T) {
	for _, order := range []string{"failure-first", "claim-first"} {
		t.Run(order, func(t *testing.T) {
			st, j := dueJob(t)
			ctx := t.Context()
			j.CronExpr = "0 * * * *"
			j.Watchdog = &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"pending"}}
			j.FailurePolicy = &model.FailurePolicy{ConsecutiveFailures: 1, AlertChannels: []string{"pending", "sent"}}
			if err := st.UpdateJob(ctx, &j); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 2, 22, 12, 0, 0, 0, time.UTC)
			if err := st.CheckWatchdogs(ctx, now); err != nil {
				t.Fatal(err)
			}
			mustExec(t, st.db, `UPDATE jobs SET monitor_state='{"Failures":1,"FailureActive":true,"WatchdogFired":true,"Notified":{"pending":"2026-02-22T12:00:00Z","sent":"2026-02-22T12:00:00Z"}}' WHERE id='job'`)
			if order == "claim-first" {
				assertAlerts(t, st, "watchdog/pending")
			}
			terminal(t, st, "again", j.ID, model.ExecutionFailed, now.Add(time.Minute))
			assertAlerts(t, st, "failure/pending")
			terminal(t, st, "later", j.ID, model.ExecutionFailed, now.Add(time.Hour))
			assertAlerts(t, st, "failure/sent")
		})
	}
}

func TestNonuniformWatchdogScanAndClaim(t *testing.T) {
	st, j := dueJob(t)
	ctx := t.Context()
	j.CronExpr = "0,55 0,2,4,6,8,10,12,14,16,18,20,21 * * *"
	j.Watchdog = &model.Watchdog{MaxSuccessInterval: "30m", Channels: []string{"ops"}}
	if err := st.UpdateJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 2, 22, 0, 0, 0, 0, time.UTC)
	for _, hour := range []time.Duration{0, 20, 22} {
		if err := st.CheckWatchdogs(ctx, now.Add(hour*time.Hour)); err != nil {
			t.Fatal(err)
		}
		expectCount(t, st.db, "SELECT COUNT(*) FROM job_alerts", 0)
	}
	mustExec(t, st.db, `INSERT INTO job_alerts(job_id,channel_id,kind,created_at,failures,enabled) VALUES('job','ops','watchdog',?,0,1)`, now)
	if a, err := st.TakeAlertAt(ctx, now); !errors.Is(err, ErrNotFound) {
		t.Fatal("stale watchdog", a, err)
	}
}
