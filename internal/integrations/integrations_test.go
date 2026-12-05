package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/triage"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, payload any) *http.Response {
	raw, _ := json.Marshal(payload)
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(bytes.NewReader(raw)),
		Header:     make(http.Header),
	}
}

func TestBugFilingJiraLinearDryRunRedactionAndSecretScrubbing(t *testing.T) {
	sampleReq := BugFilingRequest{
		RunID:         "run_500",
		TestID:        "tst_checkout_promo",
		SpecFile:      "tests/checkout.assay.json",
		BaseURL:       "https://staging.example.com",
		FailingStepID: "step_3",
		ErrorCode:     "ASY-ASSERT-FAIL",
		ErrorMessage:  "Authorization: Bearer top_secret_jwt_token_123 returned HTTP 500 with sk_live_SECRET999",
		Triage: &triage.Report{
			Category:              triage.CategoryProductBug,
			Confidence:            0.96,
			Summary:               "Backend promo endpoint leaked Bearer secret_abc_99 and crashed",
			CitedEvidenceIDs:      []string{"har_req#0", "console#0"},
			IsExpectationBroken:   true,
			RecommendedNextAction: "Fix promo validation handler",
		},
		Bundle: &triage.BundleContext{
			RunID:  "run_500",
			TestID: "tst_checkout_promo",
			FailedOrKeyRequests: []triage.KeyRequest{
				{ID: "har_req#0", Method: "POST", URL: "https://staging.example.com/api/promo?token=RAWSECRET42", Status: 500},
			},
			ConsoleErrors: []triage.IndexedConsoleError{
				{ID: "console#0", Text: "Fetch failed with Bearer another_raw_token"},
			},
		},
	}

	t.Run("dry_run_makes_zero_http_calls_and_scrubs_secrets", func(t *testing.T) {
		httpCalled := false
		client := &http.Client{
			Transport: rtFunc(func(*http.Request) (*http.Response, error) {
				httpCalled = true
				return jsonResponse(200, map[string]any{}), nil
			}),
		}

		req := sampleReq
		req.Provider = ProviderJira
		req.DryRun = true
		res, err := FileBug(context.Background(), req, TrackerConfig{JiraProject: "PAY"}, client)
		if err != nil {
			t.Fatalf("dry-run FileBug failed: %v", err)
		}
		if httpCalled || !res.DryRun || res.Created {
			t.Fatalf("expected dry-run with zero HTTP calls, got called=%v res=%+v", httpCalled, res)
		}
		for _, leak := range []string{"top_secret_jwt_token_123", "sk_live_SECRET999", "secret_abc_99", "RAWSECRET42", "another_raw_token"} {
			if strings.Contains(res.Draft.MarkdownBody, leak) || strings.Contains(res.Draft.Title, leak) {
				t.Fatalf("bug draft leaked unredacted secret %q:\n%s", leak, res.Draft.MarkdownBody)
			}
		}
		if !strings.Contains(res.Draft.ReproCommand, "assay run tests/checkout.assay.json --base-url https://staging.example.com --step step_3") {
			t.Fatalf("unexpected repro command: %q", res.Draft.ReproCommand)
		}
	})

	t.Run("jira_rest_v3_issue_creation", func(t *testing.T) {
		var seenURL, seenAuth string
		var seenPayload map[string]any
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				seenURL = r.URL.String()
				seenAuth = r.Header.Get("Authorization")
				_ = json.NewDecoder(r.Body).Decode(&seenPayload)
				return jsonResponse(201, map[string]any{"id": "10042", "key": "PAY-501"}), nil
			}),
		}

		cfg := TrackerConfig{
			JiraURL:       "https://jira.example.test",
			JiraEmail:     "qa@example.test",
			JiraToken:     "jira-tok",
			JiraProject:   "PAY",
			JiraIssueType: "Bug",
		}
		res, err := FileBug(context.Background(), sampleReq, cfg, client)
		if err != nil {
			t.Fatalf("FileBug Jira failed: %v", err)
		}
		if !res.Created || res.IssueKey != "PAY-501" || res.IssueURL != "https://jira.example.test/browse/PAY-501" {
			t.Fatalf("unexpected Jira result: %+v", res)
		}
		if seenURL != "https://jira.example.test/rest/api/3/issue" || !strings.HasPrefix(seenAuth, "Basic ") {
			t.Fatalf("unexpected Jira endpoint/auth: url=%s auth=%s", seenURL, seenAuth)
		}
		fields := seenPayload["fields"].(map[string]any)
		desc := fields["description"].(map[string]any)
		if desc["type"] != "doc" || fields["project"].(map[string]any)["key"] != "PAY" {
			t.Fatalf("expected Jira ADF doc payload, got %+v", fields)
		}
	})

	t.Run("linear_graphql_issue_creation", func(t *testing.T) {
		var seenURL, seenAuth string
		var seenBody map[string]any
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				seenURL = r.URL.String()
				seenAuth = r.Header.Get("Authorization")
				_ = json.NewDecoder(r.Body).Decode(&seenBody)
				return jsonResponse(200, map[string]any{
					"data": map[string]any{
						"issueCreate": map[string]any{
							"success": true,
							"issue": map[string]any{
								"id":         "lin-uuid-1",
								"identifier": "PAY-909",
								"url":        "https://linear.app/assay/issue/PAY-909",
							},
						},
					},
				}), nil
			}),
		}

		req := sampleReq
		req.Provider = ProviderLinear
		cfg := TrackerConfig{
			LinearURL:    "https://linear.example.test/graphql",
			LinearAPIKey: "lin_api_key",
			LinearTeamID: "team-pay",
		}
		res, err := FileBug(context.Background(), req, cfg, client)
		if err != nil {
			t.Fatalf("FileBug Linear failed: %v", err)
		}
		if !res.Created || res.IssueKey != "PAY-909" || res.IssueURL != "https://linear.app/assay/issue/PAY-909" {
			t.Fatalf("unexpected Linear result: %+v", res)
		}
		if seenURL != "https://linear.example.test/graphql" || seenAuth != "lin_api_key" {
			t.Fatalf("unexpected Linear URL/auth: url=%s auth=%s", seenURL, seenAuth)
		}
		queryStr, _ := seenBody["query"].(string)
		if !strings.Contains(queryStr, "issueCreate") {
			t.Fatalf("expected issueCreate mutation, got %q", queryStr)
		}
	})

	t.Run("refuses_unredacted_manifest_bundle", func(t *testing.T) {
		bDir := t.TempDir()
		err := evidence.SaveManifest(filepath.Join(bDir, "evidence.manifest.json"), &evidence.Manifest{
			SchemaVersion:    evidence.SchemaVersionV1,
			RunID:            "run_unredacted",
			TestID:           "tst_unredacted",
			RedactionSummary: evidence.RedactionSummary{RedactionVerified: false},
			StepOffsets:      []evidence.StepOffset{},
		})
		if err != nil {
			t.Fatalf("SaveManifest: %v", err)
		}
		_, fErr := FileBug(context.Background(), BugFilingRequest{
			Provider:  ProviderJira,
			BundleDir: bDir,
			DryRun:    true,
		}, TrackerConfig{JiraProject: "PAY"}, nil)
		var cErr *ConfigError
		if !errors.As(fErr, &cErr) || cErr.Code != ErrCodeUnredacted {
			t.Fatalf("expected %s for unredacted bundle, got %v", ErrCodeUnredacted, fErr)
		}
	})
}

