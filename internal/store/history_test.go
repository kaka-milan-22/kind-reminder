package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"crontab-reminder/internal/model"
)

func TestPipelineMigrationPreservesStepIDsAndAllowsTies(t *testing.T) {
	path, db, now := oldDatabase(t, 5)
	if err := applyMigration(db, migration{6, migration6UniqueCronSlots}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO jobs(id,cron_expr,timezone,title,next_run_at,created_at,updated_at) VALUES('j','* * * * *','UTC','job',?,?,?)`, now, now, now)
	mustExec(t, db, `INSERT INTO job_steps(id,job_id,step_id,order_index,type,config_json,timeout,retry,continue_on_error) VALUES
	('orig','j','a',4,'shell','{"script":"true"}',50,2,0)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	j, err := s.GetJob(ctx, "j")
	if err != nil || len(j.Steps) != 1 {
		t.Fatal(j, err)
	}
	a := j.Steps[0]
	if a.ID != "orig" || a.StepID != "a" || a.OrderIndex != 4 || a.Timeout != 50 || a.Retry != 2 || a.ContinueOnError || string(a.Config) != `{"script":"true"}` {
		t.Fatal(a)
	}
	b := a
	b.ID, b.StepID = "second", "b"
	j.Steps = append(j.Steps, b)
	if err := s.UpdateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	j, err = s.GetJob(ctx, "j")
	if err != nil || len(j.Steps) != 2 || j.Steps[1].ID != "second" {
		t.Fatal(j, err)
	}
	expectCount(t, s.db, "SELECT COUNT(*) FROM pragma_foreign_key_check", 0)
}

type countedReads struct {
	*sql.DB
	count int
}

func (db *countedReads) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	db.count++
	return db.DB.QueryContext(ctx, q, args...)
}

