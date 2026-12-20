package api

import (
	"bytes"
	"crontab-reminder/internal/scheduler"
	"crontab-reminder/internal/store"
	"encoding/json"
	"github.com/go-chi/chi/v5"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestRouteAuthorization(t *testing.T) {
	router := New(nil, "test-token", StatsConfig{}, nil, nil).Router()
	err := chi.Walk(router.(chi.Routes), func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		for _, token := range []string{"", "Bearer wrong"} {
			req := httptest.NewRequest(method, strings.ReplaceAll(path, "{id}", "example"), nil)
			req.Header.Set("Authorization", token)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			want := 401
			if path == "/health" || path == "/ui" {
				want = 200
			}
			if rec.Code != want {
				t.Errorf("%s %s: got %d want %d", method, path, rec.Code, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAuthenticatedBodyLimits(t *testing.T) {
	router := New(nil, "test-token", StatsConfig{}, nil, nil).Router()
	for _, tc := range []struct {
		path       string
		size, want int
	}{{"/send", 2, 400}, {"/send", 1<<20 + 1, 413}, {"/jobs/id/trigger", 64<<10 + 1, 413}} {
		req := httptest.NewRequest("POST", tc.path, bytes.NewReader(bytes.Repeat([]byte{' '}, tc.size)))
		req.ContentLength = -1
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: got %d want %d", tc.path, rec.Code, tc.want)
		}
	}
}

func TestConfigRedaction(t *testing.T) {
	for _, raw := range []string{`{"BOT_TOKEN":"sample","Pass":"sample","url":"sample","headers":{"auth":"sample"}}`, `["sample"]`} {
		if strings.Contains(string(maskedConfig([]byte(raw))), "sample") {
			t.Fatal("secret in list response")
		}
	}
}

func TestManualExecutionCapacity(t *testing.T) {
	s := New(nil, "test", StatsConfig{}, nil, nil)
	for range cap(s.manualSlots) {
		if !s.reserveExecution(httptest.NewRecorder()) {
			t.Fatal("unexpected rejection")
		}
	}
	rec := httptest.NewRecorder()
	if s.reserveExecution(rec) || rec.Code != 429 {
		t.Fatal("expected backpressure")
	}
	<-s.manualSlots
	if !s.reserveExecution(httptest.NewRecorder()) {
		t.Fatal("released slot unavailable")
	}
}

func TestTelegramFailureAcrossExecutionAPIAndLogs(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "synthetic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var logs bytes.Buffer
	sched := scheduler.New(st, nil, slog.New(slog.NewTextHandler(&logs, nil)), scheduler.Config{Workers: 1})
	server := New(st, "test-token", StatsConfig{}, nil, sched)
	router := server.Router()
	call := func(method, path, body string, want int) string {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: %d", method, path, rec.Code)
		}
		return rec.Body.String()
	}
	// An invalid URL character forces request construction to fail before dialing.
	const secret = "synthetic-telegram-private"
	call("POST", "/providers", `{"id":"p","type":"telegram","config":{"bot_token":"synthetic-telegram-private\n"}}`, 201)
	call("POST", "/channels", `{"id":"c","type":"telegram","provider_id":"p","config":{"chat_id":"1"}}`, 201)
	const steps = `[{"step_id":"n","type":"notification","config":{"channels":["c"]}}]`
	created := call("POST", "/jobs", `{"title":"test","cron":"* * * * *","timezone":"UTC","steps":`+steps+`}`, 201)
	var job struct{ ID string }
	if err := json.Unmarshal([]byte(created), &job); err != nil {
		t.Fatal(err)
	}
	resp := call("POST", "/jobs/"+job.ID+"/trigger?wait=true", "", 200)
	var result triggerResponse
	if err := json.Unmarshal([]byte(resp), &result); err != nil || result.Status != "failed" {
		t.Fatal("expected failed notification")
	}
	execution := call("GET", "/executions/"+result.ExecutionID, "", 200)
	if !strings.Contains(execution, "invalid telegram request") {
		t.Fatal("missing failure category")
	}
	adhoc := call("POST", "/send", `{"steps":`+steps+`}`, 200)
	providers := call("GET", "/providers", "", 200)
	// The terminal row can be visible before the manual runner's last log.
	server.Shutdown(t.Context())
	for _, v := range []string{logs.String(), execution, adhoc, providers} {
		if strings.Contains(v, secret) {
			t.Fatal("provider credential exposed")
		}
	}
}