func TestCoveragePushIdempotentJiraLinearAndGracefulOutage(t *testing.T) {
	matrix := coverage.Matrix{
		Summary: coverage.Summary{TotalACs: 1, CoveredPassing: 1, CoveragePct: 100.0},
		Entries: []coverage.Entry{
			{
				ACID:          "PAY-142#AC-1",
				StoryID:       "PAY-142",
				Text:          "Apply promo updates total",
				Status:        coverage.StatusCoveredPassing,
				LastRunStatus: "PASS",
				LinkedTests:   []coverage.LinkedTest{{TestID: "tst_promo"}},
			},
		},
	}

	t.Run("jira_create_then_idempotent_update", func(t *testing.T) {
		hasExisting := false
		var methods []string
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				methods = append(methods, r.Method+" "+r.URL.Path)
				if r.Method == http.MethodGet {
					if !hasExisting {
						return jsonResponse(200, map[string]any{"comments": []any{}}), nil
					}
					return jsonResponse(200, map[string]any{
						"comments": []any{
							map[string]any{"id": "c_101", "body": map[string]any{"text": JiraCoverageMarker + " prev"}},
						},
					}), nil
				}
				if r.Method == http.MethodPost {
					hasExisting = true
					return jsonResponse(201, map[string]any{"id": "c_101"}), nil
				}
				return jsonResponse(200, map[string]any{"id": "c_101"}), nil
			}),
		}

		cfg := TrackerConfig{JiraURL: "https://jira.example.test", JiraToken: "tok"}
		rep1 := PushCoverageToTracker(context.Background(), matrix, ProviderJira, cfg, client)
		rep2 := PushCoverageToTracker(context.Background(), matrix, ProviderJira, cfg, client)
		if rep1.Pushed != 1 || rep1.Updated != 0 || rep2.Pushed != 0 || rep2.Updated != 1 {
			t.Fatalf("expected create then update, got rep1=%+v rep2=%+v", rep1, rep2)
		}
		if len(methods) != 4 || methods[1] != "POST /rest/api/3/issue/PAY-142/comment" || methods[3] != "PUT /rest/api/3/issue/PAY-142/comment/c_101" {
			t.Fatalf("unexpected Jira HTTP sequence: %v", methods)
		}
	})

	t.Run("linear_create_then_update_and_outage_degradation", func(t *testing.T) {
		hasComment := false
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				q, _ := body["query"].(string)
				switch {
				case strings.Contains(q, "AssayCoverageLookup"):
					var nodes []any
					if hasComment {
						nodes = []any{map[string]any{"id": "lc_9", "body": LinearCoverageMarker + " old"}}
					}
					return jsonResponse(200, map[string]any{
						"data": map[string]any{"issue": map[string]any{"id": "uuid-pay", "comments": map[string]any{"nodes": nodes}}},
					}), nil
				case strings.Contains(q, "AssayCoverageCreate"):
					hasComment = true
					return jsonResponse(200, map[string]any{
						"data": map[string]any{"commentCreate": map[string]any{"success": true, "comment": map[string]any{"id": "lc_9"}}},
					}), nil
				default:
					return jsonResponse(200, map[string]any{
						"data": map[string]any{"commentUpdate": map[string]any{"success": true, "comment": map[string]any{"id": "lc_9"}}},
					}), nil
				}
			}),
		}
		cfg := TrackerConfig{LinearURL: "https://linear.example.test/graphql", LinearAPIKey: "lin-key"}
		r1 := PushCoverageToTracker(context.Background(), matrix, ProviderLinear, cfg, client)
		r2 := PushCoverageToTracker(context.Background(), matrix, ProviderLinear, cfg, client)
		if r1.Pushed != 1 || r2.Updated != 1 {
			t.Fatalf("expected Linear create then update, got r1=%+v r2=%+v", r1, r2)
		}

		// Outage: HTTP 503 records non-fatal warning and Failed=1 without panicking/blocking.
		downClient := &http.Client{
			Transport: rtFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(503, map[string]any{"error": "unavailable"}), nil
			}),
		}
		downRep := PushCoverageToTracker(context.Background(), matrix, ProviderLinear, cfg, downClient)
		if downRep.Failed != 1 || len(downRep.Warnings) == 0 {
			t.Fatalf("expected graceful non-fatal warning on 503 outage, got %+v", downRep)
		}
	})
}

