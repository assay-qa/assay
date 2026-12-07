package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
)

// TeamsDispatchResult summarizes MS Teams Adaptive Card webhook dispatch and deduplication counts.
type TeamsDispatchResult struct {
	Sent              bool     `json:"sent"`
	DispatchedCount   int      `json:"dispatchedCount"`
	DeduplicatedCount int      `json:"deduplicatedCount"`
	SignaturesSent    []string `json:"signaturesSent,omitempty"`
	Warning           string   `json:"warning,omitempty"`
}

// BuildTeamsAdaptiveCardPayload builds a scrubbed Microsoft Teams Adaptive Card v1.4 message payload (SRS §6).
func BuildTeamsAdaptiveCardPayload(events []SlackAlertEvent, env string) map[string]any {
	scrubber := evidence.NewScrubber()
	scrub := func(s string) string {
		out, _ := scrubber.ScrubText(strings.TrimSpace(s))
		return out
	}

	envLabel := firstNonEmptyString(scrub(env), "default")
	headerText := fmt.Sprintf("Assay QA Alert (%s) - %d event(s)", envLabel, len(events))

	body := []map[string]any{
		{
			"type":   "TextBlock",
			"size":   "Medium",
			"weight": "Bolder",
			"wrap":   true,
			"text":   headerText,
		},
	}

	for idx, ev := range events {
		kind := strings.ToUpper(firstNonEmptyString(scrub(ev.Kind), AlertKindFailure))
		testID := firstNonEmptyString(scrub(ev.TestID), "unknown")

		color := "Attention"
		switch kind {
		case AlertKindQuarantine:
			color = "Warning"
		case AlertKindLeadApproval:
			color = "Accent"
		}

		var facts []map[string]any
		facts = append(facts, map[string]any{"title": "Test", "value": testID})
		if ev.RunID != "" {
			facts = append(facts, map[string]any{"title": "Run", "value": scrub(ev.RunID)})
		}
		if ev.Category != "" {
			facts = append(facts, map[string]any{"title": "Category", "value": scrub(ev.Category)})
		}
		if ev.ErrorCode != "" {
			facts = append(facts, map[string]any{"title": "Error Code", "value": scrub(ev.ErrorCode)})
		}
		if ev.StepID != "" {
			facts = append(facts, map[string]any{"title": "Step", "value": scrub(ev.StepID)})
		}
		if kind == AlertKindQuarantine || ev.FlakeScore > 0 {
			facts = append(facts, map[string]any{"title": "Flake Score", "value": fmt.Sprintf("%.1f%%", ev.FlakeScore)})
		}
		if ev.ApprovalID != "" {
			facts = append(facts, map[string]any{"title": "Approval Gate", "value": scrub(ev.ApprovalID)})
		}

		items := []map[string]any{
			{
				"type":   "TextBlock",
				"text":   fmt.Sprintf("[%s] %s", kind, testID),
				"weight": "Bolder",
				"color":  color,
				"wrap":   true,
			},
			{
				"type":  "FactSet",
				"facts": facts,
			},
		}

		if ev.Summary != "" {
			items = append(items, map[string]any{
				"type": "TextBlock",
				"text": scrub(ev.Summary),
				"wrap": true,
			})
		}
		if ev.ReproCommand != "" {
			items = append(items, map[string]any{
				"type":     "TextBlock",
				"text":     "Action: " + scrub(ev.ReproCommand),
				"fontType": "Monospace",
				"size":     "Small",
				"isSubtle": true,
				"wrap":     true,
			})
		} else if kind == AlertKindLeadApproval && ev.RunID != "" {
			items = append(items, map[string]any{
				"type":     "TextBlock",
				"text":     fmt.Sprintf("Action: assay heal --apply-approved --approver lead %s", scrub(ev.RunID)),
				"fontType": "Monospace",
				"size":     "Small",
				"isSubtle": true,
				"wrap":     true,
			})
		}

		container := map[string]any{
			"type":  "Container",
			"items": items,
		}
		if idx > 0 {
			container["separator"] = true
		}
		body = append(body, container)
	}

	return map[string]any{
		"type": "message",
		"attachments": []map[string]any{
			{
				"contentType": "application/vnd.microsoft.card.adaptive",
				"contentUrl":  nil,
				"content": map[string]any{
					"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
					"type":    "AdaptiveCard",
					"version": "1.4",
					"body":    body,
				},
			},
		},
	}
}

// DispatchTeamsAlerts deduplicates failure/quarantine/approval events and posts an MS Teams Adaptive Card webhook non-fatally.
func DispatchTeamsAlerts(
	ctx context.Context,
	webhookURL string,
	events []SlackAlertEvent,
	env string,
	dedupePath string,
	client *http.Client,
) TeamsDispatchResult {
	trimmedURL := strings.TrimSpace(webhookURL)
	if trimmedURL == "" || len(events) == 0 {
		return TeamsDispatchResult{}
	}

	store := NewSlackDedupeStore(dedupePath, DefaultSlackDedupeTTL)
	now := time.Now().UTC()
	fresh, sigs, deduped := store.FilterNew(events, now)
	if len(fresh) == 0 {
		return TeamsDispatchResult{
			Sent:              false,
			DeduplicatedCount: deduped,
		}
	}

	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	payload := BuildTeamsAdaptiveCardPayload(fresh, env)
	raw, err := json.Marshal(payload)
	if err != nil {
		return TeamsDispatchResult{
			DeduplicatedCount: deduped,
			Warning:           fmt.Sprintf("teams alert marshal error: %v", err),
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, trimmedURL, bytes.NewReader(raw))
	if err != nil {
		return TeamsDispatchResult{
			DeduplicatedCount: deduped,
			Warning:           fmt.Sprintf("teams alert request error: %v", err),
		}
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return TeamsDispatchResult{
			DeduplicatedCount: deduped,
			Warning:           fmt.Sprintf("teams alert dispatch failed (non-fatal): %v", err),
		}
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return TeamsDispatchResult{
			DeduplicatedCount: deduped,
			Warning:           fmt.Sprintf("teams webhook returned HTTP %d (non-fatal)", resp.StatusCode),
		}
	}

	_ = store.RecordSent(sigs, now)
	return TeamsDispatchResult{
		Sent:              true,
		DispatchedCount:   len(fresh),
		DeduplicatedCount: deduped,
		SignaturesSent:    sigs,
	}
}
