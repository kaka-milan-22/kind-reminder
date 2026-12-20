package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"crontab-reminder/internal/model"
)

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func expectCount(t *testing.T, db *sql.DB, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
		t.Fatalf("%s = %d, %v, want %d", query, got, err, want)
	}
}

func oldDatabase(t *testing.T, version int) (string, *sql.DB, time.Time) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	mustExec(t, db, "PRAGMA foreign_keys=ON")
	mustExec(t, db, "CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, applied_at TIMESTAMP NOT NULL)")
	for i, fn := range []migrationFn{migration1BaseSchema, migration2StepsTables, migration3RunningIndex, migration4DropLegacyJobColumns} {
		if err := applyMigration(db, migration{i + 1, fn}); err != nil {
			t.Fatal(err)
		}
	}
	if version == 5 {
		// The released v5 schema had a non-unique schedule index.
		mustExec(t, db, `
DROP TABLE executions;
CREATE TABLE executions(
  id TEXT PRIMARY KEY, job_id TEXT NOT NULL, scheduled_at TIMESTAMP,
  started_at TIMESTAMP, finished_at TIMESTAMP, status TEXT NOT NULL, error TEXT,
  trigger_type TEXT NOT NULL DEFAULT 'cron', triggered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  triggered_by TEXT, idempotency_key TEXT);
CREATE INDEX idx_exec_job_sched ON executions(job_id, scheduled_at) WHERE scheduled_at IS NOT NULL;
CREATE UNIQUE INDEX uniq_running_job ON executions(job_id) WHERE status='running' AND job_id != '__adhoc__';
CREATE UNIQUE INDEX uniq_idempotency ON executions(job_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
INSERT INTO schema_migrations VALUES(5, CURRENT_TIMESTAMP);
INSERT INTO executions(id, job_id, status, trigger_type, idempotency_key)
  VALUES('manual', 'j', 'success', 'manual', 'original-key'), ('adhoc', '__adhoc__', 'success', 'adhoc', NULL);`)
	}
	slot := time.Date(2026, 2, 21, 9, 0, 0, 0, time.UTC)
	second := slot.Add(time.Hour)
	if version == 5 {
		second = slot
	}
	mustExec(t, db, `INSERT INTO executions(id, job_id, scheduled_at, started_at, status, error)
VALUES('a','j',?,?,'success',NULL), ('b','j',?,?,'failed','step failed')`, slot, slot, second, second)
	mustExec(t, db, `INSERT INTO execution_steps(id, execution_id, step_id, type, status, stdout, exit_code, error)
VALUES('s1','a','first','shell','success','one',0,''),
      ('s2','a','second','shell','success','two',0,''),
      ('s3','b','third','shell','failed','three',17,'error details')`)
	return path, db, slot
}

func TestUpgradeExecutionHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
	}{{"v4", 4}, {"v5-with-duplicates", 5}} {
		t.Run(tc.name, func(t *testing.T) {
			path, db, slot := oldDatabase(t, tc.version)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			var st *Store
			for i := 0; i < 2; i++ {
				var err error
				st, err = Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				expectCount(t, st.db, "SELECT MAX(version) FROM schema_migrations", 9)
				expectCount(t, st.db, "PRAGMA foreign_keys", 1)
				expectCount(t, st.db, "SELECT COUNT(*) FROM pragma_foreign_key_check", 0)
				expectCount(t, st.db, "SELECT COUNT(*) FROM execution_steps", 3)
				expectCount(t, st.db, "SELECT COUNT(*) FROM pragma_foreign_key_list('execution_steps') WHERE \"table\"='executions' AND on_delete='CASCADE'", 1)
				expectCount(t, st.db, "SELECT COUNT(*) FROM pragma_index_list('executions') WHERE \"unique\" AND partial AND name IN ('idx_exec_job_sched','uniq_running_job','uniq_idempotency')", 3)
				a, err := st.GetExecution(ctx, "a")
				if err != nil || a.ScheduledAt == nil || !a.ScheduledAt.Equal(slot) || len(a.Steps) != 2 ||
					a.Steps[0].ID != "s1" || a.Steps[0].Stdout != "one" || a.Steps[1].ID != "s2" || a.Steps[1].Stdout != "two" {
					t.Fatalf("first execution = %+v, %v", a, err)
				}
				b, err := st.GetExecution(ctx, "b")
				if err != nil || b.Error != "step failed" || len(b.Steps) != 1 || b.Steps[0].ExitCode != 17 ||
					b.Steps[0].Error != "error details" || b.Steps[0].Stdout != "three" || b.ScheduledAt == nil {
					t.Fatalf("second execution = %+v, %v", b, err)
				}
				if tc.version == 4 {
					if !b.ScheduledAt.Equal(slot.Add(time.Hour)) || !a.TriggeredAt.Equal(slot) || b.TriggerType != model.TriggerTypeCron {
						t.Fatalf("lost v4 trigger metadata: %+v, %+v", a, b)
					}
					expectCount(t, st.db, "SELECT COUNT(*) FROM executions", 2)
				} else {
					if !b.ScheduledAt.Equal(slot) {
						t.Fatal("duplicate timestamp lost")
					}
					expectCount(t, st.db, "SELECT COUNT(*) FROM executions", 4)
					expectCount(t, st.db, "SELECT COUNT(*) FROM executions WHERE legacy_scheduled_at IS NOT NULL AND scheduled_at IS NULL", 1)
					m, err := st.FindExecutionByIdempotencyKey(ctx, "j", "original-key")
					if err != nil || m.ID != "manual" || m.ScheduledAt != nil {
						t.Fatalf("lost manual history: %+v, %v", m, err)
					}
				}
				if i == 0 {
					if err := st.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			insert := func(id, jobID string, at *time.Time, trigger, key string, want bool) {
				t.Helper()
				created, err := st.InsertRunningExecution(ctx, id, jobID, at, trigger, "test", key)
				if err != nil || created != want {
					t.Fatalf("execution %q created=%v err=%v want %v", id, created, err, want)
				}
			}
			insert("replayed", "j", &slot, model.TriggerTypeCron, "", false)
			insert("manual-1", "j", nil, model.TriggerTypeManual, "key", true)
			insert("overlap", "j", nil, model.TriggerTypeManual, "", false)
			if err := st.MarkExecutionFinished(ctx, "manual-1", model.ExecutionSuccess, time.Now(), ""); err != nil {
				t.Fatal(err)
			}
			insert("same-key", "j", nil, model.TriggerTypeManual, "key", false)
			insert("manual-2", "j", nil, model.TriggerTypeManual, "other-key", true)
			insert("adhoc-1", "__adhoc__", nil, model.TriggerTypeAdhoc, "", true)
			insert("adhoc-2", "__adhoc__", nil, model.TriggerTypeAdhoc, "", true)
		})
	}
}

func TestMigrationRollsBackWhenRecordingVersionFails(t *testing.T) {
	for _, version := range []int{4, 5} {
		_, db, _ := oldDatabase(t, version)
		mustExec(t, db, `CREATE TRIGGER reject_version BEFORE INSERT ON schema_migrations
BEGIN SELECT RAISE(ABORT, 'record failed'); END`)
		if err := runMigrations(db); err == nil {
			t.Fatal("migration should fail")
		}
		expectCount(t, db, "SELECT MAX(version) FROM schema_migrations", version)
		expectCount(t, db, "SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='legacy_scheduled_at'", 0)
		expectCount(t, db, "SELECT COUNT(*) FROM execution_steps", 3)
		expectCount(t, db, "SELECT COUNT(*) FROM executions WHERE scheduled_at IS NOT NULL", 2)
		expectCount(t, db, "SELECT COUNT(*) FROM pragma_foreign_key_check", 0)
		if version == 4 {
			expectCount(t, db, "SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='trigger_type'", 0)
		}
		mustExec(t, db, "DROP TRIGGER reject_version")
		if err := runMigrations(db); err != nil {
			t.Fatal(err)
		}
		expectCount(t, db, "SELECT COUNT(*) FROM execution_steps", 3)
	}
}

func TestDisabledReasonUpgradeAndRetention(t *testing.T) {
	path, db, slot := oldDatabase(t, 5)
	for _, m := range []migration{{6, migration6UniqueCronSlots}, {7, migration7PipelineHistory}, {8, migration8Monitoring}} {
		if err := applyMigration(db, m); err != nil {
			t.Fatal(err)
		}
	}
	// Neither the threshold nor an active incident proves why this job is off.
	mustExec(t, db, `INSERT INTO jobs(id,cron_expr,timezone,title,enabled,next_run_at,created_at,updated_at,failure_policy,monitor_state)
VALUES('legacy','0 * * * *','UTC','legacy',0,?,?,?,
'{"consecutive_failures":1,"alert_channels":["ops"],"auto_disable":true}', '{"Failures":1,"FailureActive":true}')`, slot, slot, slot)
	mustExec(t, db, `CREATE TRIGGER block_reason BEFORE INSERT ON schema_migrations WHEN NEW.version=9
BEGIN SELECT RAISE(ABORT,'test rollback'); END`)
	if err := runMigrations(db); err == nil {
		t.Fatal("expected version failure")
	}
	expectCount(t, db, "SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name='disabled_reason'", 0)
	mustExec(t, db, "DROP TRIGGER block_reason")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	open := func() *Store {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	st := open()
	check := func(reason string, failures int) *model.Job {
		t.Helper()
		v, err := st.GetJobView(ctx, "legacy")
		if err != nil || v.Enabled != (reason == "") || v.Monitoring.DisabledReason != reason || v.Monitoring.ConsecutiveFailures != failures {
			t.Fatalf("want %q/%d got %+v, %v", reason, failures, v, err)
		}
		return &v.Job
	}
	job := check("unknown", 1)
	update := func(enabled bool) {
		t.Helper()
		job.Enabled = enabled
		if err := st.UpdateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	job.Title = "renamed"
	update(false)
	check("unknown", 1)
	update(true)
	check("", 1)
	update(false)
	terminal(t, st, "disabled-failure", job.ID, model.ExecutionFailed, slot)
	check("manual", 2)
	update(true)
	terminal(t, st, "ok", job.ID, model.ExecutionSuccess, slot.Add(time.Minute))
	terminal(t, st, "auto", job.ID, model.ExecutionFailed, slot.Add(2*time.Minute))
	if n, err := st.PruneHistory(ctx, slot.Add(24*time.Hour), time.Hour); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = open()
	job = check("failure_policy", 1)
	views, err := st.ListJobViews(ctx)
	if err != nil || len(views) != 1 || views[0].Monitoring.LastSuccessAt == nil || !views[0].Monitoring.LastSuccessAt.Equal(slot.Add(time.Minute)) {
		t.Fatal(views, err)
	}
	terminal(t, st, "recovered", job.ID, model.ExecutionSuccess, slot.Add(3*time.Minute))
	check("failure_policy", 0)
	job.FailurePolicy = nil
	update(false)
	check("failure_policy", 0)
	update(true)
	check("", 0)
}
