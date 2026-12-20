package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/store"
)

func submit(t *testing.T, router http.Handler, method, path, body string, want int) []byte {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s got %d, want %d, %s", method, path, w.Code, want, w.Body)
	}
	return w.Body.Bytes()
}

const jobPrefix = `{"title":"fixture","cron":"* * * * *","timezone":"UTC","steps":`

func createTestJob(t *testing.T, router http.Handler, body string) string {
	t.Helper()
	var created struct{ ID string }
	if err := json.Unmarshal(submit(t, router, "POST", "/jobs", body, 201), &created); err != nil || created.ID == "" {
		t.Fatal(err)
	}
	return created.ID
}

func TestSharedPipelineOrderOverridesAndPersistedResult(t *testing.T) {
	s, router := testNotificationAPI(t, nil)
	const steps = `[
		{"step_id":"last","order_index":3,"type":"shell","config":{"script":"printf last"}},
		{"step_id":"omitted","type":"shell","retry":2,"config":{"script":"exit 7"}},
		{"step_id":"tie","order_index":0,"type":"shell","config":{"script":"printf tie"}},
		{"step_id":"alsoLast","order_index":3,"type":"shell","config":{"script":"printf done"}}
	]`
	id := createTestJob(t, router, jobPrefix+steps+"}")
	ctx := t.Context()
	before, err := s.store.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	submit(t, router, "PATCH", "/jobs/"+id, `{"title":"edited"}`, 200)
	after, err := s.store.GetJob(ctx, id)
	if err != nil || !reflect.DeepEqual(before.Steps, after.Steps) {
		t.Fatal("unrelated PATCH changed steps", err)
	}
	var triggered triggerResponse
	body := submit(t, router, "POST", "/jobs/"+id+"/trigger?wait=true", `{"override":{"omitted":{"script":"printf changed"}}}`, 200)
	if err := json.Unmarshal(body, &triggered); err != nil {
		t.Fatal(err)
	}
	manual, err := s.store.GetExecution(ctx, triggered.ExecutionID)
	if err != nil || manual.Status != model.ExecutionSuccess || len(manual.Steps) != 4 || manual.Steps[0].Stdout != "changed" {
		t.Fatal(manual, err)
	}
	s.pipeline.Backoff = func(int) time.Duration { return 20 * time.Millisecond }
	var sent sendResponse
	if err := json.Unmarshal(submit(t, router, "POST", "/send", `{"steps":`+steps+"}", 200), &sent); err != nil {
		t.Fatal(err)
	}
	saved, err := s.store.GetExecution(ctx, sent.ExecutionID)
	if err != nil || saved.Status != model.ExecutionFailed || string(saved.Status) != sent.Status || !reflect.DeepEqual(saved.Steps, sent.Steps) || len(saved.Steps) != 4 {
		t.Fatalf("response does not match history: %+v, %+v %v", sent, saved, err)
	}
	if saved.Steps[0].FinishedAt.Sub(*saved.Steps[0].StartedAt) < 20*time.Millisecond {
		t.Fatal("timing omits retry wait")
	}
	for i, want := range []string{"omitted", "tie", "last", "alsoLast"} {
		if saved.Steps[i].StepID != want || manual.Steps[i].StepID != want || after.Steps[i].StepID != want {
			t.Fatalf("wrong order at %d", i)
		}
	}
}

