package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/store"
)

type dryRunResult struct {
	Valid       bool     `json:"valid"`
	Issues      []string `json:"issues"`
	RuntimeOnly []string `json:"runtime_only"`
}

func (s *Server) checkChannels(ctx context.Context, ids []string) error {
	for i, id := range ids {
		ch, err := s.store.GetChannelResource(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("channels[%d]: channel not found", i)
		}
		if err != nil {
			return errors.New("cannot read channel")
		}
		var p *model.Provider
		if ch.ProviderID != "" {
			p, err = s.store.GetProvider(ctx, ch.ProviderID)
			if err != nil {
				return fmt.Errorf("channels[%d]: provider not found or unavailable", i)
			}
		}
		if err := notifier.ValidateBinding(*ch, p, s.notifiers); err != nil {
			return fmt.Errorf("channels[%d]: %w", i, err)
		}
	}
	return nil
}

func (s *Server) checkPolicies(ctx context.Context, w *model.Watchdog, p *model.FailurePolicy) error {
	if err := model.ValidatePolicies(w, p); err != nil {
		return err
	}
	if w != nil {
		if err := s.checkChannels(ctx, w.Channels); err != nil {
			return fmt.Errorf("watchdog.%w", err)
		}
	}
	if p != nil {
		if err := s.checkChannels(ctx, p.AlertChannels); err != nil {
			return fmt.Errorf("failure_policy.alert_%w", err)
		}
	}
	return nil
}

func (s *Server) dryRun(w http.ResponseWriter, r *http.Request) {
	var req createJobRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid job JSON or unknown fields"))
		return
	}
	result := dryRunResult{Issues: []string{}, RuntimeOnly: []string{
		"Step output, dynamic template values and shell results depend on execution.",
		"Channel bindings are checked locally. Credentials, permissions and network availability are not tested.",
	}}
	steps := stepsFromRequest(req.Steps)
	if err := validateJobRequest(req.Cron, req.Timezone, req.Title, steps); err != nil {
		result.Issues = append(result.Issues, err.Error())
	} else {
		for i, step := range steps {
			if step.Type != "notification" {
				continue
			}
			var cfg struct {
				Channels []string `json:"channels"`
			}
			if err := json.Unmarshal(step.Config, &cfg); err != nil {
				result.Issues = append(result.Issues, fmt.Sprintf("steps[%d]: invalid config", i))
				continue
			}
			if err := s.checkChannels(r.Context(), cfg.Channels); err != nil {
				result.Issues = append(result.Issues, fmt.Sprintf("steps[%d].config.%s", i, err))
			}
		}
	}
	if err := s.checkPolicies(r.Context(), req.Watchdog, req.FailurePolicy); err != nil {
		result.Issues = append(result.Issues, err.Error())
	}
	result.Valid = len(result.Issues) == 0
	writeJSON(w, http.StatusOK, result)
}
