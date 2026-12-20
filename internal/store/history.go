package store

import (
	"context"
	"log/slog"
	"time"
)

// Keep the original step IDs and order values. position records submission
// order, including ties, independently of table rebuilds or VACUUM.
func migration7PipelineHistory(db migrationDB) error {
	_, err := db.Exec(`
CREATE TABLE job_steps_v7 (
 id TEXT PRIMARY KEY, job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
 step_id TEXT NOT NULL, order_index INTEGER NOT NULL, type TEXT NOT NULL, config_json TEXT NOT NULL,
 timeout INTEGER NOT NULL DEFAULT 0, retry INTEGER NOT NULL DEFAULT 0,
 continue_on_error INTEGER NOT NULL DEFAULT 1, position INTEGER NOT NULL,
 UNIQUE(job_id,step_id));
INSERT INTO job_steps_v7 SELECT id,job_id,step_id,order_index,type,config_json,timeout,retry,continue_on_error,rowid FROM job_steps;
DROP TABLE job_steps;
ALTER TABLE job_steps_v7 RENAME TO job_steps;
CREATE INDEX idx_job_steps_order ON job_steps(job_id,order_index,position);
CREATE INDEX idx_exec_triggered ON executions(triggered_at DESC);
CREATE INDEX idx_exec_job_triggered ON executions(job_id,triggered_at DESC);
CREATE INDEX idx_exec_status_triggered ON executions(status,triggered_at DESC);
CREATE INDEX idx_exec_finished ON executions(finished_at) WHERE finished_at IS NOT NULL
 AND status IN ('success','failed') AND idempotency_key IS NULL;

-- Compact slot keys survive pruning. Preserve dedup for both the scheduler
-- and older insert paths even if the job clock is moved back.
CREATE TABLE retired_slots(job_id TEXT NOT NULL, scheduled_at TIMESTAMP NOT NULL,
 PRIMARY KEY(job_id,scheduled_at)) WITHOUT ROWID;
CREATE TRIGGER remember_slot BEFORE DELETE ON executions WHEN OLD.scheduled_at IS NOT NULL
BEGIN
 INSERT OR IGNORE INTO retired_slots VALUES(OLD.job_id,OLD.scheduled_at);
END;
CREATE TRIGGER reject_retired_slot BEFORE INSERT ON executions WHEN NEW.scheduled_at IS NOT NULL
 AND EXISTS(SELECT 1 FROM retired_slots WHERE job_id=NEW.job_id AND scheduled_at=NEW.scheduled_at)
BEGIN SELECT RAISE(IGNORE); END;`)
	return err
}

const pruneHistorySQL = `DELETE FROM executions WHERE rowid IN (
 SELECT rowid FROM executions INDEXED BY idx_exec_finished WHERE finished_at IS NOT NULL AND finished_at<?
 AND status IN ('success','failed') AND idempotency_key IS NULL
 ORDER BY finished_at LIMIT 100)`

// PruneHistory performs at most one small transaction. The FK cascades to
// execution_steps; keyed manual executions keep their original response.
func (s *Store) PruneHistory(ctx context.Context, now time.Time, retention time.Duration) (int64, error) {
	if retention <= 0 {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, pruneHistorySQL, now.UTC().Add(-retention))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) RunRetention(ctx context.Context, retention time.Duration, logger *slog.Logger) {
	if retention <= 0 {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if n, err := s.PruneHistory(ctx, time.Now(), retention); err != nil && ctx.Err() == nil {
			logger.Error("history cleanup failed", "error", err)
		} else if n > 0 {
			logger.Info("pruned execution history", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