func TestValidationBeforeSideEffectsAcrossEntrypoints(t *testing.T) {
	calls := 0
	s, router := testNotificationAPI(t, func(context.Context, string) error { calls++; return nil })
	const valid = `{"step_id":"n","type":"notification","config":{"channels":["ok"]}}`
	id := createTestJob(t, router, jobPrefix+"["+valid+"]}")
	for _, bad := range []string{
		"[]", "null", "[" + valid + "," + valid + "]",
		`[{"step_id":"bad id","type":"shell","config":{"script":"true"}}]`,
		`[{"step_id":"n","type":"other"}]`, `[{"step_id":"n","type":"shell","config":{"script":" "}}]`,
		`[{"step_id":"n","type":"shell","config":{"script":"true"},"retry":-1}]`,
		`[{"step_id":"n","type":"shell","config":{"script":"true"},"timeout":86401}]`,
		`[{"step_id":"n","type":"notification","config":{"channels":[]}}]`,
		`[{"step_id":"n","type":"notification","config":{"channels":["ok"],"title_template":"{{"}}]`,
		`[{"step_id":"n","type":"webhook","config":{"url":"file:///tmp/x"}}]`,
		`[{"step_id":"n","type":"webhook","config":{"url":"https://example.invalid","headers":{"x":"{{"}}}]`,
	} {
		submit(t, router, "POST", "/jobs", jobPrefix+bad+"}", 400)
		submit(t, router, "PATCH", "/jobs/"+id, `{"steps":`+bad+"}", 400)
		submit(t, router, "POST", "/send", `{"steps":`+bad+"}", 400)
	}
	for _, ov := range []string{`{"n":{"channels":[]}}`, `{"missing":{}}`, `{"n":{"type":"shell"}}`, `{"n":{"message_template":"{{"}}`} {
		submit(t, router, "POST", "/jobs/"+id+"/trigger", `{"override":`+ov+"}", 400)
	}
	submit(t, router, "POST", "/send", `{"timezone":"Missing/Zone","steps":[`+valid+"]}", 400)
	submit(t, router, "PATCH", "/jobs/"+id, `{"cron":"0 0 31 2 *"}`, 400)
	job, err := s.store.GetJob(t.Context(), id)
	if err != nil || len(job.Steps) != 1 {
		t.Fatal(job, err)
	}
	job.Steps[0].Config = []byte("{}")
	if err := s.store.UpdateJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	submit(t, router, "PATCH", "/jobs/"+id, `{"title":"edit"}`, 400)
	rows, err := s.store.ListExecutionsOpts(t.Context(), store.ListExecutionsOpts{IncludeAdhoc: true})
	if err != nil || len(rows) != 0 || calls != 0 {
		t.Fatalf("side effects: %d %v %v", calls, rows, err)
	}
}

func TestStaticReferencesBeforeSideEffects(t *testing.T) {
	calls := 0
	s, router := testNotificationAPI(t, func(context.Context, string) error { calls++; return nil })
	const steps = `[
		{"step_id":"one","type":"notification","config":{"channels":["ok"]}},
		{"step_id":"mid","type":"notification","config":{"channels":["ok"],"message_template":"TEMPLATE"}},
		{"step_id":"last","type":"notification","config":{"channels":["ok"]}}
	]`
	valid := strings.Replace(steps, "TEMPLATE", "{{with .steps}}{{.one.Status}}{{end}}", 1)
	id := createTestJob(t, router, jobPrefix+valid+"}")
	path := "/jobs/" + id
	before, err := s.store.GetJob(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, expr := range []string{
		"{{(.steps).last.Status}}",
		"{{with .steps}}{{.last.Status}}{{end}}",
		"{{with .steps.one}}{{.Invalid}}{{end}}",
	} {
		t.Run(expr, func(t *testing.T) {
			bad := strings.Replace(steps, "TEMPLATE", expr, 1)
			var result dryRunResult
			body := submit(t, router, "POST", "/jobs/dry-run", jobPrefix+bad+"}", 200)
			if err := json.Unmarshal(body, &result); err != nil || result.Valid || len(result.Issues) == 0 {
				t.Errorf("dry run accepted invalid reference: %s, %v", body, err)
			}
			submit(t, router, "POST", "/jobs", jobPrefix+bad+"}", 400)
			submit(t, router, "PATCH", path, `{"steps":`+bad+"}", 400)
			submit(t, router, "POST", "/send", `{"steps":`+bad+"}", 400)
			submit(t, router, "POST", path+"/trigger?wait=true", `{"override":{"mid":{"message_template":"`+expr+`"}}}`, 400)
		})
	}
	jobs, err := s.store.ListJobs(t.Context())
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	after, err := s.store.GetJob(t.Context(), id)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("job changed", err)
	}
	rows, err := s.store.ListExecutionsOpts(t.Context(), store.ListExecutionsOpts{IncludeAdhoc: true})
	if err != nil || len(rows) != 0 || calls != 0 || len(s.manualSlots) != 0 {
		t.Fatalf("side effects: %d calls, %d executions, %v", calls, len(rows), err)
	}
}
