package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	cronx "crontab-reminder/internal/cron"
	"crontab-reminder/internal/model"

	robfigcron "github.com/robfig/cron/v3"
)

func migration8Monitoring(db migrationDB) error {
	_, err := db.Exec(`
ALTER TABLE jobs ADD COLUMN watchdog TEXT;
ALTER TABLE jobs ADD COLUMN failure_policy TEXT;
ALTER TABLE jobs ADD COLUMN last_success_at TIMESTAMP;
ALTER TABLE jobs ADD COLUMN monitor_state TEXT NOT NULL DEFAULT '{}';
UPDATE jobs SET last_success_at=(
 SELECT finished_at FROM executions WHERE job_id=jobs.id AND status='success'
 AND trigger_type IN ('manual','cron') AND finished_at IS NOT NULL ORDER BY finished_at DESC LIMIT 1);
CREATE INDEX idx_monitored_jobs ON jobs(id) WHERE watchdog IS NOT NULL;
CREATE TABLE job_alerts(
 id INTEGER PRIMARY KEY, job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
 channel_id TEXT NOT NULL, kind TEXT NOT NULL, created_at TIMESTAMP NOT NULL,
 failures INTEGER NOT NULL, enabled INTEGER NOT NULL);
CREATE INDEX idx_job_alerts_job ON job_alerts(job_id);`)
	return err
}

// A successful manual run resets monitor_state even if the job is still off.
// Keep the source of the transition separately. Pre-v9 rows have no evidence.
func migration9DisabledReason(db migrationDB) error {
	_, err := db.Exec(`ALTER TABLE jobs ADD COLUMN disabled_reason TEXT
 CHECK(disabled_reason IN ('created_disabled','manual','failure_policy'))`)
	return err
}

// Counters and channel suppression belong to the job, not retained history.
type monitorState struct {
	Since           time.Time
	WatchdogFired   bool
	Failures        int
	FailureActive   bool
	Notified        map[string]time.Time // any alert suppresses a later watchdog
	FailureNotified map[string]time.Time // only failures start a policy cooldown
}

type monitorJob struct {
	id              string
	schedule        watchdogSchedule
	enabled         bool
	watchdog        *model.Watchdog
	policy          *model.FailurePolicy
	lastSuccess     sql.NullTime
	state           monitorState
	legacyCooldowns bool // v8 cooldowns inferred during this transaction
}

func readMonitor(ctx context.Context, tx *sql.Tx, id string) (monitorJob, error) {
	j := monitorJob{id: id}
	var watchdog, policy sql.NullString
	var state string
	err := tx.QueryRowContext(ctx, `SELECT enabled,watchdog,failure_policy,last_success_at,monitor_state,cron_expr,timezone FROM jobs WHERE id=?`, id).
		Scan(&j.enabled, &watchdog, &policy, &j.lastSuccess, &state, &j.schedule.expr, &j.schedule.zone)
	if err != nil {
		return j, err
	}
	if watchdog.Valid {
		if err := json.Unmarshal([]byte(watchdog.String), &j.watchdog); err != nil {
			return j, err
		}
	}
	if policy.Valid {
		if err := json.Unmarshal([]byte(policy.String), &j.policy); err != nil {
			return j, err
		}
	}
	if err := json.Unmarshal([]byte(state), &j.state); err != nil {
		return j, err
	}
	if j.state.FailureActive && j.state.FailureNotified == nil && j.policy != nil {
		j.legacyCooldowns = true
		err = j.restoreFailureCooldowns(ctx, tx)
	}
	return j, err
}

