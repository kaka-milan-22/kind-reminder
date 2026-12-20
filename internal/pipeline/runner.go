// Package pipeline runs admitted cron, manual and adhoc executions.
package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"crontab-reminder/internal/executor"
	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/store"

	"github.com/google/uuid"
)

type PipelineRunner struct {
	store     *store.Store
	logger    *slog.Logger
	Executors map[string]executor.Executor
	Backoff   func(int) time.Duration
}

func New(st *store.Store, registry notifier.Registry, log *slog.Logger) *PipelineRunner {
	return &PipelineRunner{
		store: st, logger: log,
		Executors: map[string]executor.Executor{
			"shell":        executor.NewShellExecutor(),
			"webhook":      executor.NewWebhookExecutor(),
			"notification": executor.NewNotificationExecutor(st, registry),
		},
		Backoff: func(attempt int) time.Duration {
			return [...]time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}[min(attempt, 3)-1]
		},
	}
}

func Ordered(steps []model.Step) []model.Step {
	out := slices.Clone(steps)
	slices.SortStableFunc(out, func(a, b model.Step) int { return cmp.Compare(a.OrderIndex, b.OrderIndex) })
	return out
}

func (p *PipelineRunner) attempt(ctx context.Context, run *model.RunContext, step model.Step) model.StepResult {
	exec, ok := p.Executors[step.Type]
	if !ok {
		return model.StepResult{Status: "failed", Error: "unknown step type: " + step.Type}
	}
	timeout := time.Duration(step.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	attempts := max(1, step.Retry)
	var res model.StepResult
	for n := 1; n <= attempts; n++ {
		if err := ctx.Err(); err != nil {
			if n == 1 {
				return model.StepResult{Status: "failed", Error: err.Error()}
			}
			break
		}
		stepCtx, cancel := context.WithTimeout(ctx, timeout)
		res = exec.Execute(stepCtx, run, step)
		cancel()
		p.logger.Info("step attempt", "execution_id", run.ExecutionID, "step_id", step.StepID, "attempt", n, "status", res.Status)
		if res.Status == "success" || n == attempts {
			break
		}
		select {
		case <-ctx.Done():
			return res
		case <-time.After(p.Backoff(n)):
		}
	}
	return res
}

// Run receives an already admitted execution. Keep the full captured output
// for downstream templates, and return the same bounded records SQLite stores.
func (p *PipelineRunner) Run(ctx context.Context, run model.RunContext, steps []model.Step) (model.Execution, error) {
	run.Results = make(map[string]model.StepResult)
	run.SentChannels = nil
	out := model.Execution{ID: run.ExecutionID, JobID: run.JobID, Status: model.ExecutionSuccess}
	var failures []string
	var writeErr error
	for _, step := range Ordered(steps) {
		if ctx.Err() != nil {
			break
		}
		start := time.Now().UTC()
		res := p.attempt(ctx, &run, step)
		end := time.Now().UTC()
		run.Results[step.StepID] = res
		es := model.ExecutionStep{
			ID: uuid.NewString(), ExecutionID: run.ExecutionID, StepID: step.StepID, Type: step.Type, Status: res.Status,
			StartedAt: &start, FinishedAt: &end, ExitCode: res.ExitCode, Stdout: store.StepOutput(res.Stdout), Stderr: store.StepOutput(res.Stderr), Error: res.Error,
		}
		if err := p.store.SaveExecutionStep(ctx, es); err != nil {
			p.logger.Error("save execution step failed", "execution_id", run.ExecutionID, "step_id", step.StepID, "error", err)
			writeErr = err
			failures = append(failures, step.StepID+": cannot persist step")
			break
		}
		out.Steps = append(out.Steps, es)
		if res.Status != "success" {
			detail := res.Error
			if detail == "" {
				detail = fmt.Sprintf("failed (exit code %d)", res.ExitCode)
			}
			failures = append(failures, step.StepID+": "+detail)
			if !step.ContinueOnError {
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, "execution interrupted: "+err.Error())
	}
	if len(failures) > 0 {
		out.Status = model.ExecutionFailed
		out.Error = strings.Join(failures, "; ")
	}
	finished := time.Now().UTC()
	out.FinishedAt = &finished
	err := p.store.MarkExecutionFinished(ctx, out.ID, out.Status, finished, out.Error)
	if err != nil {
		p.logger.Error("finalize execution failed", "execution_id", out.ID, "error", err)
	} else {
		p.logger.Info("execution finished", "execution_id", out.ID, "status", out.Status)
	}
	return out, errors.Join(writeErr, err)
}
