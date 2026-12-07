package integrations

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/runner"
)

func TestParseGitHubRemoteURL(t *testing.T) {
	tests := []struct {
		remote string
		want   string
	}{
		{"git@github.com:assay-qa/assay.git", "assay-qa/assay"},
		{"https://github.com/assay-qa/assay.git", "assay-qa/assay"},
		{"https://github.com/assay-qa/assay", "assay-qa/assay"},
		{"https://gitlab.com/org/repo.git", ""},
		{"", ""},
	}
	for _, tc := range tests {
		if got := ParseGitHubRemoteURL(tc.remote); got != tc.want {
			t.Fatalf("ParseGitHubRemoteURL(%q) = %q, want %q", tc.remote, got, tc.want)
		}
	}
}

func TestCollectEvidenceCropPaths(t *testing.T) {
	bundle := t.TempDir()
	stepDir := filepath.Join(bundle, "steps", "step_login")
	if err := os.MkdirAll(stepDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(stepDir, "screenshot-fail.png"), []byte("png"), 0o600)
	_ = os.WriteFile(filepath.Join(stepDir, "crop-target.png"), []byte("png"), 0o600)

	paths := CollectEvidenceCropPaths(bundle, "step_login")
	if len(paths) != 2 {
		t.Fatalf("expected 2 evidence crops, got %v", paths)
	}
	if paths[0] != "steps/step_login/crop-target.png" || paths[1] != "steps/step_login/screenshot-fail.png" {
		t.Fatalf("unexpected sorted paths: %v", paths)
	}
}

