package cloud

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/integrations"
)

// EscalationWebhookConfig defines Slack/Teams webhook endpoints for QA Lead escalations (SRS-016).
type EscalationWebhookConfig struct {
	SlackWebhookURL string
	TeamsWebhookURL string
	EnvName         string
	DedupePath      string
	HTTPClient      *http.Client
}

// EscalationRecord tracks a single QA Lead approval escalation and webhook notification status.
type EscalationRecord struct {
	EscalationID    string         `json:"escalationId"`
	TenantID        string         `json:"tenantId"`
	ApprovalID      string         `json:"approvalId"`
	RunID           string         `json:"runId"`
	TestID          string         `json:"testId"`
	SpecFile        string         `json:"specFile,omitempty"`
	PatchType       heal.PatchType `json:"patchType"`
	Reason          string         `json:"reason,omitempty"`
	EscalatedBy     string         `json:"escalatedBy,omitempty"`
	SlackDispatched bool           `json:"slackDispatched"`
	TeamsDispatched bool           `json:"teamsDispatched"`
	Warnings        []string       `json:"warnings,omitempty"`
	CreatedAt       time.Time      `json:"createdAt"`
	UpdatedAt       time.Time      `json:"updatedAt"`
}

// LeadQueueItem pairs an EXPECTATION_CHANGE ApprovalRecord with its latest escalation metadata.
type LeadQueueItem struct {
	Approval   ApprovalRecord    `json:"approval"`
	Escalation *EscalationRecord `json:"escalation,omitempty"`
}

// LeadEscalationQueue manages mandatory QA Lead queues & Slack/Teams notifications (SRS-016).
type LeadEscalationQueue struct {
	mu          sync.RWMutex
	escalations map[string]map[string]EscalationRecord // tenantID -> approvalID -> EscalationRecord
	webhooks    EscalationWebhookConfig
	nowFn       func() time.Time
}

// NewLeadEscalationQueue constructs an in-memory QA Lead escalation queue.
func NewLeadEscalationQueue(webhooks EscalationWebhookConfig, nowFn func() time.Time) *LeadEscalationQueue {
	if strings.TrimSpace(webhooks.EnvName) == "" {
		webhooks.EnvName = "enterprise"
	}
	return &LeadEscalationQueue{
		escalations: make(map[string]map[string]EscalationRecord),
		webhooks:    webhooks,
		nowFn:       nowFn,
	}
}

func (q *LeadEscalationQueue) now() time.Time {
	if q.nowFn != nil {
		return q.nowFn().UTC()
	}
	return time.Now().UTC()
}

// TrackAndNotify records a QA Lead escalation when rec requires Lead approval and dispatches Slack/Teams cards non-fatally.
func (q *LeadEscalationQueue) TrackAndNotify(
	ctx context.Context,
	tenantID string,
	rec ApprovalRecord,
	escalatedBy, reason string,
	overrideWebhooks *EscalationWebhookConfig,
) EscalationRecord {
	now := q.now()
	cfg := q.webhooks
	if overrideWebhooks != nil {
		if strings.TrimSpace(overrideWebhooks.SlackWebhookURL) != "" {
			cfg.SlackWebhookURL = strings.TrimSpace(overrideWebhooks.SlackWebhookURL)
		}
		if strings.TrimSpace(overrideWebhooks.TeamsWebhookURL) != "" {
			cfg.TeamsWebhookURL = strings.TrimSpace(overrideWebhooks.TeamsWebhookURL)
		}
		if strings.TrimSpace(overrideWebhooks.EnvName) != "" {
			cfg.EnvName = strings.TrimSpace(overrideWebhooks.EnvName)
		}
		if overrideWebhooks.HTTPClient != nil {
			cfg.HTTPClient = overrideWebhooks.HTTPClient
		}
	}

	ev := integrations.SlackAlertEvent{
		Kind:         integrations.AlertKindLeadApproval,
		TestID:       rec.TestID,
		RunID:        rec.RunID,
		ErrorCode:    heal.ErrCodeLeadRequired,
		Category:     string(rec.PatchType),
		Summary:      firstNonEmpty(reason, "EXPECTATION_CHANGE patch requires mandatory QA Lead approval"),
		Env:          cfg.EnvName,
		ApprovalID:   rec.ApprovalID,
		ReproCommand: "assay heal --apply-approved --approver lead " + rec.RunID,
	}
	if rec.Draft.FailingStepID != "" {
		ev.StepID = rec.Draft.FailingStepID
	}

	var slackSent, teamsSent bool
	var warnings []string
	if strings.TrimSpace(cfg.SlackWebhookURL) != "" {
		res := integrations.DispatchSlackAlerts(ctx, cfg.SlackWebhookURL, []integrations.SlackAlertEvent{ev}, cfg.EnvName, "", cfg.HTTPClient)
		slackSent = res.Sent
		if res.Warning != "" {
			warnings = append(warnings, "slack: "+res.Warning)
		}
	}
	if strings.TrimSpace(cfg.TeamsWebhookURL) != "" {
		res := integrations.DispatchTeamsAlerts(ctx, cfg.TeamsWebhookURL, []integrations.SlackAlertEvent{ev}, cfg.EnvName, "", cfg.HTTPClient)
		teamsSent = res.Sent
		if res.Warning != "" {
			warnings = append(warnings, "teams: "+res.Warning)
		}
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	tb := q.escalations[tenantID]
	if tb == nil {
		tb = make(map[string]EscalationRecord)
		q.escalations[tenantID] = tb
	}
	createdAt := now
	if prev, ok := tb[rec.ApprovalID]; ok && !prev.CreatedAt.IsZero() {
		createdAt = prev.CreatedAt
	}
	esc := EscalationRecord{
		EscalationID:    "esc_" + rec.ApprovalID,
		TenantID:        tenantID,
		ApprovalID:      rec.ApprovalID,
		RunID:           rec.RunID,
		TestID:          rec.TestID,
		SpecFile:        rec.SpecFile,
		PatchType:       rec.PatchType,
		Reason:          firstNonEmpty(reason, "EXPECTATION_CHANGE awaiting QA Lead review"),
		EscalatedBy:     escalatedBy,
		SlackDispatched: slackSent,
		TeamsDispatched: teamsSent,
		Warnings:        warnings,
		CreatedAt:       createdAt,
		UpdatedAt:       now,
	}
	tb[rec.ApprovalID] = esc
	return esc
}

// BuildQueue joins pending Lead-required approvals from approvals with recorded escalations.
func (q *LeadEscalationQueue) BuildQueue(tenantID string, approvals []ApprovalRecord) []LeadQueueItem {
	q.mu.RLock()
	tb := q.escalations[strings.TrimSpace(tenantID)]
	q.mu.RUnlock()

	var out []LeadQueueItem
	for _, apr := range approvals {
		if !apr.RequiresLeadApproval && apr.PatchType != heal.PatchExpectationChange {
			continue
		}
		if strings.EqualFold(apr.Status, heal.StatusApplied) || strings.EqualFold(apr.Status, heal.StatusRejected) {
			continue
		}
		item := LeadQueueItem{Approval: apr}
		if tb != nil {
			if esc, ok := tb[apr.ApprovalID]; ok {
				cp := esc
				item.Escalation = &cp
			}
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Approval.ApprovalID < out[j].Approval.ApprovalID })
	return out
}
