package scheduler

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	cronx "crontab-reminder/internal/cron"
	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/pipeline"
	"crontab-reminder/internal/queue"
	"crontab-reminder/internal/store"

	"github.com/google/uuid"
)

type Config struct {
	TickInterval    time.Duration
	Workers         int
	QueueSize       int
	QueueType       string
	RateLimitPerSec int
	MaxLateness     time.Duration
	ShutdownTimeout time.Duration
}

type task struct {
	Job         model.Job
	ExecutionID string
	ScheduledAt *time.Time
	Overrides   map[string]map[string]any
}

type Scheduler struct {
	store     *store.Store
	pipeline  *pipeline.PipelineRunner
	cfg       Config
	logger    *slog.Logger
	dispatchQ queue.DispatchQueue[task]
	running   atomic.Bool
	prepare   sync.Once
	startErr  error
}

func New(st *store.Store, regs notifier.Registry, logger *slog.Logger, cfg Config) *Scheduler {
	if cfg.MaxLateness <= 0 {
		cfg.MaxLateness = time.Minute
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = 30 * time.Second
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 10
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 100
	}
	if cfg.QueueType == "" {
		cfg.QueueType = "memory"
	}
	var dispatchQ queue.DispatchQueue[task]
	switch cfg.QueueType {
	case "memory":
		dispatchQ = queue.NewMemoryQueue[task](cfg.QueueSize, cfg.Workers, cfg.RateLimitPerSec)
	default:
		logger.Warn("unknown queue type, fallback to memory queue", "queue_type", cfg.QueueType)
		dispatchQ = queue.NewMemoryQueue[task](cfg.QueueSize, cfg.Workers, cfg.RateLimitPerSec)
	}

	return &Scheduler{store: st, pipeline: pipeline.New(st, regs, logger), logger: logger, cfg: cfg, dispatchQ: dispatchQ}
}

// Prepare must complete before the HTTP listener admits manual executions.
// Start also calls it for standalone use, without running recovery twice.
func (s *Scheduler) Prepare(ctx context.Context) error {
	s.prepare.Do(func() {
		n, err := s.store.RecoverStaleExecutions(ctx)
		s.startErr = err
		if n > 0 {
			s.logger.Warn("recovered stale executions on startup", "count", n)
		}
	})
	return s.startErr
}

func (s *Scheduler) Start(ctx context.Context) {
	if err := s.Prepare(ctx); err != nil {
		s.logger.Error("recover stale executions failed", "error", err)
		return
	}
	s.running.Store(true)
	defer s.running.Store(false)

	// Cancel intake immediately, but let admitted tasks finish during grace.
	workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	s.dispatchQ.StartWorkers(workCtx, func(c context.Context, t task) error {
		s.handleTask(c, t)
		return nil
	})
	// Start grace at intake cancellation, even if a producer is still
	// finishing a failed enqueue. Join both producer and pool before return.
	drained := make(chan struct{})
	context.AfterFunc(ctx, func() {
		defer close(drained)
		timer := time.AfterFunc(s.cfg.ShutdownTimeout, cancel)
		defer timer.Stop()
		if q, ok := s.dispatchQ.(interface{ CloseAndWait() }); ok {
			q.CloseAndWait()
		}
	})

	s.runOnce(ctx, time.Now().UTC())
	ticker := time.NewTicker(s.cfg.TickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			<-drained
			return
		case <-ticker.C:
			s.runOnce(ctx, time.Now().UTC())
		}
	}
}

func (s *Scheduler) IsRunning() bool      { return s.running.Load() }
func (s *Scheduler) QueueLen() int        { return s.dispatchQ.Len() }
func (s *Scheduler) WorkerCount() int     { return s.dispatchQ.Workers() }
func (s *Scheduler) QueueType() string    { return s.dispatchQ.Type() }
func (s *Scheduler) RateLimitPerSec() int { return s.dispatchQ.RateLimitPerSec() }

func (s *Scheduler) runOnce(ctx context.Context, nowUTC time.Time) {
	nowMinute := nowUTC.UTC().Truncate(time.Minute)
	jobs, err := s.store.ListDueJobs(ctx, nowMinute)
	if err != nil {
		s.logger.Error("list due jobs failed", "error", err)
		return
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		s.dispatchJob(ctx, job, job.NextRunAt, nowUTC)
	}
}

