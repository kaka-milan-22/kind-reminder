package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"crontab-reminder/internal/model"

	_ "modernc.org/sqlite"
)

type Store struct {
	db         *sql.DB
	owner      *os.File
	alertReady chan struct{}
}

func Open(dbPath string) (*Store, error) {
	return open(dbPath, false)
}

// OpenForServer takes exclusive scheduler ownership before migrations or
// recovery. Ordinary Store clients do not perform startup recovery.
func OpenForServer(dbPath string) (*Store, error) {
	return open(dbPath, true)
}

func open(dbPath string, server bool) (*Store, error) {
	// database/sql can replace even a single pooled connection. Set
	// foreign_keys and busy_timeout on every open, including replacements.
	if dbPath == "" {
		dbPath = "file:" // SQLite temporary database with URI options.
	}
	separator := "?"
	if strings.Contains(dbPath, "?") {
		separator = "&"
	}
	dsn := dbPath + separator + "_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, alertReady: make(chan struct{}, 1)}
	if server {
		s.owner, err = lockDatabase(db)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("acquire database ownership: %w", err)
		}
	}
	if err := initDB(db); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

var ErrDatabaseInUse = errors.New("database already owned by another server")

func lockDatabase(db *sql.DB) (*os.File, error) {
	// Let SQLite resolve URI filenames and options, then use one sidecar
	// for all paths to the same file, independent of the HTTP port.
	var path string
	if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
		return nil, err
	}
	if path == "" {
		return nil, nil // In-memory or temporary database.
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrDatabaseInUse
		}
		return nil, err
	}
	return f, nil
}

func (s *Store) Close() error {
	err := s.db.Close()
	if s.owner != nil {
		// Close releases flock. Never unlink the file while another startup
		// could already have opened the same inode.
		err = errors.Join(err, s.owner.Close())
	}
	return err
}

func initDB(db *sql.DB) error {
	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return fmt.Errorf("apply %s: %w", p, err)
		}
	}
	return runMigrations(db)
}

// --- Migration system ---

type migrationDB interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

type migrationFn func(migrationDB) error

type migration struct {
	version int
	fn      migrationFn
}

func runMigrations(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TIMESTAMP NOT NULL)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	var current int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}

	migrations := []migration{
		{1, migration1BaseSchema},
		{2, migration2StepsTables},
		{3, migration3RunningIndex},
		{4, migration4DropLegacyJobColumns},
		{5, migration5ExecutionTriggerFields},
		{6, migration6UniqueCronSlots},
		{7, migration7PipelineHistory},
		{8, migration8Monitoring},
		{9, migration9DisabledReason},
	}

	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if err := applyMigration(db, m); err != nil {
			return fmt.Errorf("migration %d: %w", m.version, err)
		}
	}
	return nil
}

func applyMigration(db *sql.DB, m migration) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := m.fn(tx); err != nil {
		return err
	}
	res, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, m.version, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errors.New("schema version was not recorded")
	}
	return tx.Commit()
}