func TestSlackBlockKitFormattingDeduplicationAndNonFatalOutage(t *testing.T) {
	dedupePath := filepath.Join(t.TempDir(), "slack-dedupe.json")
	events := []SlackAlertEvent{
		{
			Kind:         AlertKindFailure,
			TestID:       "tst_checkout",
			RunID:        "run_1",
			StepID:       "step_2",
			ErrorCode:    "ASY-ASSERT-FAIL",
			Category:     "PRODUCT_BUG",
			Summary:      "API failed with Authorization Bearer very_secret_tok",
			Env:          "staging",
			ReproCommand: "assay run tests/checkout.assay.json --step step_2",
		},
		// In-batch duplicate failure signature (different runId, same test/step/code/category) must dedupe.
		{
			Kind:      AlertKindFailure,
			TestID:    "tst_checkout",
			RunID:     "run_2",
			StepID:    "step_2",
			ErrorCode: "ASY-ASSERT-FAIL",
			Category:  "PRODUCT_BUG",
			Summary:   "Duplicate retry alert",
		},
		{
			Kind:       AlertKindQuarantine,
			TestID:     "tst_flaky",
			FlakeScore: 45.0,
			Summary:    "Test crossed quarantine threshold",
		},
		{
			Kind:       AlertKindLeadApproval,
			TestID:     "tst_heal",
			StepID:     "step_3",
			Category:   "EXPECTATION_CHANGE",
			Summary:    "Lead approval required",
			ApprovalID: "run_1/tst_heal",
		},
	}

	var sentCount int
	var lastPayloadBytes []byte
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			sentCount++
			lastPayloadBytes, _ = io.ReadAll(r.Body)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
		}),
	}

	res1 := DispatchSlackAlerts(context.Background(), "https://hooks.slack.test/services/T/B/X", events, "staging", dedupePath, client)
	if !res1.Sent || res1.DispatchedCount != 3 || res1.DeduplicatedCount != 1 {
		t.Fatalf("expected 3 unique events sent & 1 deduped, got %+v", res1)
	}
	if strings.Contains(string(lastPayloadBytes), "very_secret_tok") {
		t.Fatalf("Slack Block Kit payload leaked secret token: %s", string(lastPayloadBytes))
	}
	if !strings.Contains(string(lastPayloadBytes), `"blocks"`) || !strings.Contains(string(lastPayloadBytes), "[QUARANTINE]") || !strings.Contains(string(lastPayloadBytes), "[LEAD_APPROVAL]") {
		t.Fatalf("expected Block Kit cards for failure/quarantine/approval, got %s", string(lastPayloadBytes))
	}

	// Second dispatch of same events across a subsequent run must deduplicate 100% cleanly without HTTP POST.
	res2 := DispatchSlackAlerts(context.Background(), "https://hooks.slack.test/services/T/B/X", events, "staging", dedupePath, client)
	if res2.Sent || res2.DispatchedCount != 0 || sentCount != 1 {
		t.Fatalf("expected cross-run deduplication (total HTTP calls=1), got res2=%+v sentCount=%d", res2, sentCount)
	}

	// Non-fatal HTTP 500 should return a Warning and NOT record signatures as sent.
	freshDedupe := filepath.Join(t.TempDir(), "fresh-dedupe.json")
	failClient := &http.Client{
		Transport: rtFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("err")), Header: make(http.Header)}, nil
		}),
	}
	resErr := DispatchSlackAlerts(context.Background(), "https://hooks.slack.test/services/T/B/X", events[:1], "staging", freshDedupe, failClient)
	if resErr.Sent || resErr.Warning == "" {
		t.Fatalf("expected non-fatal Warning on HTTP 500, got %+v", resErr)
	}
	if _, statErr := os.Stat(freshDedupe); !os.IsNotExist(statErr) {
		t.Fatalf("expected failed Slack delivery not to persist sent signatures")
	}
	_ = time.Second
}