func (s *Scheduler) dispatchJob(ctx context.Context, job model.Job, scheduledAt time.Time, nowUTC time.Time) {
	scheduledAt = scheduledAt.UTC()
	if scheduledAt.After(nowUTC) || !scheduledAt.Equal(job.NextRunAt) {
		return
	}
	execID := uuid.NewString()

	nextRunAt, err := cronx.NextRunAfter(job.CronExpr, job.Timezone, scheduledAt, nowUTC)
	if err != nil {
		s.logger.Error("calculate next run failed", "job_id", job.ID, "error", err)
		return
	}

	// Sub compares instants, including across DST boundaries.
	lateness := nowUTC.Sub(scheduledAt)
	created, err := s.store.ClaimDueJob(ctx, job, execID, nextRunAt, lateness > s.cfg.MaxLateness)
	if err != nil {
		s.logger.Error("claim due job failed", "job_id", job.ID, "error", err)
		return
	}
	if !created {
		s.logger.Info("job skipped", "job_id", job.ID, "scheduled_at", scheduledAt, "lateness", lateness)
		return
	}

	if err := s.dispatchQ.Push(ctx, task{Job: job, ExecutionID: execID, ScheduledAt: &scheduledAt}); err != nil {
		s.logger.Error("enqueue job failed", "job_id", job.ID, "error", err)
		s.finish(ctx, execID, model.ExecutionFailed, "enqueue job: "+err.Error())
	} else {
		s.logger.Info("job triggered", "job_id", job.ID, "scheduled_at", scheduledAt)
	}
}

func (s *Scheduler) handleTask(ctx context.Context, t task) {
	var scheduledAt time.Time
	if t.ScheduledAt != nil {
		scheduledAt = *t.ScheduledAt
	}
	s.runJob(ctx, &t.Job, t.ExecutionID, scheduledAt, t.Overrides)
}

func (s *Scheduler) runJob(ctx context.Context, jobSnapshot *model.Job, execID string, scheduledAt time.Time, overrides map[string]map[string]any) {
	log := s.logger.With("job_id", jobSnapshot.ID, "execution_id", execID)
	if err := ctx.Err(); err != nil {
		s.finish(ctx, execID, model.ExecutionFailed, "execution interrupted before start: "+err.Error())
		return
	}
	log.Info("execution started")

	// Cron reads current steps. Manual overrides use the validated snapshot.
	job := jobSnapshot
	if job.Steps == nil {
		var err error
		job, err = s.store.GetJob(ctx, jobSnapshot.ID)
		if err != nil {
			s.finish(ctx, execID, model.ExecutionFailed, "load job: "+err.Error())
			return
		}
	}
	steps, err := pipeline.EffectiveSteps(job.Steps, overrides)
	if err != nil {
		s.finish(ctx, execID, model.ExecutionFailed, err.Error())
		return
	}
	if _, err := s.pipeline.Run(ctx, model.RunContext{ExecutionID: execID, JobID: job.ID, Job: job,
		Timezone: job.Timezone, ScheduledAt: scheduledAt, Overrides: overrides}, steps); err != nil {
		log.Error("execution persistence failed", "error", err)
	}
}

func (s *Scheduler) finish(ctx context.Context, execID string, status model.ExecutionStatus, detail string) {
	if err := s.store.MarkExecutionFinished(ctx, execID, status, time.Now().UTC(), detail); err != nil {
		s.logger.Error("finalize execution failed", "execution_id", execID, "error", err)
		return
	}
	s.logger.Info("execution finished", "execution_id", execID, "status", status)
}

// RunExecution runs a job's steps and marks the execution finished.
// The execution must already be inserted (status=running) before calling this.
// This method is safe to call from a goroutine.
func (s *Scheduler) RunExecution(ctx context.Context, job *model.Job, execID string, scheduledAt *time.Time, overrides map[string]map[string]any) {
	var schedTime time.Time
	if scheduledAt != nil {
		schedTime = *scheduledAt
	}
	s.runJob(ctx, job, execID, schedTime, overrides)
}