func migration1BaseSchema(db migrationDB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS jobs (
id TEXT PRIMARY KEY,
cron_expr TEXT NOT NULL,
timezone TEXT NOT NULL,
title TEXT NOT NULL,
enabled INTEGER NOT NULL DEFAULT 1,
next_run_at TIMESTAMP NOT NULL,
last_run_at TIMESTAMP,
created_at TIMESTAMP NOT NULL,
updated_at TIMESTAMP NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS executions (
id TEXT PRIMARY KEY,
job_id TEXT NOT NULL,
scheduled_at TIMESTAMP NOT NULL,
started_at TIMESTAMP,
finished_at TIMESTAMP,
status TEXT NOT NULL,
error TEXT,
UNIQUE(job_id, scheduled_at)
)`,
		`CREATE TABLE IF NOT EXISTS channels (
id TEXT PRIMARY KEY,
type TEXT NOT NULL,
provider_id TEXT,
config TEXT NOT NULL,
created_at TIMESTAMP NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS providers (
id TEXT PRIMARY KEY,
type TEXT NOT NULL,
config TEXT NOT NULL,
created_at TIMESTAMP NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_next_run_at ON jobs(next_run_at)`,
		`CREATE INDEX IF NOT EXISTS idx_exec_job_sched ON executions(job_id, scheduled_at)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

func migration2StepsTables(db migrationDB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS job_steps (
id TEXT PRIMARY KEY,
job_id TEXT NOT NULL,
step_id TEXT NOT NULL,
order_index INTEGER NOT NULL,
type TEXT NOT NULL,
config_json TEXT NOT NULL,
timeout INTEGER NOT NULL DEFAULT 0,
retry INTEGER NOT NULL DEFAULT 0,
continue_on_error INTEGER NOT NULL DEFAULT 1,
UNIQUE(job_id, step_id),
UNIQUE(job_id, order_index),
FOREIGN KEY(job_id) REFERENCES jobs(id) ON DELETE CASCADE
)`,
		`CREATE TABLE IF NOT EXISTS execution_steps (
id TEXT PRIMARY KEY,
execution_id TEXT NOT NULL,
step_id TEXT NOT NULL,
type TEXT NOT NULL,
status TEXT NOT NULL,
started_at TIMESTAMP,
finished_at TIMESTAMP,
exit_code INTEGER NOT NULL DEFAULT 0,
stdout TEXT NOT NULL DEFAULT '',
stderr TEXT NOT NULL DEFAULT '',
error TEXT NOT NULL DEFAULT '',
FOREIGN KEY(execution_id) REFERENCES executions(id) ON DELETE CASCADE
)`,
		`CREATE INDEX IF NOT EXISTS idx_execution_steps_exec ON execution_steps(execution_id)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

func migration3RunningIndex(db migrationDB) error {
	_, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS uniq_running_job ON executions(job_id) WHERE status='running' AND job_id != '__adhoc__'`)
	return err
}

func migration4DropLegacyJobColumns(db migrationDB) error {
	cols := []string{"message", "channels_json"}
	for _, col := range cols {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name=?`, col).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			if _, err := db.Exec(`ALTER TABLE jobs DROP COLUMN ` + col); err != nil {
				return fmt.Errorf("drop column %s: %w", col, err)
			}
		}
	}
	return nil
}

func migration5ExecutionTriggerFields(db migrationDB) error {
	stmts := []string{
		// Recreate executions table with new fields
		`CREATE TABLE executions_new (
id TEXT PRIMARY KEY,
job_id TEXT NOT NULL,
scheduled_at TIMESTAMP,
started_at TIMESTAMP,
finished_at TIMESTAMP,
status TEXT NOT NULL,
error TEXT,
trigger_type TEXT NOT NULL DEFAULT 'cron',
triggered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
triggered_by TEXT,
idempotency_key TEXT
)`,
		// Copy existing data; use started_at as triggered_at for old rows
		`INSERT INTO executions_new
SELECT id, job_id, scheduled_at, started_at, finished_at, status, error,
'cron' AS trigger_type,
COALESCE(started_at, CURRENT_TIMESTAMP) AS triggered_at,
NULL AS triggered_by,
NULL AS idempotency_key
FROM executions`,
		// Drop old indexes that reference executions
		`DROP INDEX IF EXISTS uniq_running_job`,
		`DROP INDEX IF EXISTS idx_exec_job_sched`,
		// DROP TABLE would cascade into execution_steps with foreign_keys ON.
		// Stage all child rows inside this transaction, preserving their order.
		`CREATE TEMP TABLE saved_execution_steps AS SELECT * FROM execution_steps ORDER BY rowid`,
		`DELETE FROM execution_steps`,
		`DROP TABLE executions`,
		`ALTER TABLE executions_new RENAME TO executions`,
		`INSERT INTO execution_steps SELECT * FROM saved_execution_steps ORDER BY rowid`,
		`DROP TABLE saved_execution_steps`,
		// Recreate indexes
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_running_job ON executions(job_id) WHERE status='running' AND job_id != '__adhoc__'`,
		`CREATE UNIQUE INDEX idx_exec_job_sched ON executions(job_id, scheduled_at) WHERE scheduled_at IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_idempotency ON executions(job_id, idempotency_key) WHERE idempotency_key IS NOT NULL`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("migration5 %q: %w", s[:min(40, len(s))], err)
		}
	}
	return nil
}

// v5 allowed duplicate slots. The first row retains the slot. Keep the original
// timestamp of every additional execution available to history readers, without
// weakening the unique index or changing any execution IDs or child rows.
func migration6UniqueCronSlots(db migrationDB) error {
	if _, err := db.Exec(`ALTER TABLE executions ADD COLUMN legacy_scheduled_at TIMESTAMP`); err != nil {
		return err
	}
	res, err := db.Exec(`
UPDATE executions SET legacy_scheduled_at=scheduled_at, scheduled_at=NULL
WHERE scheduled_at IS NOT NULL AND rowid NOT IN (
    SELECT MIN(rowid) FROM executions WHERE scheduled_at IS NOT NULL GROUP BY job_id, scheduled_at
)`)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		slog.Warn("duplicate cron slots found during migration, retaining timestamps in legacy_scheduled_at", "count", n)
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_exec_job_sched`); err != nil {
		return err
	}
	_, err = db.Exec(`CREATE UNIQUE INDEX idx_exec_job_sched ON executions(job_id, scheduled_at) WHERE scheduled_at IS NOT NULL`)
	return err
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// --- Job CRUD ---

func (s *Store) CreateJob(ctx context.Context, job *model.Job) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO jobs(id, cron_expr, timezone, title, enabled, next_run_at, last_run_at, created_at, updated_at, disabled_reason)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, CASE WHEN ?5=0 THEN 'created_disabled' END)
`, job.ID, job.CronExpr, job.Timezone, job.Title, boolToInt(job.Enabled),
		job.NextRunAt.UTC(), nullableTime(job.LastRunAt), job.CreatedAt.UTC(), job.UpdatedAt.UTC()); err != nil {
		return err
	}

	if err := insertSteps(ctx, tx, job.ID, job.Steps); err != nil {
		return err
	}
	if job.Watchdog != nil || job.FailurePolicy != nil {
		if err := savePolicies(ctx, tx, job); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const jobColumns = `id, cron_expr, timezone, title, enabled, next_run_at, last_run_at, created_at, updated_at, watchdog, failure_policy`

func (s *Store) GetJob(ctx context.Context, id string) (*model.Job, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id=?", id)
	job, err := scanJob(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	steps, err := s.getJobSteps(ctx, id)
	if err != nil {
		return nil, err
	}
	job.Steps = steps
	return &job, nil
}

// JobView is a read-only projection for authenticated API responses. Keep
// monitoring data out of the execution snapshot and template namespace.
type JobView struct {
	model.Job
	Monitoring struct {
		ConsecutiveFailures int        `json:"consecutive_failures"`
		LastSuccessAt       *time.Time `json:"last_success_at"`
		DisabledReason      string     `json:"disabled_reason,omitempty"`
	} `json:"monitoring"`
}

const jobViewQuery = "SELECT " + jobColumns + `,
 COALESCE(json_extract(monitor_state,'$.Failures'),0), last_success_at,
 CASE WHEN enabled=0 THEN COALESCE(disabled_reason,'unknown') ELSE '' END FROM jobs`

func scanJobView(row interface{ Scan(...any) error }) (JobView, error) {
	var v JobView
	var err error
	v.Job, err = scanJob(row, &v.Monitoring.ConsecutiveFailures, &v.Monitoring.LastSuccessAt, &v.Monitoring.DisabledReason)
	return v, err
}

func (s *Store) GetJobView(ctx context.Context, id string) (*JobView, error) {
	v, err := scanJobView(s.db.QueryRowContext(ctx, jobViewQuery+" WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.Steps, err = s.getJobSteps(ctx, id)
	return &v, err
}

func (s *Store) ListJobViews(ctx context.Context) ([]JobView, error) {
	rows, err := s.db.QueryContext(ctx, jobViewQuery+" ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]JobView, 0)
	for rows.Next() {
		j, err := scanJobView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) ListJobs(ctx context.Context) ([]model.Job, error) {
	return s.queryJobs(ctx, "SELECT "+jobColumns+" FROM jobs ORDER BY created_at DESC")
}

func (s *Store) UpdateJob(ctx context.Context, job *model.Job) error {
	return s.updateJob(ctx, job, nil)
}

// UpdateJobIfUnchanged prevents a PATCH based on an old snapshot from
// overwriting a concurrent schedule advance or another edit.
func (s *Store) UpdateJobIfUnchanged(ctx context.Context, job *model.Job, version time.Time) error {
	version = version.UTC()
	return s.updateJob(ctx, job, &version)
}

func (s *Store) updateJob(ctx context.Context, job *model.Job, version *time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// SQLite evaluates the CASE against the previous row. Only a transition
	// from enabled to disabled through Job CRUD establishes a manual disable.
	res, err := tx.ExecContext(ctx, `
UPDATE jobs SET cron_expr=?, timezone=?, title=?, enabled=?, next_run_at=?, updated_at=?,
 disabled_reason=CASE WHEN ?4=1 THEN NULL WHEN enabled=1 THEN 'manual' ELSE disabled_reason END
WHERE id=? AND (? IS NULL OR updated_at=?)
`, job.CronExpr, job.Timezone, job.Title, boolToInt(job.Enabled), job.NextRunAt.UTC(), job.UpdatedAt.UTC(), job.ID, version, version)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		if version != nil {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE id=?)`, job.ID).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrConflict
			}
		}
		return ErrNotFound
	}

	if err := savePolicies(ctx, tx, job); err != nil {
		return err
	}
	// Full replace steps if provided
	if job.Steps != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM job_steps WHERE job_id=?`, job.ID); err != nil {
			return err
		}
		if err := insertSteps(ctx, tx, job.ID, job.Steps); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteJob(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM jobs WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListDueJobs(ctx context.Context, upTo time.Time) ([]model.Job, error) {
	return s.queryJobs(ctx, "SELECT "+jobColumns+`
