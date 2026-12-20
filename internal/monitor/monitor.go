// Package monitor checks opted-in jobs and dispatches operational alerts.
// It runs independently of cron workers inside the server process.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/store"
)

type Monitor struct {
	st       *store.Store
	registry notifier.Registry
	log      *slog.Logger
	now      func() time.Time
	ticker   func(time.Duration) (<-chan time.Time, func())
}

func New(st *store.Store, reg notifier.Registry, log *slog.Logger) *Monitor {
	return &Monitor{st: st, registry: reg, log: log, now: time.Now,
		ticker: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		},
	}
}

func (m *Monitor) Run(ctx context.Context) {
	ticks, stop := m.ticker(5 * time.Minute)
	defer stop()
	// Serial delivery keeps incident/recovery ordering. A slow provider
	// cannot delay watchdog checks or hold the store connection.
	done := make(chan struct{})
	retry := make(chan struct{}, 1)
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			m.drain(ctx)
			select {
			case <-ctx.Done():
				return
			case <-m.st.AlertsReady():
			case <-retry:
			}
		}
	}()
	for now := m.now(); ctx.Err() == nil; {
		if err := m.st.CheckWatchdogs(ctx, now); err != nil && ctx.Err() == nil {
			m.log.Error("watchdog check failed", "error", err)
		}
		select {
		case <-ctx.Done():
		case now = <-ticks:
			select {
			case retry <- struct{}{}:
			default:
			}
		}
	}
	<-done
}

func (m *Monitor) drain(ctx context.Context) {
	for ctx.Err() == nil {
		alert, err := m.st.TakeAlertAt(ctx, m.now())
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				m.log.Error("read pending job alert failed", "error", err)
			}
			return
		}
		if err := m.deliver(ctx, alert); err != nil {
			// Transport errors can contain secrets. Keep logs metadata-only.
			m.log.Error("job alert delivery failed", "job_id", alert.JobID, "kind", alert.Kind, "channel_id", alert.ChannelID)
		}
	}
}

func (m *Monitor) deliver(parent context.Context, a store.Alert) error {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	ch, err := m.st.GetChannelResource(ctx, a.ChannelID)
	if err != nil {
		return err
	}
	var provider *model.Provider
	if ch.ProviderID != "" {
		provider, err = m.st.GetProvider(ctx, ch.ProviderID)
		if err != nil {
			return err
		}
	}
	if err := notifier.ValidateBinding(*ch, provider, m.registry); err != nil {
		return err
	}
	var message string
	switch a.Kind {
	case "watchdog":
		message = "No successful execution within the configured interval."
	case "failure":
		message = fmt.Sprintf("%d consecutive job failures.", a.Failures)
	case "recovery":
		message = "Job succeeded after a failure incident."
	}
	if !a.Enabled {
		message += " Scheduling is disabled."
	}
	payload := model.NotificationPayload{JobID: a.JobID, Title: "Kind Reminder " + a.Kind,
		Message: message, TriggeredAt: a.CreatedAt, ScheduledAt: a.CreatedAt, Timezone: "UTC"}
	return notifier.SendViaChannelResource(ctx, payload, *ch, provider, m.registry)
}
