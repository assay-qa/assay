package integrations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
)

const (
	// AlertKindFailure denotes an active CI test failure notification.
	AlertKindFailure = "FAILURE"
	// AlertKindQuarantine denotes a test newly quarantined due to trailing flake score/flaky passes.
	AlertKindQuarantine = "QUARANTINE"
	// AlertKindLeadApproval denotes a self-heal draft requiring Lead human approval (ADR-007).
	AlertKindLeadApproval = "LEAD_APPROVAL"

	// DefaultSlackDedupeTTL avoids duplicate repeat Slack alerts across immediate CI retries/runs.
	DefaultSlackDedupeTTL = 6 * time.Hour
)

// SlackAlertEvent describes one outbound alert candidate prior to deduplication and formatting.
type SlackAlertEvent struct {
	Kind         string  `json:"kind"`
	TestID       string  `json:"testId"`
	RunID        string  `json:"runId,omitempty"`
	StepID       string  `json:"stepId,omitempty"`
	ErrorCode    string  `json:"errorCode,omitempty"`
	Category     string  `json:"category,omitempty"`
	Summary      string  `json:"summary,omitempty"`
	Env          string  `json:"env,omitempty"`
	ReproCommand string  `json:"reproCommand,omitempty"`
	FlakeScore   float64 `json:"flakeScore,omitempty"`
	ApprovalID   string  `json:"approvalId,omitempty"`
}

// SlackDispatchResult summarizes Slack Block Kit webhook dispatch and deduplication counts.
type SlackDispatchResult struct {
	Sent              bool     `json:"sent"`
	DispatchedCount   int      `json:"dispatchedCount"`
	DeduplicatedCount int      `json:"deduplicatedCount"`
	SignaturesSent    []string `json:"signaturesSent,omitempty"`
	Warning           string   `json:"warning,omitempty"`
}

type slackDedupeState struct {
	Entries map[string]time.Time `json:"entries"`
}

// SlackDedupeStore persists recently sent alert signatures for cross-run deduplication (SRS-024).
type SlackDedupeStore struct {
	Path string
	TTL  time.Duration
}

// NewSlackDedupeStore creates a file-backed deduplication store with safe TTL defaults.
func NewSlackDedupeStore(path string, ttl time.Duration) *SlackDedupeStore {
	if ttl <= 0 {
		ttl = DefaultSlackDedupeTTL
	}
	return &SlackDedupeStore{Path: path, TTL: ttl}
}

// AlertSignature computes a stable SHA-256 signature for deduplicating repeat failure/quarantine/approval alerts.
func AlertSignature(ev SlackAlertEvent) string {
	norm := strings.Join([]string{
		strings.ToUpper(strings.TrimSpace(ev.Kind)),
		strings.TrimSpace(ev.TestID),
		strings.TrimSpace(ev.StepID),
		strings.TrimSpace(ev.ErrorCode),
		strings.ToUpper(strings.TrimSpace(ev.Category)),
	}, "|")
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// FilterNew prunes expired entries, removes in-batch duplicates and already-seen signatures, and returns fresh events.
func (s *SlackDedupeStore) FilterNew(events []SlackAlertEvent, now time.Time) ([]SlackAlertEvent, []string, int) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	state := s.load(now)
	batchSeen := make(map[string]bool, len(events))
	fresh := make([]SlackAlertEvent, 0, len(events))
	sigs := make([]string, 0, len(events))
	deduped := 0

	for _, ev := range events {
		sig := AlertSignature(ev)
		if batchSeen[sig] {
			deduped++
			continue
		}
		batchSeen[sig] = true
		if sentAt, ok := state.Entries[sig]; ok && now.Sub(sentAt) < s.TTL {
			deduped++
			continue
		}
		fresh = append(fresh, ev)
		sigs = append(sigs, sig)
	}
	return fresh, sigs, deduped
}

