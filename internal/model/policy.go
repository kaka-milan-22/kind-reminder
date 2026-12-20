package model

import (
	"errors"
	"strings"
	"time"
)

type Watchdog struct {
	MaxSuccessInterval string   `json:"max_success_interval"`
	Channels           []string `json:"channels"`
}

type FailurePolicy struct {
	ConsecutiveFailures int      `json:"consecutive_failures"`
	AlertChannels       []string `json:"alert_channels"`
	Cooldown            string   `json:"cooldown,omitempty"`
	NotifyOnRecovery    bool     `json:"notify_on_recovery"`
	AutoDisable         bool     `json:"auto_disable"`
}

func (p FailurePolicy) CooldownDuration() (time.Duration, error) {
	if p.Cooldown == "" {
		return time.Hour, nil
	}
	return time.ParseDuration(p.Cooldown)
}

func ValidatePolicies(w *Watchdog, p *FailurePolicy) error {
	validChannels := func(ids []string) bool {
		seen := map[string]bool{}
		for _, id := range ids {
			if id == "" || strings.TrimSpace(id) != id || seen[id] {
				return false
			}
			seen[id] = true
		}
		return len(ids) > 0
	}
	if w != nil {
		if d, err := time.ParseDuration(w.MaxSuccessInterval); err != nil || d <= 0 {
			return errors.New("watchdog.max_success_interval must be a positive duration")
		}
		if !validChannels(w.Channels) {
			return errors.New("watchdog.channels requires distinct nonempty channel IDs")
		}
	}
	if p != nil {
		if p.ConsecutiveFailures < 1 {
			return errors.New("failure_policy.consecutive_failures must be positive")
		}
		if d, err := p.CooldownDuration(); err != nil || d <= 0 {
			return errors.New("failure_policy.cooldown must be a positive duration")
		}
		if !validChannels(p.AlertChannels) {
			return errors.New("failure_policy.alert_channels requires distinct nonempty channel IDs")
		}
	}
	return nil
}