func TestGitHubCreateHealPRGatesAndFlow(t *testing.T) {
	baseDraft := func(patchType heal.PatchType, requiresLead bool, dryPassed bool, llmCalls int) heal.HealDraft {
		return heal.HealDraft{
			SchemaVersion: heal.SchemaVersionDraftV1,
			RunID:         "run-42",
			TestID:        "checkout-promo",
			SpecFile:      "tests/checkout.assay.json",
			FailingStepID: "step_apply_promo",
			UnifiedDiff:   "--- a/tests/checkout.assay.json\n+++ b/tests/checkout.assay.json\n@@ -1 +1 @@\n-old\n+new\n",
			Proposal: &heal.Proposal{
				PatchType:            patchType,
				RequiresLeadApproval: requiresLead,
				StepID:               "step_apply_promo",
				JSONPatchOps: []heal.JSONPatchOp{
					{Op: "replace", Path: "/steps/0/target/primary/value", Value: "apply-promo-v2"},
				},
				Rationale: "Updated promo button testid",
				CitedRef:  "dom#apply-promo-v2",
			},
			DryRun: &heal.DryRunResult{
				Passed:   dryPassed,
				ExitCode: map[bool]int{true: 0, false: 1}[dryPassed],
				LLMCalls: llmCalls,
				RunResult: runner.RunResult{
					TestID:      "checkout-promo",
					StepsPassed: 3,
					StepsTotal:  3,
				},
			},
		}
	}

	t.Run("analyst blocked on EXPECTATION_CHANGE with ASY-AUTH-LEAD_REQ before any HTTP call", func(t *testing.T) {
		httpCalls := 0
		client := NewGitHubPRClient(GitHubPRConfig{Token: "ghp_test", Repo: "assay-qa/assay"}, &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				httpCalls++
				return nil, nil
			}),
		})

		_, err := client.CreateHealPR(context.Background(), HealPRRequest{
			Draft:           baseDraft(heal.PatchExpectationChange, true, true, 0),
			PatchedSpecJSON: []byte(`{"testId":"checkout-promo"}`),
			RepoFilePath:    "tests/checkout.assay.json",
			ApproverRole:    heal.ApproverAnalyst,
			AuditReason:     "trying as analyst",
		})
		var appErr *heal.ApprovalError
		if !errors.As(err, &appErr) || appErr.Code != heal.ErrCodeLeadRequired {
			t.Fatalf("expected ApprovalError %s, got %v", heal.ErrCodeLeadRequired, err)
		}
		if httpCalls != 0 {
			t.Fatalf("expected 0 HTTP calls on RBAC rejection, got %d", httpCalls)
		}
	})

	t.Run("unverified or LLM-using dry-run blocked with ASY-HEAL-DRYRUN", func(t *testing.T) {
		httpCalls := 0
		client := NewGitHubPRClient(GitHubPRConfig{Token: "ghp_test", Repo: "assay-qa/assay"}, &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				httpCalls++
				return nil, nil
			}),
		})

		_, err := client.CreateHealPR(context.Background(), HealPRRequest{
			Draft:           baseDraft(heal.PatchLocatorUpdate, false, true, 1),
			PatchedSpecJSON: []byte(`{"testId":"checkout-promo"}`),
			RepoFilePath:    "tests/checkout.assay.json",
			ApproverRole:    heal.ApproverAnalyst,
		})
		var dryErr *heal.DryRunError
		if !errors.As(err, &dryErr) || dryErr.Code != heal.ErrCodeDryRunFailed {
			t.Fatalf("expected DryRunError %s, got %v", heal.ErrCodeDryRunFailed, err)
		}
		if httpCalls != 0 {
			t.Fatalf("expected 0 HTTP calls when dry-run failed, got %d", httpCalls)
		}
	})

	t.Run("analyst LOCATOR_UPDATE creates branch, commits patched spec, and opens PR", func(t *testing.T) {
		var calls []string
		var openedPRTitle, openedPRBody string
		var putContentB64 string
		patchedJSON := []byte(`{"schemaVersion":"assay.test.v1","testId":"checkout-promo"}`)

		client := NewGitHubPRClient(GitHubPRConfig{
			Token:      "ghp_secret_token",
			Repo:       "assay-qa/assay",
			BaseBranch: "main",
		}, &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer ghp_secret_token" {
					t.Fatalf("missing Bearer auth header")
				}
				calls = append(calls, r.Method+" "+r.URL.Path)
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/repos/assay-qa/assay/git/ref/heads/main":
					return jsonHTTPResponse(200, map[string]any{"object": map[string]string{"sha": "base_sha_123"}}), nil
				case r.Method == http.MethodPost && r.URL.Path == "/repos/assay-qa/assay/git/refs":
					return jsonHTTPResponse(201, map[string]any{"ref": "refs/heads/assay/heal-checkout-promo-run-42"}), nil
				case r.Method == http.MethodGet && r.URL.Path == "/repos/assay-qa/assay/contents/tests/checkout.assay.json":
					return jsonHTTPResponse(200, map[string]any{"sha": "blob_sha_old"}), nil
				case r.Method == http.MethodPut && r.URL.Path == "/repos/assay-qa/assay/contents/tests/checkout.assay.json":
					raw, _ := io.ReadAll(r.Body)
					var payload map[string]string
					_ = json.Unmarshal(raw, &payload)
					putContentB64 = payload["content"]
					return jsonHTTPResponse(200, map[string]any{"commit": map[string]string{"sha": "commit_sha_999"}}), nil
				case r.Method == http.MethodPost && r.URL.Path == "/repos/assay-qa/assay/pulls":
					raw, _ := io.ReadAll(r.Body)
					var payload map[string]string
					_ = json.Unmarshal(raw, &payload)
					openedPRTitle = payload["title"]
					openedPRBody = payload["body"]
					return jsonHTTPResponse(201, map[string]any{
						"number":   77,
						"html_url": "https://github.com/assay-qa/assay/pull/77",
					}), nil
				default:
					t.Fatalf("unexpected GitHub request: %s %s", r.Method, r.URL.String())
					return nil, nil
				}
			}),
		})

		res, err := client.CreateHealPR(context.Background(), HealPRRequest{
			Draft:                 baseDraft(heal.PatchLocatorUpdate, false, true, 0),
			PatchedSpecJSON:       patchedJSON,
			RepoFilePath:          "tests/checkout.assay.json",
			ApproverRole:          heal.ApproverAnalyst,
			AuditReason:           "Verified locator update",
			EvidenceArtifactPaths: []string{"steps/step_apply_promo/screenshot-fail.png"},
		})
		if err != nil {
			t.Fatalf("CreateHealPR failed: %v", err)
		}
		if !res.Created || res.PRNumber != 77 || res.PRURL != "https://github.com/assay-qa/assay/pull/77" {
			t.Fatalf("unexpected PR result: %+v", res)
		}
		if len(calls) != 5 {
			t.Fatalf("expected 5 GitHub REST calls, got %d: %v", len(calls), calls)
		}
		if putContentB64 != base64.StdEncoding.EncodeToString(patchedJSON) {
			t.Fatalf("committed base64 mismatch: %q", putContentB64)
		}
		if !strings.Contains(openedPRTitle, "checkout-promo") {
			t.Fatalf("unexpected PR title: %q", openedPRTitle)
		}
		for _, wantSection := range []string{
			"$0-LLM Dry-Run Replay Proof",
			"RFC 6902 JSON Patch",
			"Unified Diff",
			"steps/step_apply_promo/screenshot-fail.png",
			"Verified locator update",
		} {
			if !strings.Contains(openedPRBody, wantSection) {
				t.Fatalf("PR body missing %q:\n%s", wantSection, openedPRBody)
			}
		}
	})

	t.Run("lead succeeds on EXPECTATION_CHANGE in dry-run preview with 0 HTTP calls", func(t *testing.T) {
		httpCalls := 0
		client := NewGitHubPRClient(GitHubPRConfig{Repo: "assay-qa/assay"}, &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				httpCalls++
				return nil, nil
			}),
		})
		res, err := client.CreateHealPR(context.Background(), HealPRRequest{
			Draft:           baseDraft(heal.PatchExpectationChange, true, true, 0),
			PatchedSpecJSON: []byte(`{"testId":"checkout-promo"}`),
			RepoFilePath:    "tests/checkout.assay.json",
			ApproverRole:    heal.ApproverLead,
			AuditReason:     "Lead approved new promo copy",
			DryRun:          true,
		})
		if err != nil {
			t.Fatalf("CreateHealPR DryRun failed: %v", err)
		}
		if res.Created || !res.DryRun || httpCalls != 0 {
			t.Fatalf("expected DryRun preview without HTTP calls, got res=%+v calls=%d", res, httpCalls)
		}
	})
}
