package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"crontab-reminder/internal/model"
)

func TestJobMonitoringReadOnlyAndPartialSave(t *testing.T) {
	s, router := testNotificationAPI(t, nil)
	const draft = jobPrefix + `[{"step_id":"notify","type":"notification","config":{"channels":["ok"]}}],
"failure_policy":{"consecutive_failures":1,"alert_channels":["ok"],"auto_disable":true}`
	id := createTestJob(t, router, draft+`,"enabled":true}`)
	path := "/jobs/" + id
	for _, url := range []string{"/jobs", path} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != 401 || strings.Contains(w.Body.String(), "monitoring") {
			t.Fatal(url, w.Code, w.Body)
		}
	}
	// A stale editor has an enabled snapshot. Saving its title after an
	// automatic disable must leave the policy, step identity and source intact.
	var before model.Job
	if err := json.Unmarshal(submit(t, router, "GET", path, "", 200), &before); err != nil || !before.Enabled {
		t.Fatal(before, err)
	}
	ctx := t.Context()
	if ok, err := s.store.InsertRunningExecution(ctx, "failed", id, nil, model.TriggerTypeManual, "", ""); err != nil || !ok {
		t.Fatal(ok, err)
	}
	at := time.Date(2026, 2, 22, 1, 0, 0, 0, time.UTC)
	if err := s.store.MarkExecutionFinished(ctx, "failed", model.ExecutionFailed, at, ""); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"monitoring":{"disabled_reason":"manual"}}`, `{"disabled_reason":"manual"}`, `{"monitor_state":{}}`} {
		submit(t, router, "PATCH", path, body, 400)
		submit(t, router, "POST", "/jobs", draft+","+body[1:], 400)
	}
	saved := submit(t, router, "PATCH", path, `{"title":"edited"}`, 200)
	var job model.Job
	if err := json.Unmarshal(saved, &job); err != nil || job.Enabled || job.Title != "edited" || job.FailurePolicy == nil || !job.FailurePolicy.AutoDisable || job.Steps[0].ID != before.Steps[0].ID {
		t.Fatal(string(saved), err)
	}
	var list []json.RawMessage
	if err := json.Unmarshal(submit(t, router, "GET", "/jobs", "", 200), &list); err != nil || len(list) != 1 {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{saved, list[0], submit(t, router, "GET", path, "", 200)} {
		var view struct{ Monitoring map[string]any }
		if err := json.Unmarshal(raw, &view); err != nil {
			t.Fatal(err)
		}
		m := view.Monitoring
		last, exists := m["last_success_at"]
		if len(m) != 3 || !exists || last != nil || m["consecutive_failures"] != float64(1) || m["disabled_reason"] != "failure_policy" {
			t.Fatal(string(raw))
		}
		for _, private := range []string{"monitor_state", "Notified", "FailureActive", "job_alerts", "chat_id"} {
			if strings.Contains(string(raw), private) {
				t.Fatal("unexpected monitoring data", private)
			}
		}
	}
	off := createTestJob(t, router, draft+`,"enabled":false}`)
	if raw := submit(t, router, "GET", "/jobs/"+off, "", 200); !strings.Contains(string(raw), `"disabled_reason":"created_disabled"`) {
		t.Fatal(string(raw))
	}
}

func TestDashboardHistoryFilters(t *testing.T) {
	s, router := testNotificationAPI(t, nil)
	ctx := t.Context()
	at := time.Date(2026, 2, 22, 12, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		id, job, trigger string
		status           model.ExecutionStatus
	}{
		{"first", "j", model.TriggerTypeManual, model.ExecutionFailed},
		{"second", "j", model.TriggerTypeManual, model.ExecutionFailed},
		{"success", "j", model.TriggerTypeManual, model.ExecutionSuccess},
		{"unrelated", "other", model.TriggerTypeManual, model.ExecutionFailed},
		{"adhoc", "__adhoc__", model.TriggerTypeAdhoc, model.ExecutionFailed},
	} {
		if ok, err := s.store.InsertRunningExecution(ctx, row.id, row.job, nil, row.trigger, "", ""); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if err := s.store.MarkExecutionFinished(ctx, row.id, row.status, at, ""); err != nil {
			t.Fatal(err)
		}
	}
	read := func(query string, want int) []model.Execution {
		t.Helper()
		var rows []model.Execution
		raw := submit(t, router, "GET", "/executions?"+query, "", 200)
		if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != want {
			t.Fatal(string(raw), err)
		}
		return rows
	}
	read("status=failed", 3)
	read("include_adhoc=true&status=failed", 4)
	const filters = "job_id=j&status=failed&include_adhoc=true&limit=1&offset="
	first := read(filters+"0", 1)[0]
	second := read(filters+"1", 1)[0]
	if first.ID == second.ID || first.JobID != "j" || second.JobID != "j" || first.Status != model.ExecutionFailed || second.Status != model.ExecutionFailed {
		t.Fatal(first, second)
	}
	read(filters+"2", 0)
}
