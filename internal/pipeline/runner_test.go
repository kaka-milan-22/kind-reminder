package pipeline

import (
	"context"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/store"
)

type fakeStep func(context.Context, *model.RunContext, model.Step) model.StepResult

func (f fakeStep) Execute(ctx context.Context, run *model.RunContext, step model.Step) model.StepResult {
	return f(ctx, run, step)
}

func TestRunnerBoundedHistoryFullTemplateInputAndAttemptDeadlines(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "runner.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := New(st, nil, slog.New(slog.DiscardHandler))
	for i, d := range []time.Duration{2, 5, 10, 10} {
		if got := r.Backoff(i + 1); got != d*time.Second {
			t.Fatalf("backoff %s", got)
		}
	}
	r.Backoff = func(int) time.Duration { return time.Millisecond }
	text := strings.Repeat("a", 8191) + "界more"
	var attempts []context.Context
	r.Executors["fake"] = fakeStep(func(ctx context.Context, run *model.RunContext, step model.Step) model.StepResult {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > time.Second {
			t.Fatal("per-attempt timeout missing")
		}
		if step.StepID == "first" {
			attempts = append(attempts, ctx)
			if len(attempts) == 1 {
				return model.StepResult{Status: "failed", Error: "transient"}
			}
			if attempts[0].Err() == nil || ctx.Err() != nil {
				t.Fatal("attempt reused canceled context")
			}
			return model.StepResult{Status: "success", Stdout: text, Stderr: text}
		}
		if run.Results["first"].Stdout != text {
			t.Fatal("lost template input")
		}
		return model.StepResult{Status: "success"}
	})
	ctx := t.Context()
	if ok, err := st.InsertRunningExecution(ctx, "fixture", "__adhoc__", nil, model.TriggerTypeAdhoc, "", ""); err != nil || !ok {
		t.Fatal(ok, err)
	}
	exec, err := r.Run(ctx, model.RunContext{ExecutionID: "fixture", JobID: "__adhoc__"}, []model.Step{
		{Type: "fake", StepID: "second", OrderIndex: 1, Timeout: 1},
		{Type: "fake", StepID: "first", Timeout: 1, Retry: 2},
	})
	if err != nil || len(attempts) != 2 || exec.Status != model.ExecutionSuccess || len(exec.Steps) != 2 {
		t.Fatal(exec.Status, err)
	}
	got, err := st.GetExecution(ctx, exec.ID)
	if err != nil || !reflect.DeepEqual(got.Steps, exec.Steps) || !exec.FinishedAt.Equal(*got.FinishedAt) || got.Status != exec.Status {
		t.Fatal("persisted result differs", err)
	}
	if len(got.Steps[0].Stdout) != 8191 || !utf8.ValidString(got.Steps[0].Stderr) {
		t.Fatal("invalid output boundary")
	}
}
