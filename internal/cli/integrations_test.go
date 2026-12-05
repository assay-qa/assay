package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/runner"
)

func writeFailedCLIBundle(t *testing.T, baseDir, runID, testID, specPath string) string {
	t.Helper()
	bDir := filepath.Join(baseDir, runID, testID)
	if err := os.MkdirAll(filepath.Join(bDir, "steps", "step_2"), 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	man := &evidence.Manifest{
		SchemaVersion:    evidence.SchemaVersionV1,
		RunID:            runID,
		TestID:           testID,
		ScrubbedHARPath:  "network.scrubbed.har",
		RedactionSummary: evidence.RedactionSummary{RedactionVerified: true},
		StepOffsets:      []evidence.StepOffset{{StepID: "step_2", VideoOffsetMS: 100}},
	}
	if err := evidence.SaveManifest(filepath.Join(bDir, "evidence.manifest.json"), man); err != nil {
		t.Fatalf("SaveManifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bDir, "network.scrubbed.har"), []byte(`{"log":{"entries":[{"request":{"method":"POST","url":"https://staging.example.com/api/promo"},"response":{"status":500}}]}}`), 0o600); err != nil {
		t.Fatalf("write HAR: %v", err)
	}
	if err := saveRunBundleMeta(bDir, RunBundleMeta{
		RunID:         runID,
		TestID:        testID,
		SpecFile:      specPath,
		BaseURL:       "https://staging.example.com",
		ErrorCode:     "ASY-ASSERT-FAIL",
		Error:         "promo API returned HTTP 500",
		FailingStepID: "step_2",
	}); err != nil {
		t.Fatalf("saveRunBundleMeta: %v", err)
	}
	return bDir
}

func TestBugCLIDryRunAndJiraCreate(t *testing.T) {
	tmpDir := t.TempDir()
	evBase := filepath.Join(tmpDir, "evidence")
	writeFailedCLIBundle(t, evBase, "run_bug_cli", "tst_promo_cli", "examples/web-checkout-promo.assay.json")

	// 1. Dry-run preview works offline without tracker creds.
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{
		"bug", "--provider", "jira", "--evidence-dir", evBase, "--dry-run", "--json", "run_bug_cli",
	}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected exit 0 on dry-run bug, got %d (stderr=%s)", code, errBuf.String())
	}
	var dryRes integrations.BugFilingResult
	if err := json.Unmarshal(out.Bytes(), &dryRes); err != nil {
		t.Fatalf("decode bug JSON: %v", err)
	}
	if !dryRes.DryRun || dryRes.Created || !strings.Contains(dryRes.Draft.ReproCommand, "--step step_2") {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}

	// 2. Live Jira creation via mocked BugHTTPClient.
	t.Setenv("ASSAY_JIRA_URL", "https://jira.example.test")
	t.Setenv("ASSAY_JIRA_TOKEN", "jira-secret")
	t.Setenv("ASSAY_JIRA_PROJECT", "PAY")

	bugClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusCreated,
				Body:       io.NopCloser(strings.NewReader(`{"id":"101","key":"PAY-777"}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	out.Reset()
	errBuf.Reset()
	code = ExecuteWithDeps([]string{
		"bug", "--evidence-dir", evBase, "--json", "run_bug_cli",
	}, &out, &errBuf, Dependencies{BugHTTPClient: bugClient})
	if code != ExitOK {
		t.Fatalf("expected exit 0 on Jira bug creation, got %d (stderr=%s)", code, errBuf.String())
	}
	var liveRes integrations.BugFilingResult
	if err := json.Unmarshal(out.Bytes(), &liveRes); err != nil {
		t.Fatalf("decode live bug JSON: %v", err)
	}
	if !liveRes.Created || liveRes.IssueKey != "PAY-777" {
		t.Fatalf("expected PAY-777 created, got %+v", liveRes)
	}
}

func TestCoverageCLIPushDegradesGracefullyOnTrackerOutage(t *testing.T) {
	tmpDir := t.TempDir()
	acFile := filepath.Join(tmpDir, "ac.md")
	_ = os.WriteFile(acFile, []byte("- PAY-142#AC-1: Apply valid promo updates cart total\n"), 0o600)

	t.Setenv("ASSAY_JIRA_URL", "https://jira.example.test")
	t.Setenv("ASSAY_JIRA_TOKEN", "tok")

	downClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Body:       io.NopCloser(strings.NewReader("service unavailable")),
				Header:     make(http.Header),
			}, nil
		}),
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{
		"coverage",
		"--ac-file", acFile,
		"--dir", tmpDir,
		"--push",
		"--push-provider", "jira",
		"--json",
	}, &out, &errBuf, Dependencies{BugHTTPClient: downClient})
	if code != ExitOK {
		t.Fatalf("expected non-fatal exit 0 despite tracker 503 outage, got %d (stderr=%s)", code, errBuf.String())
	}
	var decoded struct {
		coverage.Matrix
		PushReport integrations.CoveragePushReport `json:"pushReport"`
	}
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode coverage --push JSON: %v", err)
	}
	if decoded.PushReport.Failed != 1 || len(decoded.Warnings) == 0 {
		t.Fatalf("expected 1 non-fatal push failure warning, got %+v", decoded)
	}
}

func TestRunCLISlackAlertsDispatchAndDedupe(t *testing.T) {
	tmpDir := t.TempDir()
	specPath := writeValidSpecFixture(t, tmpDir, "fail.assay.json", "tst_slack_fail", []string{"CHK-1#AC-1"})
	dedupePath := filepath.Join(tmpDir, ".assay", "slack-dedupe.json")

	var webhookCalls int
	slackClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			webhookCalls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
		}),
	}

	deps := Dependencies{
		SlackHTTPClient: slackClient,
		RunnerFactory: func(RunConfig) (runner.Runner, error) {
			return &stubRunner{res: runner.RunResult{
				RunID:      "r_slack_1",
				TestID:     "tst_slack_fail",
				FinalState: runner.StateFailRecord,
				Passed:     false,
				ErrorCode:  "ASY-ASSERT-FAIL",
				Error:      "expected total $19.20, got $24.00",
				Steps:      []runner.StepResult{{StepID: "s2", Order: 2, Passed: false}},
			}}, nil
		},
	}

	// First failing run dispatches 1 Slack webhook.
	var out1, err1 bytes.Buffer
	code1 := ExecuteWithDeps([]string{
		"run", "--triage", "--slack-webhook", "https://hooks.slack.test/T/B/X", "--slack-dedupe-store", dedupePath, "--json", specPath,
	}, &out1, &err1, deps)
	if code1 != ExitTestFail || webhookCalls != 1 {
		t.Fatalf("expected exit 1 and 1 webhook call, got code=%d calls=%d", code1, webhookCalls)
	}

	// Immediate repeat failure deduplicates without posting again.
	var out2, err2 bytes.Buffer
	code2 := ExecuteWithDeps([]string{
		"run", "--triage", "--slack-webhook", "https://hooks.slack.test/T/B/X", "--slack-dedupe-store", dedupePath, "--json", specPath,
	}, &out2, &err2, deps)
	if code2 != ExitTestFail || webhookCalls != 1 {
		t.Fatalf("expected deduplication on repeat failure (webhookCalls=1), got code=%d calls=%d", code2, webhookCalls)
	}
}
