package notifier

import (
	"encoding/json"
	"errors"
	"strings"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/outbound"
)

// ValidateBinding checks local configuration only. Never contact a provider
// or include configuration values or transport errors in diagnostics.
func ValidateBinding(ch model.ChannelResource, provider *model.Provider, fallback Registry) error {
	invalid := errors.New("invalid channel configuration")
	badProvider := errors.New("invalid provider configuration")
	noFallback := errors.New("no provider or configured fallback")
	if provider != nil && provider.Type != ch.Type {
		return errors.New("channel and provider types do not match")
	}
	if ch.ProviderID != "" && provider == nil {
		return errors.New("channel provider not found")
	}
	switch ch.Type {
	case model.ChannelTelegram:
		var cfg struct {
			ChatID string `json:"chat_id"`
		}
		if json.Unmarshal(ch.Config, &cfg) != nil || strings.TrimSpace(cfg.ChatID) == "" {
			return invalid
		}
		if provider != nil {
			var p struct {
				BotToken string `json:"bot_token"`
			}
			if json.Unmarshal(provider.Config, &p) != nil || strings.TrimSpace(p.BotToken) == "" || strings.ContainsAny(p.BotToken, "\r\n") {
				return badProvider
			}
		} else if fallback["telegram"] == nil {
			return noFallback
		}
	case model.ChannelEmail:
		var cfg struct {
			To string `json:"to"`
		}
		if json.Unmarshal(ch.Config, &cfg) != nil || strings.TrimSpace(cfg.To) == "" || strings.ContainsAny(cfg.To, "\r\n") {
			return invalid
		}
		if provider != nil {
			p, err := EmailConfigFromProvider(*provider)
			if err != nil || strings.TrimSpace(p.Host) == "" || p.Port < 1 || p.Port > 65535 || strings.TrimSpace(p.From) == "" || strings.ContainsAny(p.From, "\r\n") {
				return badProvider
			}
		} else if fallback["email"] == nil {
			return noFallback
		}
	case model.ChannelWebhook:
		var cfg struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(ch.Config, &cfg) != nil || strings.TrimSpace(cfg.URL) == "" {
			return invalid
		}
		var n *WebhookNotifier
		if provider != nil {
			var p struct {
				BaseURL string `json:"base_url"`
				Timeout int    `json:"timeout_seconds"`
			}
			if json.Unmarshal(provider.Config, &p) != nil || p.Timeout < 0 {
				return badProvider
			}
			n = NewWebhookNotifier(p.BaseURL, p.Timeout)
		} else if target := fallback["webhook"]; target != nil {
			var ok bool
			n, ok = target.(*WebhookNotifier)
			if !ok {
				return nil
			}
		} else {
			n = NewWebhookNotifier("", 5)
		}
		url, err := n.resolveTarget(cfg.URL)
		if err != nil || outbound.Validate(url) != nil {
			return errors.New("invalid webhook URL or missing base URL")
		}
	default:
		return errors.New("unsupported channel type")
	}
	return nil
}