FROM jobs WHERE enabled=1 AND next_run_at<=? ORDER BY next_run_at ASC
`, upTo.UTC())
}

func (s *Store) queryJobs(ctx context.Context, query string, args ...any) ([]model.Job, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]model.Job, 0)
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// --- Job Steps ---

func (s *Store) getJobSteps(ctx context.Context, jobID string) ([]model.Step, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, job_id, step_id, order_index, type, config_json, timeout, retry, continue_on_error
FROM job_steps WHERE job_id=? ORDER BY order_index, position
`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSteps(rows)
}

func insertSteps(ctx context.Context, tx *sql.Tx, jobID string, steps []model.Step) error {
	for position, st := range steps {
		cfg := "{}"
		if len(st.Config) > 0 {
			cfg = string(st.Config)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO job_steps(id, job_id, step_id, order_index, type, config_json, timeout, retry, continue_on_error, position)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, st.ID, jobID, st.StepID, st.OrderIndex, st.Type, cfg,
			st.Timeout, st.Retry, boolToInt(st.ContinueOnError), position); err != nil {
			return err
		}
	}
	return nil
}

func scanSteps(rows *sql.Rows) ([]model.Step, error) {
	out := make([]model.Step, 0)
	for rows.Next() {
		var s model.Step
		var cfg string
		var cont int
		if err := rows.Scan(&s.ID, &s.JobID, &s.StepID, &s.OrderIndex, &s.Type, &cfg, &s.Timeout, &s.Retry, &cont); err != nil {
			return nil, err
		}
		s.Config = json.RawMessage(cfg)
		s.ContinueOnError = cont == 1
		out = append(out, s)
	}
	return out, rows.Err()
}

