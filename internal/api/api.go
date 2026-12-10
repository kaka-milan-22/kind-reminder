package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"crontab-reminder/internal/config"
	cronx "crontab-reminder/internal/cron"
	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/store"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type Server struct {
	store       *store.Store
	apiToken    string
	notifiers   notifier.Registry
	stats       StatsConfig
	runner      JobRunner
	manualSlots chan struct{}
}

type SchedulerStatusProvider interface {
	IsRunning() bool
	QueueLen() int
	WorkerCount() int
	QueueType() string
	RateLimitPerSec() int
}

// JobRunner executes a job's steps for a given execution ID.
// The execution must already be inserted in the DB before calling Run.
type JobRunner interface {
	RunExecution(ctx context.Context, job *model.Job, execID string, scheduledAt *time.Time, overrides map[string]map[string]any)
}

type StatsConfig struct {
	TelegramToken string
	SMTPHost      string
	SMTPPort      int
	SMTPUser      string
	SMTPPass      string
	SMTPFrom      string
	Webhook       config.WebhookConfig
	Scheduler     SchedulerStatusProvider
}

func New(st *store.Store, apiToken string, stats StatsConfig, notifiers notifier.Registry, runner JobRunner) *Server {
	workers := schedulerWorkers(stats.Scheduler)
	if workers < 1 {
		workers = 10
	}
	return &Server{manualSlots: make(chan struct{}, workers), store: st, apiToken: apiToken, stats: stats, notifiers: notifiers, runner: runner}
}

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	// Operations dashboard (unauthenticated static page; its API calls are gated).
	r.Get("/ui", s.uiHandler)
	r.Group(func(r chi.Router) {
		r.Use(s.authMiddleware)
		r.Use(requestLimits(64))

		// Fast routes: pure DB work. Bound by a short timeout so a slow client
		// or a wedged handler can't hold a connection indefinitely.
		r.Group(func(r chi.Router) {
			r.Use(timeoutMiddleware(15 * time.Second))
			r.Get("/stats", s.statsHandler)
			r.Post("/jobs", s.createJob)
			r.Get("/jobs", s.listJobs)
			r.Get("/jobs/{id}", s.getJob)
			r.Patch("/jobs/{id}", s.patchJob)
			r.Delete("/jobs/{id}", s.deleteJob)
			r.Get("/executions", s.listExecutions)
			r.Get("/executions/{id}", s.getExecutionHandler)
			r.Post("/providers", s.createProvider)
			r.Get("/providers", s.listProviders)
			r.Delete("/providers/{id}", s.deleteProvider)
			r.Post("/channels", s.createChannel)
			r.Get("/channels", s.listChannels)
			r.Delete("/channels/{id}", s.deleteChannel)
		})

		// SMTP diagnostics performs a live network probe; give it a higher
		// ceiling than the fast routes but still bound it so it can't hang.
		r.Group(func(r chi.Router) {
			r.Use(timeoutMiddleware(30 * time.Second))
			r.Post("/diagnostics/smtp", s.smtpDiagnosticHandler)
		})

		// Long-running synchronous endpoints: no blanket timeout. /send runs
		// steps inline (per-step timeout, up to 5min by default) and trigger
		// honors its own ?wait timeout; both manage their own ctx deadlines.
		r.Post("/send", s.sendHandler)
		r.Post("/jobs/{id}/trigger", s.triggerJob)
	})
	return r
}

// timeoutMiddleware bounds a handler with http.TimeoutHandler, returning a JSON
// 503 body if the deadline is exceeded.
func timeoutMiddleware(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.TimeoutHandler(next, d, `{"error":"request timeout"}`)
	}
}

// --- Request types ---

type stepRequest struct {
	StepID          string          `json:"step_id"`
	OrderIndex      int             `json:"order_index"`
	Type            string          `json:"type"`
	Config          json.RawMessage `json:"config"`
	Timeout         int             `json:"timeout"`
	Retry           int             `json:"retry"`
	ContinueOnError *bool           `json:"continue_on_error"`
}

type createJobRequest struct {
	Cron     string        `json:"cron"`
	Timezone string        `json:"timezone"`
	Title    string        `json:"title"`
	Enabled  bool          `json:"enabled"`
	Steps    []stepRequest `json:"steps"`
}

type patchJobRequest struct {
	Cron     *string        `json:"cron"`
	Timezone *string        `json:"timezone"`
	Title    *string        `json:"title"`
	Enabled  *bool          `json:"enabled"`
	Steps    *[]stepRequest `json:"steps"`
}

func stepsFromRequest(reqs []stepRequest) []model.Step {
	steps := make([]model.Step, 0, len(reqs))
	for _, r := range reqs {
		cfg := json.RawMessage("{}")
		if len(r.Config) > 0 {
			cfg = r.Config
		}
		steps = append(steps, model.Step{
			ID:              uuid.NewString(),
			StepID:          r.StepID,
			OrderIndex:      r.OrderIndex,
			Type:            r.Type,
			Config:          cfg,
			Timeout:         r.Timeout,
			Retry:           r.Retry,
			ContinueOnError: r.ContinueOnError == nil || *r.ContinueOnError,
		})
	}
	return steps
}