// Legacy v8 stored one timestamp per channel. Preserve active cooldowns
// except for timestamps belonging to unclaimed watchdog reservations.
func (j *monitorJob) restoreFailureCooldowns(ctx context.Context, tx *sql.Tx) error {
	j.state.FailureNotified = make(map[string]time.Time)
	for _, id := range j.policy.AlertChannels {
		if last, ok := j.state.Notified[id]; ok {
			j.state.FailureNotified[id] = last
		}
	}
	if !j.state.WatchdogFired {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT channel_id,created_at FROM job_alerts WHERE job_id=? AND kind='watchdog'`, j.id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return err
		}
		j.excludeLegacyWatchdog(id, at)
	}
	return rows.Err()
}

func (j *monitorJob) excludeLegacyWatchdog(channel string, at time.Time) {
	if j.lastSuccess.Valid && !at.After(j.lastSuccess.Time) {
		return
	}
	if last, ok := j.state.FailureNotified[channel]; ok && last.Equal(at) {
		delete(j.state.FailureNotified, channel)
	}
}

func savePolicies(ctx context.Context, tx *sql.Tx, job *model.Job) error {
	if err := model.ValidatePolicies(job.Watchdog, job.FailurePolicy); err != nil {
		return err
	}
	j, err := readMonitor(ctx, tx, job.ID)
	if err != nil {
		return err
	}
	if job.Watchdog == nil && job.FailurePolicy == nil && j.watchdog == nil && j.policy == nil {
		return nil
	}
	// updateJob has already written the new cron and timezone in this tx.
	// Release pending reservations before a failure can observe the edit.
	if _, err := j.discardIneligibleWatchdogs(ctx, tx, job.UpdatedAt, nil); err != nil {
		return err
	}
	var watchdog, policy any
	if job.Watchdog != nil {
		if j.watchdog == nil {
			j.state.Since = job.UpdatedAt.UTC()
			if j.state.Since.IsZero() {
				j.state.Since = time.Now().UTC()
			}
		}
		data, err := json.Marshal(job.Watchdog)
		if err != nil {
			return err
		}
		watchdog = string(data)
	} else {
		j.state.WatchdogFired = false
		j.state.Since = time.Time{}
	}
	if job.FailurePolicy != nil {
		data, err := json.Marshal(job.FailurePolicy)
		if err != nil {
			return err
		}
		policy = string(data)
	} else {
		j.state.Failures = 0
		j.state.FailureActive = false
		j.state.FailureNotified = nil
	}
	if job.Watchdog == nil && !j.state.FailureActive {
		j.state.Notified = nil
	}
	state, err := json.Marshal(j.state)
	if err != nil {
		return err
	}
	// A queued alert may outlive a restart. Do not send it to a recipient
	// that has since been removed, or after the policy is switched off.
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_alerts WHERE job_id=? AND (
 (kind='watchdog' AND channel_id NOT IN (SELECT value FROM json_each(?, '$.channels'))) OR
 (kind IN ('failure','recovery') AND channel_id NOT IN (SELECT value FROM json_each(?, '$.alert_channels'))) OR
 (kind='recovery' AND NOT COALESCE(json_extract(?, '$.notify_on_recovery'),0)))`, job.ID, watchdog, policy, policy); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE jobs SET watchdog=?,failure_policy=?,monitor_state=? WHERE id=?`, watchdog, policy, string(state), job.ID)
	return err
}

// finishExecutions changes state exactly once per terminal transition. Alerts
// are enqueued in the same transaction. No notification I/O occurs here.
func (s *Store) finishExecutions(ctx context.Context, id string, status model.ExecutionStatus, at time.Time, detail string, recoverAll bool) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	where := "id=? AND status IN ('running','pending')"
	args := []any{string(status), at.UTC(), nullableString(detail)}
	if recoverAll {
		where = "status='running'"
	} else {
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, `UPDATE executions SET status=?,finished_at=?,error=? WHERE `+where+` RETURNING job_id,trigger_type`, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var jobs []string
	n := 0
	for rows.Next() {
		var jobID, trigger string
		if err := rows.Scan(&jobID, &trigger); err != nil {
			return 0, err
		}
		n++
		if jobID != "__adhoc__" && (trigger == model.TriggerTypeCron || trigger == model.TriggerTypeManual) {
			jobs = append(jobs, jobID)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if !recoverAll && n == 0 {
		var existing model.ExecutionStatus
		err := tx.QueryRowContext(ctx, "SELECT status FROM executions WHERE id=?", id).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		if err != nil {
			return 0, err
		}
		if existing != status {
			return 0, ErrConflict
		}
		return 0, nil
	}
	pending := false
	for _, jobID := range jobs {
		j, err := readMonitor(ctx, tx, jobID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} // job was deleted after admission
		if err != nil {
			return 0, err
		}
		queued, err := j.record(ctx, tx, status, at.UTC())
		if err != nil {
			return 0, err
		}
		pending = pending || queued
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if pending {
		s.signalAlerts()
	}
	return n, nil
}

func (j *monitorJob) record(ctx context.Context, tx *sql.Tx, status model.ExecutionStatus, at time.Time) (bool, error) {
	var queued bool
	var err error
	switch status {
	case model.ExecutionSuccess:
		if j.state.FailureActive && j.policy != nil && j.policy.NotifyOnRecovery {
			queued, err = j.queue(ctx, tx, "recovery", j.policy.AlertChannels, at, 0)
			if err != nil {
				return false, err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET last_success_at=?,monitor_state='{}' WHERE id=?`, at, j.id)
		return queued, err
	case model.ExecutionFailed:
		if j.policy == nil {
			return false, nil
		}
		j.state.Failures++
		if j.state.Failures >= j.policy.ConsecutiveFailures {
			// An earlier build may have left a pending watchdog on a now
			// frequent job. Recovery can reach the threshold before first drain.
			if _, err := j.discardIneligibleWatchdogs(ctx, tx, at, nil); err != nil {
				return false, err
			}
			if j.enabled && j.policy.AutoDisable {
				if _, err := tx.ExecContext(ctx, "UPDATE jobs SET enabled=0,disabled_reason='failure_policy',updated_at=? WHERE id=?", at, j.id); err != nil {
					return false, err
				}
				j.enabled = false
			}
			j.state.FailureActive = true
			cooldown, err := j.policy.CooldownDuration()
			if err != nil {
				return false, err
			}
			queued, err = j.queue(ctx, tx, "failure", j.policy.AlertChannels, at, cooldown)
			if err != nil {
				return false, err
			}
		}
	default:
		return false, errors.New("invalid terminal status")
	}
	return queued, j.save(ctx, tx)
}

