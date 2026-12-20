package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/outbound"
	"crontab-reminder/internal/tmpl"
)

var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

func ValidateConfig(step model.Step, prior map[string]bool) error {
	decode := func(dst any) error {
		dec := json.NewDecoder(bytes.NewReader(step.Config))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return fmt.Errorf("invalid %s config fields or types", step.Type)
		}
		return nil
	}
	check := func(field, value string) error {
		if err := tmpl.CheckReferences(value, prior); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		return nil
	}
	switch step.Type {
	case "shell":
		var cfg shellConfig
		if err := decode(&cfg); err != nil {
			return err
		}
		if strings.TrimSpace(cfg.Script) == "" || strings.ContainsRune(cfg.Script, 0) {
			return errors.New("shell config.script must contain a command")
		}
	case "webhook":
		var cfg webhookConfig
		if err := decode(&cfg); err != nil {
			return err
		}
		if err := outbound.Validate(cfg.URL); err != nil {
			return errors.New("webhook config.url must be an absolute HTTP(S) URL")
		}
		switch cfg.Method {
		case "", "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		default:
			return errors.New("unsupported webhook config.method")
		}
		if err := check("body_template", cfg.BodyTemplate); err != nil {
			return err
		}
		for k, v := range cfg.Headers {
			if !headerName.MatchString(k) || strings.ContainsAny(v, "\r\n\x00") {
				return errors.New("invalid webhook header")
			}
			if err := check("headers", v); err != nil {
				return err
			}
		}
	case "notification":
		var cfg notificationConfig
		if err := decode(&cfg); err != nil {
			return err
		}
		if len(cfg.Channels) == 0 {
			return errors.New("notification config.channels must be nonempty")
		}
		seen := map[string]bool{}
		for _, id := range cfg.Channels {
			if id == "" || strings.TrimSpace(id) != id || seen[id] {
				return errors.New("notification config.channels requires distinct nonempty IDs")
			}
			seen[id] = true
		}
		if err := check("title_template", cfg.TitleTemplate); err != nil {
			return err
		}
		return check("message_template", cfg.MessageTemplate)
	default:
		return errors.New("type must be shell, webhook or notification")
	}
	return nil
}
