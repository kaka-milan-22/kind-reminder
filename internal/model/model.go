package model

import (
	"encoding/json"
	"time"
)

type ChannelType string

const (
	ChannelTelegram ChannelType = "telegram"
	ChannelEmail    ChannelType = "email"
	ChannelWebhook  ChannelType = "webhook"
)

type Job struct {
	ID            string         `json:"id"`
	CronExpr      string         `json:"cron"`
	Timezone      string         `json:"timezone"`
	Title         string         `json:"title"`
	Enabled       bool           `json:"enabled"`
	NextRunAt     time.Time      `json:"next_run_at"`
	LastRunAt     *time.Time     `json:"last_run_at,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
	Steps         []Step         `json:"steps,omitempty"`
	Watchdog      *Watchdog      `json:"watchdog,omitempty"`
	FailurePolicy *FailurePolicy `json:"failure_policy,omitempty"`
}

type ChannelResource struct {
	ID         string          `json:"id"`
	Type       ChannelType     `json:"type"`
	ProviderID string          `json:"provider_id,omitempty"`
	Config     json.RawMessage `json:"config"`
	CreatedAt  time.Time       `json:"created_at"`
}

type Provider struct {
	ID        string          `json:"id"`
	Type      ChannelType     `json:"type"`
	Config    json.RawMessage `json:"config"`
	CreatedAt time.Time       `json:"created_at"`
}

type ExecutionStatus string

const (
	ExecutionPending ExecutionStatus = "pending"
	ExecutionRunning ExecutionStatus = "running"
	ExecutionSuccess ExecutionStatus = "success"
	ExecutionFailed  ExecutionStatus = "failed"
)

type TriggerType = string

const (
	TriggerTypeCron   TriggerType = "cron"
	TriggerTypeManual TriggerType = "manual"
	TriggerTypeAdhoc  TriggerType = "adhoc"
)

type Execution struct {
	ID          string          `json:"id"`
	JobID       string          `json:"job_id"`
	ScheduledAt *time.Time      `json:"scheduled_at"`
	TriggeredAt time.Time       `json:"triggered_at"`
	StartedAt   *time.Time      `json:"started_at,omitempty"`
	FinishedAt  *time.Time      `json:"finished_at,omitempty"`
	Status      ExecutionStatus `json:"status"`
	TriggerType TriggerType     `json:"trigger_type"`
	TriggeredBy string          `json:"triggered_by,omitempty"`
	Error       string          `json:"error,omitempty"`
	Steps       []ExecutionStep `json:"steps,omitempty"`
}