func TestHistoryBatchMetadataAndPlans(t *testing.T) {
	s, _ := dueJob(t)
	ctx := t.Context()
	page := make([]model.Execution, 500)
	now := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range page {
		id := fmt.Sprintf("e%03d", i)
		page[i].ID = id
		job := "j"
		if i%2 == 0 {
			job = "__adhoc__"
		}
		if _, err := tx.Exec(`INSERT INTO executions(id,job_id,status,trigger_type,triggered_at,triggered_by,error) VALUES(?,?,'failed','manual',?,'fixture','error')`, id, job, now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		for _, step := range []string{"z", "a"} {
			if _, err := tx.Exec(`INSERT INTO execution_steps(id,execution_id,step_id,type,status,started_at,finished_at,stdout,exit_code) VALUES(?,?,?,'shell','failed',?,?,?,7)`, id+step, id, step, now, now, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db := &countedReads{DB: s.db}
	if err := loadExecutionSteps(ctx, db, page); err != nil || db.count != 1 {
		t.Fatal(db.count, err)
	}
	for _, e := range page {
		if len(e.Steps) != 2 || e.Steps[0].StepID != "z" || e.Steps[1].Stdout != e.ID || e.Steps[0].ExitCode != 7 || !e.Steps[1].FinishedAt.Equal(now) {
			t.Fatal(e)
		}
	}
	out, err := s.ListExecutionsOpts(ctx, ListExecutionsOpts{Status: "failed", JobID: "j", Limit: 3, Offset: 1})
	if err != nil || len(out) != 3 || out[0].ID != "e497" || len(out[0].Steps) != 2 || out[0].TriggeredBy != "fixture" || out[0].Error != "error" {
		t.Fatal(out, err)
	}
	all, err := s.ListExecutionsOpts(ctx, ListExecutionsOpts{IncludeAdhoc: true, Limit: 999})
	if err != nil || len(all) != 500 || all[1].JobID != "__adhoc__" {
		t.Fatal(len(all), err)
	}
	for query, index := range map[string]string{
		"SELECT * FROM executions ORDER BY triggered_at DESC,rowid LIMIT 50":                        "idx_exec_triggered",
		"SELECT * FROM executions WHERE job_id='j' ORDER BY triggered_at DESC,rowid LIMIT 50":       "idx_exec_job_triggered",
		"SELECT * FROM executions WHERE status='failed' ORDER BY triggered_at DESC,rowid LIMIT 50":  "idx_exec_status_triggered",
		"SELECT * FROM execution_steps WHERE execution_id IN ('a','b') ORDER BY execution_id,rowid": "idx_execution_steps_exec",
		strings.Replace(pruneHistorySQL, "?", "CURRENT_TIMESTAMP", 1):                               "idx_exec_finished",
	} {
		rows, err := s.db.Query("EXPLAIN QUERY PLAN " + query)
		if err != nil {
			t.Fatal(err)
		}
		var details string
		for rows.Next() {
			var a, b, c int
			var detail string
			if err := rows.Scan(&a, &b, &c, &detail); err != nil {
				t.Fatal(err)
			}
			details += detail
		}
		rows.Close()
		t.Log(details)
		if !strings.Contains(details, index) || strings.Contains(details, "TEMP B-TREE") {
			t.Errorf("%s: %s", query, details)
		}
	}
}

func TestBoundedRetentionProtectsActiveAndKeyedRows(t *testing.T) {
	s, j := dueJob(t)
	ctx := t.Context()
	now := time.Now().UTC()
	old := now.Add(-48 * time.Hour)
	slot := j.NextRunAt
	mustExec(t, s.db, `INSERT INTO executions(id,job_id,scheduled_at,status,finished_at,idempotency_key) VALUES
	('cron','job',?,'success',?,NULL),('keyed','job',NULL,'failed',?,'key'),
	('current','job',NULL,'running',?,NULL),('queued','job',NULL,'pending',?,NULL),
	('fresh','job',NULL,'success',?,NULL),('undated','job',NULL,'failed',NULL,NULL)`, slot, old, old, old, old, now)
	mustExec(t, s.db, `INSERT INTO execution_steps(id,execution_id,step_id,type,status) VALUES ('a','cron','s','shell','success'),('b','keyed','s','shell','failed')`)
	mustExec(t, s.db, `WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i<101)
	INSERT INTO executions(id,job_id,status,finished_at) SELECT i,'__adhoc__','failed',? FROM ids`, old)
	if n, err := s.PruneHistory(ctx, now, 0); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	for _, want := range []int64{100, 2, 0} {
		if n, err := s.PruneHistory(ctx, now, 24*time.Hour); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	expectCount(t, s.db, "SELECT COUNT(*) FROM executions", 5)
	expectCount(t, s.db, "SELECT COUNT(*) FROM execution_steps WHERE execution_id='keyed'", 1)
	expectCount(t, s.db, "SELECT COUNT(*) FROM pragma_foreign_key_check", 0)
	if _, err := s.FindExecutionByIdempotencyKey(ctx, "job", "key"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkExecutionFinished(ctx, "current", model.ExecutionSuccess, now, ""); err != nil {
		t.Fatal(err)
	}
	if created, err := s.InsertRunningExecution(ctx, "same", "job", &slot, model.TriggerTypeCron, "", ""); err != nil || created {
		t.Fatal(created, err)
	}
	if created, err := s.ClaimDueJob(ctx, j, "replay", slot.Add(time.Minute), false); err != nil || created {
		t.Fatal(created, err)
	}
}

func TestSchemaAndDataRollbackAtPipelineAndMonitoringVersions(t *testing.T) {
	for _, version := range []int{7, 8} {
		_, db, now := oldDatabase(t, 5)
		if err := applyMigration(db, migration{6, migration6UniqueCronSlots}); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `INSERT INTO jobs(id,cron_expr,timezone,title,next_run_at,created_at,updated_at) VALUES('j','* * * * *','UTC','job',?,?,?)`, now, now, now)
		mustExec(t, db, `INSERT INTO job_steps(id,job_id,step_id,order_index,type,config_json) VALUES ('original','j','a',1,'shell','{}')`)
		mustExec(t, db, fmt.Sprintf(`CREATE TRIGGER block_migration BEFORE INSERT ON schema_migrations WHEN NEW.version=%d
BEGIN SELECT RAISE(ABORT, 'version blocked'); END`, version))
		if err := runMigrations(db); err == nil {
			t.Fatal("expected rollback")
		}
		expectCount(t, db, "SELECT MAX(version) FROM schema_migrations", version-1)
		expectCount(t, db, "SELECT COUNT(*) FROM job_steps WHERE id='original'", 1)
		expectCount(t, db, "SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name='monitor_state'", 0)
		expectCount(t, db, "SELECT COUNT(*) FROM pragma_table_info('job_steps') WHERE name='position'", version-7)
		mustExec(t, db, "DROP TRIGGER block_migration")
		if err := runMigrations(db); err != nil {
			t.Fatal(err)
		}
		expectCount(t, db, "SELECT COUNT(*) FROM pragma_foreign_key_check", 0)
	}
}

func TestHistoryCleanupAfterConnectionReplacement(t *testing.T) {
	st, j := dueJob(t)
	now := time.Now().UTC()
	terminal(t, st, "old", j.ID, model.ExecutionSuccess, now.Add(-24*time.Hour))
	if err := st.SaveExecutionStep(t.Context(), model.ExecutionStep{ID: "s", ExecutionID: "old", StepID: "s", Type: "shell", Status: "success"}); err != nil {
		t.Fatal(err)
	}
	// SQLite PRAGMAs are connection-local. A canceled transaction or a
	// driver error can retire the connection that initially opened the DB.
	st.db.SetMaxIdleConns(0)
	st.db.SetMaxIdleConns(1)
	if n, err := st.PruneHistory(t.Context(), now, time.Hour); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	expectCount(t, st.db, "SELECT COUNT(*) FROM pragma_foreign_key_check", 0)
	expectCount(t, st.db, "SELECT COUNT(*) FROM execution_steps", 0)
}

func TestConnectionOptionsPreserveTemporaryDatabases(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, dsn := range []string{"", ":memory:", "file:fixture?mode=memory"} {
		st, err := OpenForServer(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if st.owner != nil {
			st.Close()
			t.Fatalf("temporary DSN %q opened as a file", dsn)
		}
		expectCount(t, st.db, "PRAGMA foreign_keys", 1)
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