func (j *monitorJob) save(ctx context.Context, tx *sql.Tx) error {
	data, err := json.Marshal(j.state)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE jobs SET monitor_state=? WHERE id=?", string(data), j.id)
	return err
}

// Only an unclaimed row owns a reversible reservation. Previously claimed
// channels and newer incidents retain their watchdog suppression state.
func (j *monitorJob) releaseWatchdog(channel string, at time.Time) {
	if j.lastSuccess.Valid && !at.After(j.lastSuccess.Time) {
		return
	}
	if last, ok := j.state.Notified[channel]; ok && last.Equal(at) {
		delete(j.state.Notified, channel)
		j.state.WatchdogFired = false
	}
}

// Reconcile the entire pending batch, including a row already removed by
// DELETE RETURNING during claim. No other failure can interleave channels.
func (j *monitorJob) discardIneligibleWatchdogs(ctx context.Context, tx *sql.Tx, now time.Time, claim *Alert) (bool, error) {
	if claim == nil {
		if !j.state.WatchdogFired {
			return false, nil
		}
		var pending bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_alerts WHERE job_id=? AND kind='watchdog')`, j.id).Scan(&pending)
		if err != nil || !pending {
			return false, err
		}
	}
	eligible, err := j.schedule.eligible(now)
	if err != nil {
		// An unreadable legacy schedule must not block terminal execution
		// writes or the failure alerts behind it in the queue.
		slog.Warn("discarding pending watchdog with invalid schedule", "job_id", j.id)
	} else if j.watchdog != nil && eligible {
		return false, nil
	}
	if claim != nil {
		j.releaseWatchdog(claim.ChannelID, claim.CreatedAt)
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM job_alerts WHERE job_id=? AND kind='watchdog'
 RETURNING channel_id,created_at`, j.id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return false, err
		}
		j.releaseWatchdog(id, at)
	}
	return true, rows.Err()
}