// --- Executions ---

// ClaimDueJob advances only the enabled schedule we actually observed. Late,
// overlapping and duplicate slots advance without changing last_run_at. A
// stale snapshot rolls back the tentative insert and leaves the job untouched.
// A true return means the claim committed and can be handed to the queue.
func (s *Store) ClaimDueJob(ctx context.Context, job model.Job, id string, next time.Time, late bool) (bool, error) {
	if !next.After(job.NextRunAt) || next.IsZero() {
		return false, errors.New("invalid schedule advance")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	scheduled := job.NextRunAt.UTC()
	claimed := false
	if !late {
		res, err := tx.ExecContext(ctx, `
INSERT INTO executions(id, job_id, scheduled_at, started_at, status, trigger_type, triggered_at, triggered_by)
VALUES(?, ?, ?, ?, 'running', 'cron', ?, 'system')
ON CONFLICT(job_id, scheduled_at) WHERE scheduled_at IS NOT NULL DO NOTHING
ON CONFLICT(job_id) WHERE status='running' AND job_id != '__adhoc__' DO NOTHING`, id, job.ID, scheduled, now, now)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		claimed = n == 1
	}
	res, err := tx.ExecContext(ctx, `
UPDATE jobs SET next_run_at=?, updated_at=?, last_run_at=CASE WHEN ? THEN ? ELSE last_run_at END
WHERE id=? AND enabled=1 AND next_run_at=? AND cron_expr=? AND timezone=? AND updated_at=?`,
		next.UTC(), now, claimed, scheduled, job.ID, scheduled, job.CronExpr, job.Timezone, job.UpdatedAt.UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return claimed, nil
}

// InsertRunningExecution atomically inserts an execution with status=running.
// scheduledAt is nil for manual/adhoc triggers.
// idempotencyKey is optional; if non-empty, UNIQUE(job_id, idempotency_key) prevents duplicate inserts.
// Returns (false, nil) on unique constraint conflict (already running or same scheduled_at).
func (s *Store) InsertRunningExecution(ctx context.Context, id, jobID string, scheduledAt *time.Time, triggerType, triggeredBy, idempotencyKey string) (bool, error) {
	// Cancellation during the insert must not leave a committed row that
	// the caller believes was never created.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	var schedVal any
	if scheduledAt != nil {
		schedVal = scheduledAt.UTC()
	}
	var idemKey any
	if idempotencyKey != "" {
		idemKey = idempotencyKey
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO executions(id, job_id, scheduled_at, started_at, status, trigger_type, triggered_at, triggered_by, idempotency_key)
VALUES(?, ?, ?, ?, 'running', ?, ?, ?, ?)
`, id, jobID, schedVal, now, triggerType, now, nullableString(triggeredBy), idemKey)
	if err != nil {
		if isUniqueViolation(err) {
			return false, nil
		}
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// Deprecated: prefer InsertRunningExecution.
func (s *Store) InsertExecutionIfAbsent(ctx context.Context, executionID, jobID string, scheduledAt time.Time) (bool, error) {
	t := scheduledAt.UTC()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO executions(id, job_id, scheduled_at, status, trigger_type, triggered_at) VALUES(?, ?, ?, 'pending', 'cron', CURRENT_TIMESTAMP)
`, executionID, jobID, t)
	if err != nil {
		if isUniqueViolation(err) {
			return false, nil
		}
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) MarkExecutionRunning(ctx context.Context, id string, startedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE executions SET status='running', started_at=? WHERE id=?`, startedAt.UTC(), id)
	return err
}

func (s *Store) MarkExecutionFinished(ctx context.Context, id string, status model.ExecutionStatus, finishedAt time.Time, errText string) error {
	// Persist terminal state even after a disconnect or shutdown deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := s.finishExecutions(ctx, id, status, finishedAt, errText, false)
	return err
}

// RecoverStaleExecutions runs after ownership acquisition, before admission.
func (s *Store) RecoverStaleExecutions(ctx context.Context) (int, error) {
	return s.finishExecutions(ctx, "", model.ExecutionFailed, time.Now().UTC(), "execution interrupted: server restart", true)
}

func (s *Store) AdvanceJobSchedule(ctx context.Context, jobID string, scheduledAt, nextRunAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET next_run_at=?, last_run_at=?, updated_at=? WHERE id=?`,
		nextRunAt.UTC(), scheduledAt.UTC(), time.Now().UTC(), jobID)
	return err
}

func (s *Store) FastForwardJobNextRun(ctx context.Context, jobID string, nextRunAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET next_run_at=?, updated_at=? WHERE id=?`,
		nextRunAt.UTC(), time.Now().UTC(), jobID)
	return err
}

// SaveExecutionStep saves a single step result. Truncates stdout/stderr to 8KB.
func (s *Store) SaveExecutionStep(ctx context.Context, es model.ExecutionStep) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO execution_steps(id, execution_id, step_id, type, status, started_at, finished_at, exit_code, stdout, stderr, error)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, es.ID, es.ExecutionID, es.StepID, es.Type, es.Status,
		nullableTime(es.StartedAt), nullableTime(es.FinishedAt),
		es.ExitCode, StepOutput(es.Stdout), StepOutput(es.Stderr), es.Error)
	return err
}

type ListExecutionsOpts struct {
	JobID        string
	Status       string
	Limit        int
	Offset       int
	IncludeAdhoc bool
}

func (s *Store) ListExecutions(ctx context.Context, jobID string) ([]model.Execution, error) {
	return s.ListExecutionsOpts(ctx, ListExecutionsOpts{JobID: jobID, Limit: 50})
}

func (s *Store) ListExecutionsOpts(ctx context.Context, opts ListExecutionsOpts) ([]model.Execution, error) {
	if opts.Limit <= 0 {
		opts.Limit = 50
	}
	if opts.Limit > 500 {
		opts.Limit = 500
	}

	var conditions []string
	var args []any
	if strings.TrimSpace(opts.JobID) != "" {
		conditions = append(conditions, "job_id=?")
		args = append(args, opts.JobID)
	}
	if strings.TrimSpace(opts.Status) != "" {
		conditions = append(conditions, "status=?")
		args = append(args, opts.Status)
	}
	if !opts.IncludeAdhoc {
		conditions = append(conditions, "job_id != '__adhoc__'")
	}
	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}
	args = append(args, opts.Limit, opts.Offset)
	q := fmt.Sprintf(`SELECT id, job_id, scheduled_at, legacy_scheduled_at, started_at, finished_at, status, error,
trigger_type, triggered_at, triggered_by
FROM executions %s ORDER BY triggered_at DESC, rowid LIMIT ? OFFSET ?`, where)

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.Execution, 0)
	for rows.Next() {
		e, err := scanExecution(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The page is capped at 500, below SQLite's bind parameter limit.
	if err := loadExecutionSteps(ctx, tx, out); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// GetExecution fetches a single execution by ID, including its steps.
func (s *Store) GetExecution(ctx context.Context, id string) (*model.Execution, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, job_id, scheduled_at, legacy_scheduled_at, started_at, finished_at, status, error,
trigger_type, triggered_at, triggered_by
FROM executions WHERE id=?
`, id)
	e, err := scanExecution(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	steps, err := s.getExecutionSteps(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	e.Steps = steps
	return &e, nil
}

// FindExecutionByIdempotencyKey finds an existing execution with the given idempotency key.
// Returns ErrNotFound if not found.
func (s *Store) FindExecutionByIdempotencyKey(ctx context.Context, jobID, key string) (*model.Execution, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, job_id, scheduled_at, legacy_scheduled_at, started_at, finished_at, status, error,
trigger_type, triggered_at, triggered_by
FROM executions WHERE job_id=? AND idempotency_key=?
`, jobID, key)
	e, err := scanExecution(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &e, nil
}

func scanExecution(row interface{ Scan(dest ...any) error }) (model.Execution, error) {
	var e model.Execution
	var scheduledAt, legacyScheduledAt sql.NullTime
	var startedAt, finishedAt sql.NullTime
	var triggeredAt sql.NullTime
	var errText, triggeredBy sql.NullString
	var triggerType string
	if err := row.Scan(&e.ID, &e.JobID, &scheduledAt, &legacyScheduledAt, &startedAt, &finishedAt, &e.Status, &errText,
		&triggerType, &triggeredAt, &triggeredBy); err != nil {
		return model.Execution{}, err
	}
	if !scheduledAt.Valid {
		scheduledAt = legacyScheduledAt
	}
	if scheduledAt.Valid {
		t := scheduledAt.Time.UTC()
		e.ScheduledAt = &t
	}
	if startedAt.Valid {
		t := startedAt.Time.UTC()
		e.StartedAt = &t
	}
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		e.FinishedAt = &t
	}
	if triggeredAt.Valid {
		e.TriggeredAt = triggeredAt.Time.UTC()
	}
	if errText.Valid {
		e.Error = errText.String
	}
	if triggeredBy.Valid {
		e.TriggeredBy = triggeredBy.String
	}
	e.TriggerType = triggerType
	return e, nil
}

type stepReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *Store) getExecutionSteps(ctx context.Context, id string) ([]model.ExecutionStep, error) {
	page := []model.Execution{{ID: id}}
	err := loadExecutionSteps(ctx, s.db, page)
	return page[0].Steps, err
}

func loadExecutionSteps(ctx context.Context, db stepReader, page []model.Execution) error {
	if len(page) == 0 {
		return nil
	}
	ids := make([]any, len(page))
	byID := make(map[string]*model.Execution, len(page))
	for i := range page {
		ids[i] = page[i].ID
		byID[page[i].ID] = &page[i]
		page[i].Steps = []model.ExecutionStep{}
	}
	markers := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := db.QueryContext(ctx, `
SELECT id, execution_id, step_id, type, status, started_at, finished_at, exit_code, stdout, stderr, error
FROM execution_steps WHERE execution_id IN (`+markers+`) ORDER BY execution_id,rowid`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var es model.ExecutionStep
		var startedAt, finishedAt sql.NullTime
		if err := rows.Scan(&es.ID, &es.ExecutionID, &es.StepID, &es.Type, &es.Status,
			&startedAt, &finishedAt, &es.ExitCode, &es.Stdout, &es.Stderr, &es.Error); err != nil {
			return err
		}
		if startedAt.Valid {
			t := startedAt.Time.UTC()
			es.StartedAt = &t
		}
		if finishedAt.Valid {
			t := finishedAt.Time.UTC()
			es.FinishedAt = &t
		}
		e := byID[es.ExecutionID]
		e.Steps = append(e.Steps, es)
	}
	return rows.Err()
}

// --- Stats helpers ---

func (s *Store) CountEnabledJobs(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE enabled=1`).Scan(&n)
	return n, err
}

func (s *Store) LastExecutionFinishedAt(ctx context.Context) (*time.Time, error) {
	var finished sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT finished_at FROM executions WHERE finished_at IS NOT NULL ORDER BY finished_at DESC LIMIT 1`).Scan(&finished)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if !finished.Valid {
		return nil, nil
	}
	t := finished.Time.UTC()
	return &t, nil
}

func (s *Store) CountFailedExecutionsSince(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE status='failed' AND finished_at>?`, since.UTC()).Scan(&n)
	return n, err
}

// --- Channel CRUD ---

func (s *Store) CreateChannelResource(ctx context.Context, ch *model.ChannelResource) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO channels(id, type, provider_id, config, created_at) VALUES(?, ?, ?, ?, ?)`,
		ch.ID, string(ch.Type), nullableString(ch.ProviderID), string(ch.Config), ch.CreatedAt.UTC())
	if err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
	}
	return err
}

func (s *Store) GetChannelResource(ctx context.Context, id string) (*model.ChannelResource, error) {
	var ch model.ChannelResource
	var cfg string
	var providerID sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT id, type, provider_id, config, created_at FROM channels WHERE id=?`, id).
		Scan(&ch.ID, &ch.Type, &providerID, &cfg, &ch.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	ch.Config = json.RawMessage(cfg)
	ch.CreatedAt = ch.CreatedAt.UTC()
	if providerID.Valid {
		ch.ProviderID = providerID.String
	}
	return &ch, nil
}

