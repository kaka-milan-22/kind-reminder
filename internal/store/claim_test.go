package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"crontab-reminder/internal/model"
)

func dueJob(t *testing.T) (*Store, model.Job) {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "claim.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	slot := time.Date(2026, 2, 21, 9, 0, 0, 0, time.UTC)
	job := model.Job{ID: "job", CronExpr: "* * * * *", Timezone: "UTC", Title: "original", Enabled: true, NextRunAt: slot, CreatedAt: slot, UpdatedAt: slot}
	if err := st.CreateJob(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	return st, job
}

func TestClaimRollbackOnAdvanceFailure(t *testing.T) {
	st, j := dueJob(t)
	ctx := t.Context()
	mustExec(t, st.db, `CREATE TRIGGER reject_advance BEFORE UPDATE OF next_run_at ON jobs
BEGIN SELECT RAISE(ABORT, 'advance failed'); END`)
	created, err := st.ClaimDueJob(ctx, j, "failed", j.NextRunAt.Add(time.Minute), false)
	if created || err == nil {
		t.Fatalf("created=%v err=%v", created, err)
	}
	expectCount(t, st.db, "SELECT COUNT(*) FROM executions", 0)
	got, err := st.GetJob(ctx, j.ID)
	if err != nil || !got.NextRunAt.Equal(j.NextRunAt) || got.LastRunAt != nil {
		t.Fatalf("schedule changed: %+v, %v", got, err)
	}
	mustExec(t, st.db, "DROP TRIGGER reject_advance")
	created, err = st.ClaimDueJob(ctx, j, "retry", j.NextRunAt.Add(time.Minute), false)
	if !created || err != nil {
		t.Fatalf("rollback left lock: %v %v", created, err)
	}
}

func TestClaimRejectsStaleSnapshotAndStalePatch(t *testing.T) {
	for _, change := range []string{"disable", "delete", "cron", "timezone", "next", "version"} {
		t.Run(change, func(t *testing.T) {
			st, j := dueJob(t)
			ctx := t.Context()
			updated := j
			switch change {
			case "disable":
				updated.Enabled = false
			case "delete":
				if err := st.DeleteJob(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
			case "cron":
				updated.CronExpr = "0 * * * *"
			case "timezone":
				updated.Timezone = "Asia/Shanghai"
			case "next":
				updated.NextRunAt = j.NextRunAt.Add(time.Hour)
			case "version":
				updated.UpdatedAt = j.UpdatedAt.Add(time.Second)
			}
			if change != "delete" {
				if err := st.UpdateJob(ctx, &updated); err != nil {
					t.Fatal(err)
				}
			}
			for _, late := range []bool{false, true} {
				if created, err := st.ClaimDueJob(ctx, j, "stale", j.NextRunAt.Add(time.Minute), late); created || err != nil {
					t.Fatalf("stale claim created=%v err=%v", created, err)
				}
			}
			expectCount(t, st.db, "SELECT COUNT(*) FROM executions", 0)
			if change != "delete" {
				got, err := st.GetJob(ctx, j.ID)
				if err != nil || !got.NextRunAt.Equal(updated.NextRunAt) || got.LastRunAt != nil || !got.UpdatedAt.Equal(updated.UpdatedAt) {
					t.Fatalf("changed schedule: %+v, %v", got, err)
				}
			}
		})
	}
	st, j := dueJob(t)
	ctx := t.Context()
	var wg sync.WaitGroup
	for _, id := range []string{"one", "two"} {
		wg.Go(func() {
			if _, err := st.ClaimDueJob(ctx, j, id, j.NextRunAt.Add(time.Minute), false); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	expectCount(t, st.db, "SELECT COUNT(*) FROM executions", 1)
	if err := st.UpdateJobIfUnchanged(ctx, &j, j.UpdatedAt); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale PATCH returned %v", err)
	}
	got, err := st.GetJob(ctx, j.ID)
	if err != nil || !got.NextRunAt.Equal(j.NextRunAt.Add(time.Minute)) || got.LastRunAt == nil || !got.LastRunAt.Equal(j.NextRunAt) {
		t.Fatalf("unexpected schedule: %+v %v", got, err)
	}
}

func TestClaimSkipsManualOverlapAndCompletedSlot(t *testing.T) {
	for _, manual := range []bool{true, false} {
		st, j := dueJob(t)
		ctx := t.Context()
		trigger, slot := model.TriggerTypeCron, &j.NextRunAt
		if manual {
			trigger, slot = model.TriggerTypeManual, nil
		}
		if ok, err := st.InsertRunningExecution(ctx, "first", j.ID, slot, trigger, "", ""); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if !manual {
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if err := st.MarkExecutionFinished(cancelled, "first", model.ExecutionSuccess, time.Now(), ""); err != nil {
				t.Fatal(err)
			}
		}
		next := j.NextRunAt.Add(time.Minute)
		if ok, err := st.ClaimDueJob(ctx, j, "skip", next, false); err != nil || ok {
			t.Fatal(ok, err)
		}
		expectCount(t, st.db, "SELECT COUNT(*) FROM executions", 1)
		got, err := st.GetJob(ctx, j.ID)
		if err != nil || !got.NextRunAt.Equal(next) || got.LastRunAt != nil {
			t.Fatalf("unexpected skip: %+v %v", got, err)
		}
	}
}