// RecordSent persists signatures to disk atomically so subsequent runs deduplicate them.
func (s *SlackDedupeStore) RecordSent(sigs []string, now time.Time) error {
	if strings.TrimSpace(s.Path) == "" || len(sigs) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	state := s.load(now)
	for _, sig := range sigs {
		state.Entries[sig] = now.UTC()
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".slack-dedupe-*.tmp")
	if err != nil {
		return os.WriteFile(s.Path, data, 0o600)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, s.Path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func (s *SlackDedupeStore) load(now time.Time) slackDedupeState {
	state := slackDedupeState{Entries: make(map[string]time.Time)}
	if strings.TrimSpace(s.Path) == "" {
		return state
	}
	raw, err := os.ReadFile(s.Path)
	if err != nil {
		return state
	}
	var decoded slackDedupeState
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Entries == nil {
		return state
	}
	for sig, ts := range decoded.Entries {
		if now.Sub(ts) < s.TTL {
			state.Entries[sig] = ts
		}
	}
	return state
}

// BuildSlackBlockKitPayload formats scrubbed failure, quarantine, and approval cards using Slack Block Kit.
func BuildSlackBlockKitPayload(events []SlackAlertEvent, env string) map[string]any {
	scrubber := evidence.NewScrubber()
	scrub := func(s string) string {
		out, _ := scrubber.ScrubText(strings.TrimSpace(s))
		return out
	}

	envLabel := firstNonEmptyString(scrub(env), "default")
	headerText := fmt.Sprintf("Assay QA Alert (%s) — %d event(s)", envLabel, len(events))

	blocks := []map[string]any{
		{
			"type": "header",
			"text": map[string]any{
				"type": "plain_text",
				"text": headerText,
			},
		},
	}

	for idx, ev := range events {
		if idx > 0 {
			blocks = append(blocks, map[string]any{"type": "divider"})
		}
		title := fmt.Sprintf("*[%s]* `%s`", strings.ToUpper(scrub(ev.Kind)), scrub(ev.TestID))
		var meta []string
		if ev.Category != "" {
			meta = append(meta, "category=`"+scrub(ev.Category)+"`")
		}
		if ev.ErrorCode != "" {
			meta = append(meta, "code=`"+scrub(ev.ErrorCode)+"`")
		}
		if ev.StepID != "" {
			meta = append(meta, "step=`"+scrub(ev.StepID)+"`")
		}
		if ev.Kind == AlertKindQuarantine || ev.FlakeScore > 0 {
			meta = append(meta, fmt.Sprintf("flakeScore=%.1f%%", ev.FlakeScore))
		}
		if ev.ApprovalID != "" {
			meta = append(meta, "approval=`"+scrub(ev.ApprovalID)+"`")
		}
		text := title
		if len(meta) > 0 {
			text += " (" + strings.Join(meta, ", ") + ")"
		}
		if ev.Summary != "" {
			text += "\n" + scrub(ev.Summary)
		}
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": text,
			},
		})
		if ev.ReproCommand != "" {
			blocks = append(blocks, map[string]any{
				"type": "context",
				"elements": []map[string]any{{
					"type": "mrkdwn",
					"text": fmt.Sprintf("Repro: `%s`", scrub(ev.ReproCommand)),
				}},
			})
		}
	}

	return map[string]any{
		"text":   headerText,
		"blocks": blocks,
	}
}

// DispatchSlackAlerts deduplicates failure/quarantine/approval alerts and posts Slack Block Kit webhooks non-fatally.
func DispatchSlackAlerts(
	ctx context.Context,
	webhookURL string,
	events []SlackAlertEvent,
	env string,
	dedupePath string,
	client *http.Client,
) SlackDispatchResult {
	trimmedURL := strings.TrimSpace(webhookURL)
	if trimmedURL == "" || len(events) == 0 {
		return SlackDispatchResult{}
	}

	store := NewSlackDedupeStore(dedupePath, DefaultSlackDedupeTTL)
	now := time.Now().UTC()
	fresh, sigs, deduped := store.FilterNew(events, now)
	if len(fresh) == 0 {
		return SlackDispatchResult{
			Sent:              false,
			DeduplicatedCount: deduped,
		}
	}

	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	payload := BuildSlackBlockKitPayload(fresh, env)
	raw, err := json.Marshal(payload)
	if err != nil {
		return SlackDispatchResult{
			DeduplicatedCount: deduped,
			Warning:           fmt.Sprintf("slack alert marshal error: %v", err),
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, trimmedURL, bytes.NewReader(raw))
	if err != nil {
		return SlackDispatchResult{
			DeduplicatedCount: deduped,
			Warning:           fmt.Sprintf("slack alert request error: %v", err),
		}
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return SlackDispatchResult{
			DeduplicatedCount: deduped,
			Warning:           fmt.Sprintf("slack alert dispatch failed (non-fatal): %v", err),
		}
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SlackDispatchResult{
			DeduplicatedCount: deduped,
			Warning:           fmt.Sprintf("slack webhook returned HTTP %d (non-fatal)", resp.StatusCode),
		}
	}

	_ = store.RecordSent(sigs, now)
	return SlackDispatchResult{
		Sent:              true,
		DispatchedCount:   len(fresh),
		DeduplicatedCount: deduped,
		SignaturesSent:    sigs,
	}
}