func (s *Store) ListChannelResources(ctx context.Context) ([]model.ChannelResource, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, type, provider_id, config, created_at FROM channels ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]model.ChannelResource, 0)
	for rows.Next() {
		var ch model.ChannelResource
		var cfg string
		var providerID sql.NullString
		if err := rows.Scan(&ch.ID, &ch.Type, &providerID, &cfg, &ch.CreatedAt); err != nil {
			return nil, err
		}
		ch.Config = json.RawMessage(cfg)
		ch.CreatedAt = ch.CreatedAt.UTC()
		if providerID.Valid {
			ch.ProviderID = providerID.String
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

func (s *Store) DeleteChannelResource(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM channels WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Provider CRUD ---

func (s *Store) CreateProvider(ctx context.Context, p *model.Provider) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO providers(id, type, config, created_at) VALUES(?, ?, ?, ?)`,
		p.ID, string(p.Type), string(p.Config), p.CreatedAt.UTC())
	if err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
	}
	return err
}

func (s *Store) GetProvider(ctx context.Context, id string) (*model.Provider, error) {
	var p model.Provider
	var cfg string
	err := s.db.QueryRowContext(ctx, `SELECT id, type, config, created_at FROM providers WHERE id=?`, id).
		Scan(&p.ID, &p.Type, &cfg, &p.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	p.Config = json.RawMessage(cfg)
	p.CreatedAt = p.CreatedAt.UTC()
	return &p, nil
}

func (s *Store) ListProviders(ctx context.Context) ([]model.Provider, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, type, config, created_at FROM providers ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]model.Provider, 0)
	for rows.Next() {
		var p model.Provider
		var cfg string
		if err := rows.Scan(&p.ID, &p.Type, &cfg, &p.CreatedAt); err != nil {
			return nil, err
		}
		p.Config = json.RawMessage(cfg)
		p.CreatedAt = p.CreatedAt.UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) DeleteProvider(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM providers WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Helpers ---

var ErrNotFound = errors.New("not found")
var ErrConflict = errors.New("conflict")

func scanJob(scanner interface{ Scan(dest ...any) error }, extra ...any) (model.Job, error) {
	var j model.Job
	var enabled int
	var lastRun sql.NullTime
	var watchdog, policy sql.NullString
	fields := []any{&j.ID, &j.CronExpr, &j.Timezone, &j.Title, &enabled, &j.NextRunAt, &lastRun, &j.CreatedAt, &j.UpdatedAt, &watchdog, &policy}
	if err := scanner.Scan(append(fields, extra...)...); err != nil {
		return model.Job{}, err
	}
	if watchdog.Valid {
		if err := json.Unmarshal([]byte(watchdog.String), &j.Watchdog); err != nil {
			return j, err
		}
	}
	if policy.Valid {
		if err := json.Unmarshal([]byte(policy.String), &j.FailurePolicy); err != nil {
			return j, err
		}
	}
	j.Enabled = enabled == 1
	j.NextRunAt = j.NextRunAt.UTC()
	j.CreatedAt = j.CreatedAt.UTC()
	j.UpdatedAt = j.UpdatedAt.UTC()
	if lastRun.Valid {
		t := lastRun.Time.UTC()
		j.LastRunAt = &t
	}
	return j, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func nullableString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func nullableTime(v *time.Time) any {
	if v == nil || v.IsZero() {
		return nil
	}
	return v.UTC()
}

// isUniqueViolation reports whether err is a SQLite UNIQUE constraint failure.
// It matches only "unique" — NOT the generic "constraint" substring, which
// also appears in NOT NULL / FOREIGN KEY / CHECK messages and would otherwise
// cause real errors to be swallowed as benign dedup conflicts.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique")
}

func StepOutput(s string) string {
	const maxBytes = 8192
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= maxBytes {
		return s
	}
	return strings.ToValidUTF8(s[:maxBytes], "")
}

func (s *Store) ListOverdueEnabledJobs(ctx context.Context, now time.Time) ([]model.Job, error) {
	return s.ListDueJobs(ctx, now)
}
