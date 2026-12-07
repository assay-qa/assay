package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/cloud"
	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
)

func TestStudio4RoleRBACAuditLogLeadEscalationAndReleaseSignOff(t *testing.T) {
	workDir := t.TempDir()
	specDir := filepath.Join(workDir, "tests")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatalf("mkdir tests: %v", err)
	}
	specPath := filepath.Join(specDir, "price.assay.json")
	sp := spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "t_price",
		Title:     "Price Check",
		Driver:    "web",
		Metadata:  &spec.Metadata{ACRefs: []string{"PAY-9#AC-1"}},
		Steps: []spec.Step{
			{
				ID:           "step_1",
				Order:        1,
				Intent:       "Verify total",
				DriverTarget: "web",
				Action:       "click",
				Target:       &spec.Target{Primary: spec.Locator{By: "testid", Value: "checkout-btn"}},
				Assertions:   []spec.Assertion{{ID: "a1", Mode: "hard", Kind: "text_equals", Expected: "$19.00", Target: &spec.Target{Primary: spec.Locator{By: "testid", Value: "total"}}}},
			},
		},
	}
	rawSpec, _ := json.MarshalIndent(sp, "", "  ")
	if err := os.WriteFile(specPath, rawSpec, 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	acFile := filepath.Join(workDir, "acs.json")
	_ = os.WriteFile(acFile, []byte(`[{"acId":"PAY-9#AC-1","text":"Total renders $19.00","status":"COVERED_PASSING"}]`), 0o644)

	identity := cloud.NewIdentityManager([]byte("studio-rbac-jwt-signing-key-32byte"), nil, time.Now)
	auditSink := cloud.NewMemoryAuditSink()

	srv, err := NewServer(Config{
		WorkDir:          workDir,
		DefaultACFile:    "acs.json",
		IdentityManager:  identity,
		AuditSink:        auditSink,
		StrictCompliance: true,
		RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
			return &stubStudioRunner{fn: func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
				return runner.RunResult{
					RunID:      "dry_run_ok",
					TestID:     sp.ID,
					SpecFile:   cfg.SpecFile,
					FinalState: runner.StatePassRecord,
					Passed:     true,
					LLMCalls:   0,
				}, nil
			}}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Shutdown(context.Background())

	srv.RegisterRun(&RunRecord{
		RunID:  "run_1",
		TestID: "t_price",
		Result: runner.RunResult{RunID: "run_1", TestID: "t_price", FinalState: runner.StatePassRecord, Passed: true},
	})
	srv.RegisterApproval(&ApprovalItem{
		ID:     "apr_studio_exp",
		RunID:  "run_1",
		TestID: "t_price",
		Draft: heal.HealDraft{
			SchemaVersion: heal.SchemaVersionDraftV1,
			RunID:         "run_1",
			TestID:        "t_price",
			SpecFile:      specPath,
			Status:        heal.StatusDraft,
			Proposal: &heal.Proposal{
				PatchType:            heal.PatchExpectationChange,
				RequiresLeadApproval: true,
				StepID:               "step_1",
				JSONPatchOps:         []heal.JSONPatchOp{{Op: "replace", Path: "/steps/0/assertions/0/expected", Value: "$24.00"}},
				Rationale:            "Price updated",
				CitedRef:             "@e2",
			},
		},
	})

	viewerTok, _ := identity.IssueScopedToken("local", cloud.ScopedTokenRequest{Actor: "pm.viewer", Role: cloud.RoleViewer})
	authorTok, _ := identity.IssueScopedToken("local", cloud.ScopedTokenRequest{Actor: "qa.author", Role: cloud.RoleAuthor})
	leadTok, _ := identity.IssueScopedToken("local", cloud.ScopedTokenRequest{Actor: "qa.lead", Role: cloud.RoleLead})

	client := &http.Client{Timeout: 5 * time.Second}
	doStudio := func(tok, method, path, body string) (*http.Response, string) {
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, srv.URL()+path, rdr)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", srv.URL())
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(raw)
	}

	// 1. Viewer can read runs/approvals, strictly blocked (403 ASY-CLOUD-FORBIDDEN) on mutations & audit log.
	if resp, _ := doStudio(viewerTok.Token, http.MethodGet, "/api/v1/runs", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("viewer GET /runs expected 200, got %d", resp.StatusCode)
	}
	if resp, body := doStudio(viewerTok.Token, http.MethodPost, "/api/v1/runs", `{"specPath":"tests/price.assay.json"}`); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, cloud.ErrCodeForbidden) {
		t.Fatalf("viewer POST /runs expected 403 ASY-CLOUD-FORBIDDEN, got %d: %s", resp.StatusCode, body)
	}
	if resp, _ := doStudio(viewerTok.Token, http.MethodGet, "/api/v1/audit/events", ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer GET /audit/events expected 403, got %d", resp.StatusCode)
	}

	// 2. Author attempts to approve EXPECTATION_CHANGE even spoofing role=lead -> 403 ASY-AUTH-LEAD_REQ!
	if resp, body := doStudio(authorTok.Token, http.MethodPost, "/api/v1/approvals/apr_studio_exp/decide", `{"decision":"APPROVE","role":"lead"}`); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, heal.ErrCodeLeadRequired) {
		t.Fatalf("author approving EXPECTATION_CHANGE with spoofed role=lead expected 403 ASY-AUTH-LEAD_REQ, got %d: %s", resp.StatusCode, body)
	}

	// Author escalates to Lead queue.
	if resp, body := doStudio(authorTok.Token, http.MethodPost, "/api/v1/approvals/apr_studio_exp/escalate", `{"reason":"please review"}`); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"escalated":true`) {
		t.Fatalf("author escalate expected 200, got %d: %s", resp.StatusCode, body)
	}

	// Author cannot export Release Sign-Off (Lead+ required).
	if resp, _ := doStudio(authorTok.Token, http.MethodPost, "/api/v1/release-signoff", `{"releaseTag":"v0.1.0","buildSha":"abc123"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("author POST /release-signoff expected 403, got %d", resp.StatusCode)
	}

	// 3. Lead approves EXPECTATION_CHANGE and exports Release Sign-Off (JSON + PDF) and verifies audit chain!
	if resp, body := doStudio(leadTok.Token, http.MethodPost, "/api/v1/approvals/apr_studio_exp/decide", `{"decision":"APPROVE","role":"lead","comment":"approved price bump"}`); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"applied":true`) {
		t.Fatalf("lead approve expected 200 applied, got %d: %s", resp.StatusCode, body)
	}
	respSign, bodySign := doStudio(leadTok.Token, http.MethodPost, "/api/v1/release-signoff", `{"releaseTag":"v0.1.0","buildSha":"sha999"}`)
	if respSign.StatusCode != http.StatusOK {
		t.Fatalf("lead signoff JSON expected 200, got %d: %s", respSign.StatusCode, bodySign)
	}
	var pack cloud.ReleaseSignOffPack
	_ = json.Unmarshal([]byte(bodySign), &pack)
	if valid, vErr := cloud.VerifyReleaseSignOffPack(pack); !valid || vErr != nil {
		t.Fatalf("Studio signoff Ed25519 verify failed: valid=%t err=%v", valid, vErr)
	}
	respPDF, bodyPDF := doStudio(leadTok.Token, http.MethodPost, "/api/v1/release-signoff?format=pdf", `{"releaseTag":"v0.1.0","buildSha":"sha999"}`)
	if respPDF.StatusCode != http.StatusOK || !strings.HasPrefix(bodyPDF, "%PDF-1.4") {
		t.Fatalf("Studio signoff PDF expected %%PDF-1.4, got %d", respPDF.StatusCode)
	}
	_, bodyVer := doStudio(leadTok.Token, http.MethodGet, "/api/v1/audit/verify", "")
	if !strings.Contains(bodyVer, `"valid":true`) {
		t.Fatalf("expected valid Studio audit hash chain, got %s", bodyVer)
	}
	_ = bytes.Buffer{}
	_ = httptest.NewRecorder()
}