func (j *monitorJob) queue(ctx context.Context, tx *sql.Tx, kind string, channels []string, at time.Time, cooldown time.Duration) (bool, error) {
	if j.state.Notified == nil {
		j.state.Notified = make(map[string]time.Time)
	}
	queued := false
	for _, id := range channels {
		last, sent := j.state.Notified[id]
		switch kind {
		case "watchdog":
			if sent {
				continue
			}
		case "failure":
			if j.state.FailureNotified == nil {
				j.state.FailureNotified = make(map[string]time.Time)
			}
			previous, repeat := j.state.FailureNotified[id]
			if repeat && at.Sub(previous) < cooldown {
				continue
			}
			// Replace only this channel's pending watchdog for the current
			// incident. A watchdog already claimed cannot veto the first failure.
			if !repeat && sent && j.state.WatchdogFired {
				if _, err := tx.ExecContext(ctx, `DELETE FROM job_alerts WHERE job_id=? AND kind='watchdog' AND channel_id=? AND created_at=?`, j.id, id, last.UTC()); err != nil {
					return false, err
				}
			}
			j.state.FailureNotified[id] = at
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_alerts(job_id,channel_id,kind,created_at,failures,enabled) VALUES(?,?,?,?,?,?)`, j.id, id, kind, at, j.state.Failures, j.enabled); err != nil {
			return false, err
		}
		j.state.Notified[id] = at
		queued = true
	}
	return queued, nil
}

type watchdogSchedule struct {
	expr, zone string
}

// Every active date uses the same hour/minute set. Examine all wall-clock
// slots, including hours separated by long pauses, independent of scan time.
func (s watchdogSchedule) eligible(now time.Time) (bool, error) {
	loc, err := time.LoadLocation(s.zone)
	if err != nil {
		return false, err
	}
	schedule, err := cronx.Parse(s.expr)
	if err != nil {
		return false, err
	}
	spec, ok := schedule.(*robfigcron.SpecSchedule)
	if !ok {
		return false, errors.New("expected a five-field cron schedule")
	}
	const minGap = 5 * time.Minute
	first, last := -1, -1
	for h := range 24 {
		if spec.Hour&(1<<h) == 0 {
			continue
		}
		for m := range 60 {
			if spec.Minute&(1<<m) == 0 {
				continue
			}
			slot := h*60 + m
			if first < 0 {
				first = slot
			} else if time.Duration(slot-last)*time.Minute <= minGap {
				return false, nil
			}
			last = slot
		}
	}
	// The last and first slots are neighbors only on consecutive active days.
	if time.Duration(24*60-last+first)*time.Minute <= minGap && consecutiveDates(*spec) {
		return false, nil
	}

	// A clock change can shorten an otherwise safe gap. Check elapsed time
	// on both sides of any transition in the next active day's vicinity.
	if spec.Location != time.Local {
		loc = spec.Location
	}
	next := spec.Next(now.In(loc))
	if next.IsZero() {
		return false, errors.New("no next cron occurrence")
	}
	before, after := next.ZoneBounds()
	for _, change := range []time.Time{before, after} {
		if change.IsZero() || change.Before(next.Add(-24*time.Hour)) || change.After(next.Add(24*time.Hour)) {
			continue
		}
		a := spec.Next(change.Add(-minGap - time.Second))
		if !a.IsZero() && a.Before(change) {
			if b := spec.Next(a); !b.IsZero() && b.Sub(a) <= minGap {
				return false, nil
			}
		}
	}
	return true, nil
}

// Five-field cron has no year constraint. The 28 years from 2000 through
// 2027 include all seven weekday alignments of both common and leap years.
// Let the parser match dates, including DOM/DOW rules, once per active date
// in UTC so DST cannot change the calendar adjacency check.
func consecutiveDates(spec robfigcron.SpecSchedule) bool {
	spec.Hour, spec.Minute, spec.Second, spec.Location = 1, 1, 1, time.UTC
	start := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(28, 0, 0)
	for d := spec.Next(start.Add(-time.Second)); !d.IsZero() && d.Before(end); {
		next := spec.Next(d)
		if next.Sub(d) == 24*time.Hour {
			return true
		}
		d = next
	}
	return false
}

// CheckWatchdogs includes disabled jobs. Filter frequent schedules before
// opening a transaction, then verify the schedule is still current.
func (s *Store) CheckWatchdogs(ctx context.Context, now time.Time) error {
	rows, err := s.db.QueryContext(ctx, "SELECT id,cron_expr,timezone FROM jobs WHERE watchdog IS NOT NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	type candidate struct {
		id       string
		schedule watchdogSchedule
	}
	var jobs []candidate
	for rows.Next() {
		var job candidate
		if err := rows.Scan(&job.id, &job.schedule.expr, &job.schedule.zone); err != nil {
			return err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var failures []error
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		eligible, err := job.schedule.eligible(now)
		if err == nil && eligible {
			err = s.checkWatchdog(ctx, job.id, job.schedule, now.UTC())
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("watchdog job %s: %w", job.id, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Store) checkWatchdog(ctx context.Context, id string, schedule watchdogSchedule, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := readMonitor(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if j.watchdog == nil || j.state.WatchdogFired || j.schedule != schedule {
		return nil
	}
	baseline := j.state.Since
	if j.lastSuccess.Valid {
		baseline = j.lastSuccess.Time
	}
	interval, err := time.ParseDuration(j.watchdog.MaxSuccessInterval)
	if err != nil {
		return err
	}
	if now.Before(baseline.Add(interval)) {
		return nil
	}
	j.state.WatchdogFired = true
	pending, err := j.queue(ctx, tx, "watchdog", j.watchdog.Channels, now, 0)
	if err != nil {
		return err
	}
	if err := j.save(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if pending {
		s.signalAlerts()
	}
	return nil
}

type Alert struct {
	JobID, ChannelID, Kind string
	CreatedAt              time.Time
	Failures               int
	Enabled                bool
}

func (s *Store) signalAlerts() {
	select {
	case s.alertReady <- struct{}{}:
	default:
	}
}
func (s *Store) AlertsReady() <-chan struct{} { return s.alertReady }

// TakeAlert commits the claim before delivery. An ambiguous submission is never
// replayed automatically. Unclaimed alerts survive shutdown and retention.
func (s *Store) TakeAlert(ctx context.Context) (Alert, error) {
	return s.TakeAlertAt(ctx, time.Now())
}

// TakeAlertAt checks eligibility and commits the claim or cancellation in
// the same transaction. A concurrent cron edit sees either a pending alert
// it can revoke, or a delivery already admitted to the notifier.
func (s *Store) TakeAlertAt(ctx context.Context, now time.Time) (Alert, error) {
	for {
		a, discard, err := s.claimAlert(ctx, now)
		if err != nil || !discard {
			return a, err
		}
	}
}

func (s *Store) claimAlert(ctx context.Context, now time.Time) (Alert, bool, error) {
	var a Alert
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return a, false, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `DELETE FROM job_alerts WHERE id=(SELECT MIN(id) FROM job_alerts)
 RETURNING job_id,channel_id,kind,created_at,failures,enabled`).Scan(&a.JobID, &a.ChannelID, &a.Kind, &a.CreatedAt, &a.Failures, &a.Enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, ErrNotFound
	}
	if err != nil {
		return a, false, err
	}
	discard := false
	if a.Kind == "watchdog" {
		j, err := readMonitor(ctx, tx, a.JobID)
		if err != nil {
			return a, false, err
		}
		// DELETE RETURNING already removed this reservation from the legacy
		// lookup. Persist its kind before a later failure loses that evidence.
		if j.legacyCooldowns {
			j.excludeLegacyWatchdog(a.ChannelID, a.CreatedAt)
		}
		discard, err = j.discardIneligibleWatchdogs(ctx, tx, now, &a)
		if err != nil {
			return a, false, err
		}
		if discard || j.legacyCooldowns {
			if err := j.save(ctx, tx); err != nil {
				return a, false, err
			}
		}
	}
	return a, discard, tx.Commit()
}
