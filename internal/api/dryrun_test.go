package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/store"
)

func TestJobValidationRejectsIncompleteTimezonePrefix(t *testing.T) {
	steps := []model.Step{{StepID: "test", Type: "shell", Config: []byte(`{"script":"true"}`)}}
	for _, expr := range []string{"TZ=UTC", "CRON_TZ=UTC", "TZ=UTC  ", "TZ= * * * * *"} {
		if err := validateJobRequest(expr, "UTC", "fixture", steps); err == nil || !strings.Contains(err.Error(), "cron") {
			t.Fatalf("invalid schedule accepted: %q, %v", expr, err)
		}
	}
	if err := validateJobRequest("CRON_TZ=UTC 0 8 * * *", "UTC", "fixture", steps); err != nil {
		t.Fatal(err)
	}
}

func TestDryRunIsAuthenticatedLocalAndSideEffectFree(t *testing.T) {
	var sent atomic.Int32
	s, router := testNotificationAPI(t, func(context.Context, string) error { sent.Add(1); return nil })
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer target.Close()
	marker := filepath.Join(t.TempDir(), "must-not-exist")
	body := fmt.Sprintf(`{"title":"check","timezone":"UTC","cron":"0 8 * * *","enabled":true,
	"watchdog":{"max_success_interval":"48h","channels":["ok"]},
	"failure_policy":{"consecutive_failures":2,"alert_channels":["ok"]},
	"steps":[
	{"step_id":"notify","order_index":2,"type":"notification","config":{"channels":["ok"],"message_template":"{{ (index .steps \"cmd\").Stdout }} {{.steps.http.Status}} {{.now.Format \"15:04\"}}"}},
	{"step_id":"cmd","type":"shell","config":{"script":"echo synthetic-secret > '%s'"}},
	{"step_id":"http","type":"webhook","config":{"url":"%s","body_template":"{{.job.Title}}","headers":{"X-Test":"{{.steps.cmd.ExitCode}}"}}}
	]}`, marker, target.URL)
	const route = "/jobs/dry-run"
	unauth := httptest.NewRecorder()
	router.ServeHTTP(unauth, httptest.NewRequest("POST", route, strings.NewReader(body)))
	if unauth.Code != 401 {
		t.Fatalf("unauthenticated: %d", unauth.Code)
	}
	check := func(body string, wantValid bool, issue string) {
		t.Helper()
		raw := submit(t, router, "POST", route, body, 200)
		var result dryRunResult
		if err := json.Unmarshal(raw, &result); err != nil || result.Valid != wantValid || (len(result.Issues) == 0) != wantValid || len(result.RuntimeOnly) == 0 ||
			!strings.Contains(strings.Join(result.Issues, " "), issue) || strings.Contains(string(raw), "synthetic-secret") || strings.Contains(string(raw), target.URL) {
			t.Fatalf("dry-run result %s, %v; expected valid=%v issue=%q", raw, err, wantValid, issue)
		}
	}
	check(body, true, "")
	for _, tc := range []struct{ from, to, issue string }{
		{"0 8 * * *", "0 0 31 2 *", "cron"}, {"UTC", "Unknown/zone", "timezone"},
		{".steps.http.Status", ".steps.missing.Status", "earlier step"},
		{".steps.cmd.ExitCode", ".steps.notify.ExitCode", "earlier step"},
		{`index .steps \"cmd\"`, `index .steps \"missing\"`, "earlier step"},
		{".Stdout", ".Missing", "result field"}, {".job.Title", ".job.Bad", "job field"},
		{"{{.job.Title}}", "{{", "template syntax"},
		{"48h", "-1h", "max_success_interval"},
		{`"consecutive_failures":2`, `"consecutive_failures":0`, "consecutive_failures"},
	} {
		check(strings.Replace(body, tc.from, tc.to, 1), false, tc.issue)
	}
	ctx := t.Context()
	if err := s.store.CreateProvider(ctx, &model.Provider{ID: "bad", Type: model.ChannelTelegram, Config: []byte(`{"bot_token":"synthetic-secret\n"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateProvider(ctx, &model.Provider{ID: "local", Type: model.ChannelWebhook, Config: []byte(fmt.Sprintf(`{"base_url":%q}`, target.URL))}); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []model.ChannelResource{
		{ID: "missing-provider", Type: model.ChannelTelegram, ProviderID: "gone", Config: []byte(`{"chat_id":"1"}`)},
		{ID: "invalid-provider", Type: model.ChannelTelegram, ProviderID: "bad", Config: []byte(`{"chat_id":"1"}`)},
		{ID: "mail", Type: model.ChannelEmail, Config: []byte(`{"to":"fixture@example.invalid"}`)},
		{ID: "relative", Type: model.ChannelWebhook, Config: []byte(`{"url":"/path"}`)},
		{ID: "bound", Type: model.ChannelWebhook, ProviderID: "local", Config: []byte(`{"url":"/path"}`)},
		{ID: "mismatch", Type: model.ChannelEmail, ProviderID: "local", Config: []byte(`{"to":"fixture@example.invalid"}`)},
		{ID: "absolute", Type: model.ChannelWebhook, Config: []byte(`{"url":"https://example.invalid/synthetic-secret"}`)},
	} {
		if err := s.store.CreateChannelResource(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	for id, issue := range map[string]string{"missing-provider": "provider not found", "invalid-provider": "invalid provider", "mail": "fallback", "relative": "base URL", "absolute": "", "missing": "channel not found"} {
		check(strings.ReplaceAll(body, `["ok"]`, `["`+id+`"]`), issue == "", issue)
	}
	check(strings.ReplaceAll(body, `["ok"]`, `["bound"]`), true, "")
	s.notifiers["webhook"] = notifier.NewWebhookNotifier(target.URL, 1)
	check(strings.ReplaceAll(body, `["ok"]`, `["relative"]`), true, "")
	check(strings.ReplaceAll(body, `["ok"]`, `["mismatch"]`), false, "types do not match")
	raw := submit(t, router, "POST", route, `{"synthetic-secret":true}`, 400)
	if strings.Contains(string(raw), "synthetic-secret") {
		t.Fatal("input leaked")
	}
	jobs, err := s.store.ListJobs(ctx)
	if err != nil || len(jobs) != 0 {
		t.Fatal(jobs, err)
	}
	execs, err := s.store.ListExecutionsOpts(ctx, store.ListExecutionsOpts{IncludeAdhoc: true})
	if err != nil || len(execs) != 0 || sent.Load() != 0 || len(s.manualSlots) != 0 {
		t.Fatal("dry run had side effects", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("shell executed", err)
	}
}

func TestPolicySettingsAreOptInAndPatchable(t *testing.T) {
	s, router := testNotificationAPI(t, func(context.Context, string) error { return nil })
	id := createTestJob(t, router, jobPrefix+`[{"step_id":"a","type":"shell","config":{"script":"true"}}]}`)
	path := "/jobs/" + id
	read := func() model.Job {
		t.Helper()
		var j model.Job
		if err := json.Unmarshal(submit(t, router, "GET", path, "", 200), &j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	if j := read(); j.Watchdog != nil || j.FailurePolicy != nil {
		t.Fatal("not opt-in")
	}
	for _, body := range []string{
		`{"watchdog":{"max_success_interval":"0s","channels":["ok"]}}`,
		`{"failure_policy":{"consecutive_failures":1,"alert_channels":["gone"]}}`,
		`{"failure_policy":{"consecutive_failures":1,"cooldown":"-30s","alert_channels":["ok"]}}`,
		`{"watchdog":{"max_success_interval":"30s","channels":[]}}`,
	} {
		submit(t, router, "PATCH", path, body, 400)
	}
	submit(t, router, "PATCH", path, `{"watchdog":{"max_success_interval":"30m","channels":["ok"]},"failure_policy":{"consecutive_failures":2,"alert_channels":["ok"],"notify_on_recovery":true}}`, 200)
	submit(t, router, "PATCH", path, `{"title":"renamed"}`, 200)
	j := read()
	if j.Watchdog == nil || j.FailurePolicy == nil || j.FailurePolicy.AutoDisable || !j.FailurePolicy.NotifyOnRecovery {
		t.Fatal(j)
	}
	submit(t, router, "PATCH", path, `{"watchdog":null,"failure_policy":null}`, 200)
	if j := read(); j.Watchdog != nil || j.FailurePolicy != nil {
		t.Fatal(j)
	}
	if _, err := s.store.TakeAlert(t.Context()); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("unexpected alert", err)
	}
}
