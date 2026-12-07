package integrations

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestDispatchTeamsAlertsAdaptiveCardAndDedupe(t *testing.T) {
	dedupePath := filepath.Join(t.TempDir(), "teams-dedupe.json")
	var sentBodies []string

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("expected application/json Content-Type, got %q", r.Header.Get("Content-Type"))
			}
			raw, _ := io.ReadAll(r.Body)
			sentBodies = append(sentBodies, string(raw))
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("1")),
			}, nil
		}),
	}

	events := []SlackAlertEvent{
		{
			Kind:         AlertKindFailure,
			TestID:       "tst_checkout",
			RunID:        "run_101",
			StepID:       "step_pay",
			ErrorCode:    "ASY-RUN-ASSERT_FAIL",
			Category:     "PRODUCT_BUG",
			Summary:      "API failed with Authorization: Bearer top_secret_jwt_token_123 and sk_live_SECRET999",
			ReproCommand: "assay run --headed tests/checkout.assay.json",
		},
		{
			Kind:       AlertKindQuarantine,
			TestID:     "tst_flaky",
			RunID:      "run_101",
			FlakeScore: 22.5,
			Summary:    "Exceeded quarantine threshold (>= 15%)",
		},
		{
			Kind:       AlertKindLeadApproval,
			TestID:     "tst_drift",
			RunID:      "run_101",
			ApprovalID: "run_101:tst_drift",
			Summary:    "Requires QA Lead approval",
		},
		// In-batch duplicate failure should be filtered out.
		{
			Kind:      AlertKindFailure,
			TestID:    "tst_checkout",
			RunID:     "run_101",
			StepID:    "step_pay",
			ErrorCode: "ASY-RUN-ASSERT_FAIL",
			Category:  "PRODUCT_BUG",
		},
	}

	res1 := DispatchTeamsAlerts(context.Background(), "https://teams.example.com/webhook/abc", events, "staging", dedupePath, httpClient)
	if !res1.Sent || res1.DispatchedCount != 3 || res1.DeduplicatedCount != 1 {
		t.Fatalf("unexpected first Teams dispatch result: %+v", res1)
	}
	if len(sentBodies) != 1 {
		t.Fatalf("expected 1 webhook POST, got %d", len(sentBodies))
	}

	body := sentBodies[0]
	if strings.Contains(body, "top_secret_jwt_token_123") || strings.Contains(body, "sk_live_SECRET999") {
		t.Fatalf("secret was not scrubbed from MS Teams card payload: %s", body)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("unmarshal Adaptive Card payload: %v", err)
	}
	if parsed["type"] != "message" {
		t.Fatalf("expected type=message, got %v", parsed["type"])
	}
	for _, want := range []string{
		"application/vnd.microsoft.card.adaptive",
		`"version":"1.4"`,
		"FAILURE",
		"QUARANTINE",
		"LEAD_APPROVAL",
		"22.5%",
		"assay run --headed tests/checkout.assay.json",
		"assay heal --apply-approved --approver lead run_101",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Teams Adaptive Card missing %q:\n%s", want, body)
		}
	}

	// Second immediate run with same alerts must be deduplicated cleanly (0 HTTP calls).
	res2 := DispatchTeamsAlerts(context.Background(), "https://teams.example.com/webhook/abc", events[:3], "staging", dedupePath, httpClient)
	if res2.Sent || res2.DispatchedCount != 0 || res2.DeduplicatedCount != 3 {
		t.Fatalf("expected full deduplication on repeat dispatch, got %+v", res2)
	}
	if len(sentBodies) != 1 {
		t.Fatalf("expected no second webhook POST, got %d", len(sentBodies))
	}
}

func TestDispatchTeamsAlertsNonFatalFailure(t *testing.T) {
	dedupePath := filepath.Join(t.TempDir(), "teams-fail-dedupe.json")
	httpClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(strings.NewReader("upstream error")),
			}, nil
		}),
	}

	res := DispatchTeamsAlerts(context.Background(), "https://teams.example.com/webhook/abc", []SlackAlertEvent{
		{Kind: AlertKindFailure, TestID: "tst_1", ErrorCode: "ASY-RUN-ASSERT_FAIL"},
	}, "ci", dedupePath, httpClient)
	if res.Sent || !strings.Contains(res.Warning, "HTTP 500") {
		t.Fatalf("expected non-fatal HTTP 500 warning without Sent=true, got %+v", res)
	}
}