// --- Handlers ---

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var req createJobRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := validateJobRequest(req.Cron, req.Timezone, req.Title, req.Steps); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	now := time.Now().UTC()
	nextRun, err := cronx.NextRun(req.Cron, req.Timezone, now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	job := &model.Job{
		ID:        uuid.NewString(),
		CronExpr:  req.Cron,
		Timezone:  req.Timezone,
		Title:     req.Title,
		Enabled:   req.Enabled,
		NextRunAt: nextRun,
		CreatedAt: now,
		UpdatedAt: now,
		Steps:     stepsFromRequest(req.Steps),
	}
	if err := s.store.CreateJob(r.Context(), job); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": job.ID})
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.store.ListJobs(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	job, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) patchJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	current, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	var req patchJobRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	updated := *current
	cronChanged, tzChanged, enabledChanged := false, false, false

	if req.Cron != nil {
		updated.CronExpr = strings.TrimSpace(*req.Cron)
		cronChanged = true
	}
	if req.Timezone != nil {
		updated.Timezone = strings.TrimSpace(*req.Timezone)
		tzChanged = true
	}
	if req.Title != nil {
		updated.Title = strings.TrimSpace(*req.Title)
	}
	if req.Enabled != nil {
		enabledChanged = updated.Enabled != *req.Enabled
		updated.Enabled = *req.Enabled
	}
	if req.Steps != nil {
		updated.Steps = stepsFromRequest(*req.Steps)
	} else {
		updated.Steps = nil // don't replace steps if not provided
	}

	if err := validateJobFields(updated.CronExpr, updated.Timezone, updated.Title); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	if updated.Enabled && (cronChanged || tzChanged || enabledChanged) {
		nextRun, err := cronx.NextRun(updated.CronExpr, updated.Timezone, time.Now().UTC())
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		updated.NextRunAt = nextRun
	}
	updated.UpdatedAt = time.Now().UTC()

	if err := s.store.UpdateJob(r.Context(), &updated); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Re-fetch to include updated steps
	result, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) deleteJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.store.DeleteJob(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listExecutions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := parseInt(q.Get("limit"), 50)
	offset := parseInt(q.Get("offset"), 0)
	includeAdhoc := q.Get("include_adhoc") == "true"

	status := strings.TrimSpace(q.Get("status"))
	switch status {
	case "", string(model.ExecutionRunning), string(model.ExecutionSuccess), string(model.ExecutionFailed):
		// ok
	default:
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid status %q", status))
		return
	}

	execs, err := s.store.ListExecutionsOpts(r.Context(), store.ListExecutionsOpts{
		JobID:        q.Get("job_id"),
		Status:       status,
		Limit:        limit,
		Offset:       offset,
		IncludeAdhoc: includeAdhoc,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, execs)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if s.apiToken == "" || subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+s.apiToken)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Buffer bounded request bodies before handlers can act on partial JSON.
func requestLimits(concurrent int) func(http.Handler) http.Handler {
	slots := make(chan struct{}, concurrent)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			default:
				writeErr(w, http.StatusTooManyRequests, errors.New("too many requests"))
				return
			}
			if r.Body != nil && r.Body != http.NoBody {
				limit := int64(1 << 20)
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/trigger") {
					limit = 64 << 10
				}
				body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
				if err != nil {
					var large *http.MaxBytesError
					if errors.As(err, &large) {
						writeErr(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"))
					} else {
						writeErr(w, http.StatusBadRequest, errors.New("could not read request body"))
					}
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (s *Server) reserveExecution(w http.ResponseWriter) bool {
	select {
	case s.manualSlots <- struct{}{}:
		return true
	default:
		writeErr(w, http.StatusTooManyRequests, errors.New("manual execution capacity reached"))
		return false
	}
}

// --- Validation ---

func validateJobRequest(cron, tz, title string, steps []stepRequest) error {
	if err := validateJobFields(cron, tz, title); err != nil {
		return err
	}
	for _, st := range steps {
		if strings.TrimSpace(st.StepID) == "" {
			return errors.New("step_id is required")
		}
		if st.Type != "shell" && st.Type != "webhook" && st.Type != "notification" {
			return errors.New("step type must be shell, webhook, or notification")
		}
	}
	return nil
}

func validateJobFields(cron, tz, title string) error {
	if strings.TrimSpace(cron) == "" {
		return errors.New("cron is required")
	}
	if _, err := cronx.Parse(cron); err != nil {
		return err
	}
	if err := cronx.ValidateTimezone(tz); err != nil {
		return err
	}
	if strings.TrimSpace(title) == "" {
		return errors.New("title is required")
	}
	return nil
}

// --- Helpers ---

func parseInt(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return def
	}
	return v
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	if code >= 500 {
		err = errors.New(http.StatusText(code))
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func maskedConfig(raw json.RawMessage) json.RawMessage {
	var cfg map[string]any
	if json.Unmarshal(raw, &cfg) != nil || cfg == nil {
		return json.RawMessage("{}")
	}
	for key := range cfg {
		switch strings.ToLower(key) {
		case "bot_token", "pass", "password", "smtp_pass", "secret", "token", "authorization", "headers", "url", "base_url":
			cfg[key] = "***"
		}
	}
	masked, _ := json.Marshal(cfg)
	return masked
}
