package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/scheduler"
	"crontab-reminder/internal/store"
)

type localNotifier func(context.Context, string) error

func (f localNotifier) Send(ctx context.Context, _ model.NotificationPayload, target string) error {
	return f(ctx, target)
}

func testNotificationAPI(t *testing.T, send localNotifier) (*Server, http.Handler) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ok", "flaky", "broken"} {
		ch := &model.ChannelResource{ID: id, Type: model.ChannelTelegram, Config: []byte(`{"chat_id":"` + id + `"}`)}
		if err := st.CreateChannelResource(t.Context(), ch); err != nil {
			t.Fatal(err)
		}
	}
	reg := notifier.Registry{"telegram": send}
	runner := scheduler.New(st, reg, slog.New(slog.NewTextHandler(io.Discard, nil)), scheduler.Config{Workers: 1})
	s := New(st, "test", StatsConfig{}, reg, runner)
	t.Cleanup(func() {
		s.cancelWork()
		s.Shutdown(context.Background())
		st.Close()
	})
	return s, s.Router()
}

func testPost(ctx context.Context, router http.Handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestSendRetriesOnlyFailedChannels(t *testing.T) {
	calls := map[string]int{}
	s, router := testNotificationAPI(t, func(ctx context.Context, target string) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("missing per-attempt deadline")
		}
		calls[target]++
		if target == "broken" || target == "flaky" && calls[target]%2 == 1 {
			return errors.New("failed channel")
		}
		return nil
	})
	s.pipeline.Backoff = func(int) time.Duration { return time.Millisecond }
	const body = `{"steps":[
		{"step_id":"first","type":"notification","retry":2,"timeout":1,"config":{"channels":["ok","flaky"]}},
		{"step_id":"second","type":"notification","retry":2,"config":{"channels":["ok","broken"]},"continue_on_error":false},
		{"step_id":"skipped","type":"notification","config":{"channels":["ok"]}}
	]}`
	for n := 1; n <= 2; n++ {
		rec := testPost(t.Context(), router, "/send", body)
		var resp sendResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != 200 || resp.Status != "failed" || len(resp.Steps) != 2 {
			t.Fatalf("response: %s, %v", rec.Body, err)
		}
		e, err := s.store.GetExecution(t.Context(), resp.ExecutionID)
		if err != nil || e.Status != model.ExecutionFailed || e.FinishedAt == nil || e.ScheduledAt != nil ||
			!strings.Contains(e.Error, "broken") || strings.Contains(e.Error, "flaky") {
			t.Fatalf("adhoc execution: %+v, %v", e, err)
		}
		for _, steps := range [][]model.ExecutionStep{e.Steps, resp.Steps} {
			if len(steps) != 2 || steps[0].Status != "success" || steps[0].Stdout != "2/2 channels sent" ||
				steps[0].Error != "" || steps[1].Status != "failed" || steps[1].Stdout != "1/2 channels sent" {
				t.Fatalf("step summary: %+v", steps)
			}
		}
		if calls["ok"] != 2*n || calls["flaky"] != 2*n || calls["broken"] != 2*n {
			t.Fatalf("attempt counts: %v", calls)
		}
	}
}

func TestManualExecutionSurvivesDisconnectAndJoinsShutdown(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		name := "drain"
		if timeout {
			name = "deadline"
		}
		t.Run(name, func(t *testing.T) {
			started := make(chan context.Context, 1)
			release := make(chan struct{})
			s, router := testNotificationAPI(t, func(ctx context.Context, _ string) error {
				started <- ctx
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			job := &model.Job{ID: "j", Title: "test", CronExpr: "* * * * *", Timezone: "UTC", NextRunAt: time.Now().UTC(),
				Steps: []model.Step{{ID: "s", StepID: "notify", Type: "notification", Config: []byte(`{"channels":["ok"]}`)}}}
			if err := s.store.CreateJob(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			client, disconnect := context.WithCancel(t.Context())
			rec := testPost(client, router, "/jobs/j/trigger", "")
			disconnect()
			var resp triggerResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusCreated {
				t.Fatalf("trigger: %v, %s", err, rec.Body)
			}
			select {
			case ctx := <-started:
				if err := ctx.Err(); err != nil {
					t.Fatalf("detached execution canceled by disconnect: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("manual execution never started")
			}
			s.StopIntake()
			if rec := testPost(t.Context(), router, "/jobs/j/trigger", ""); rec.Code != 503 {
				t.Fatalf("trigger during drain returned %d", rec.Code)
			}
			if rec := testPost(t.Context(), router, "/send", "{}"); rec.Code != 503 {
				t.Fatalf("send during drain returned %d", rec.Code)
			}
			grace := time.Second
			want := model.ExecutionSuccess
			if timeout {
				grace = 50 * time.Millisecond
				want = model.ExecutionFailed
			}
			shutdown, cancel := context.WithTimeout(t.Context(), grace)
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); s.Shutdown(shutdown) }()
			select {
			case <-done:
				t.Fatal("shutdown returned with pending manual execution")
			case <-time.After(10 * time.Millisecond):
			}
			if !timeout {
				close(release)
			}
			select {
			case <-done:
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("manual execution blocked shutdown")
			}
			e, err := s.store.GetExecution(t.Context(), resp.ExecutionID)
			if err != nil || e.Status != want || e.FinishedAt == nil || len(e.Steps) != 1 || e.Steps[0].Status != string(want) || len(s.manualSlots) != 0 {
				t.Fatalf("manual result: %+v, %v", e, err)
			}
		})
	}
}

func TestSendCancellationDuringBackoffPersistsFailure(t *testing.T) {
	for _, mode := range []string{"disconnect", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			attempts := make(chan struct{}, 3)
			s, router := testNotificationAPI(t, func(context.Context, string) error {
				attempts <- struct{}{}
				return errors.New("retryable")
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				result <- testPost(ctx, router, "/send", `{"steps":[
					{"step_id":"first","type":"notification","retry":3,"config":{"channels":["broken"]}},
					{"step_id":"later","type":"notification","config":{"channels":["ok"]}}
				]}`)
			}()
			select {
			case <-attempts:
			case <-time.After(time.Second):
				t.Fatal("first attempt not started")
			}
			if mode == "shutdown" {
				shutdown, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
				defer stop()
				s.Shutdown(shutdown)
			} else {
				cancel()
			}
			select {
			case rec := <-result:
				var resp sendResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != 200 || resp.Status != "failed" {
					t.Fatalf("response: %s, %v", rec.Body, err)
				}
				e, err := s.store.GetExecution(t.Context(), resp.ExecutionID)
				if err != nil || e.Status != model.ExecutionFailed || e.FinishedAt == nil || len(e.Steps) != 1 || e.Steps[0].Status != "failed" || len(attempts) != 0 || len(s.manualSlots) != 0 {
					t.Fatalf("interrupted send: %+v %v", e, err)
				}
			case <-time.After(time.Second):
				t.Fatal("retry ignored cancellation")
			}
		})
	}
}
