package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/heal"
)

func doCloudReq(t *testing.T, h http.Handler, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "http://control.assay.local"+path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPostgresMigrationsCoverSRSSchemaEntities(t *testing.T) {
	files, err := MigrationFiles()
	if err != nil || len(files) == 0 {
		t.Fatalf("MigrationFiles failed: %v (%v)", files, err)
	}
	sqlText, err := MigrationSQL(files[0])
	if err != nil {
		t.Fatalf("MigrationSQL failed: %v", err)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS suites",
		"CREATE TABLE IF NOT EXISTS tests",
		"CREATE TABLE IF NOT EXISTS runs",
		"CREATE TABLE IF NOT EXISTS evidence_bundles",
		"CREATE TABLE IF NOT EXISTS flake_records",
		"CREATE TABLE IF NOT EXISTS approvals",
		"CREATE TABLE IF NOT EXISTS acceptance_criteria",
		"CREATE TABLE IF NOT EXISTS model_invocations",
		"CHECK (redaction_verified = TRUE)",
		"tenant_id TEXT NOT NULL",
	} {
		if !strings.Contains(sqlText, want) {
			t.Fatalf("migration %s missing %q", files[0], want)
		}
	}

	var foundGov bool
	for _, f := range files {
		if f == "003_enterprise_governance.sql" {
			foundGov = true
			govSQL, gErr := MigrationSQL(f)
			if gErr != nil {
				t.Fatalf("MigrationSQL(%s): %v", f, gErr)
			}
			for _, want := range []string{
				"CREATE TABLE IF NOT EXISTS sso_providers",
				"CREATE TABLE IF NOT EXISTS scim_users",
				"CREATE TABLE IF NOT EXISTS scim_groups",
				"CREATE TABLE IF NOT EXISTS audit_log",
				"trg_audit_log_immutable",
				"CREATE TABLE IF NOT EXISTS release_signoffs",
			} {
				if !strings.Contains(govSQL, want) {
					t.Fatalf("migration %s missing %q", f, want)
				}
			}
		}
	}
	if !foundGov {
		t.Fatalf("expected 003_enterprise_governance.sql in MigrationFiles(), got %v", files)
	}
}

func TestCloudControlPlaneMultiTenantIsolationAndApprovalGate(t *testing.T) {
	srv, err := NewServer(ServerConfig{
		TenantTokens: map[string]TenantIdentity{
			"tok-alpha-analyst": {TenantID: "tenant-alpha", Role: "analyst", Actor: "alice"},
			"tok-alpha-lead":    {TenantID: "tenant-alpha", Role: "lead", Actor: "leo"},
			"tok-beta-lead":     {TenantID: "tenant-beta", Role: "lead", Actor: "bob"},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// Unauthorized request returns 401 ASY-CLOUD-AUTH.
	if rec := doCloudReq(t, h, "", http.MethodGet, "/api/v1/runs", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Bearer token, got %d", rec.Code)
	}

	// Tenant Alpha records suite, test, AC, run (spoofed tenantId="tenant-beta" must be overridden by token identity), and model invocation.
	if rec := doCloudReq(t, h, "tok-alpha-lead", http.MethodPost, "/api/v1/suites", map[string]any{
		"tenantId": "tenant-beta",
		"suiteId":  "suite-core",
		"name":     "Core Checkout",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create suite expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doCloudReq(t, h, "tok-alpha-lead", http.MethodPost, "/api/v1/tests", map[string]any{
		"testId":  "tst_alpha_1",
		"suiteId": "suite-core",
		"title":   "Checkout Promo",
		"acRefs":  []string{"AC-1"},
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create test expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doCloudReq(t, h, "tok-alpha-lead", http.MethodPost, "/api/v1/acceptance-criteria", map[string]any{
		"acId":          "AC-1",
		"suiteId":       "suite-core",
		"title":         "Apply 20% promo code",
		"status":        "COVERED_PASSING",
		"linkedTestIds": []string{"tst_alpha_1"},
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create AC expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	for i := 1; i <= 3; i++ {
		rec := doCloudReq(t, h, "tok-alpha-analyst", http.MethodPost, "/api/v1/runs", RunRecord{
			RunID:       fmt.Sprintf("run_a_%d", i),
			TestID:      "tst_alpha_1",
			FinalState:  "PASS_RECORD",
			Passed:      true,
			FlakyPass:   true,
			RetriesUsed: 1,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("record run %d expected 201, got %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doCloudReq(t, h, "tok-alpha-analyst", http.MethodPost, "/api/v1/model-invocations", ModelInvocationRecord{
		InvocationID: "inv_1",
		RunID:        "run_a_1",
		RoleID:       "ROLE-05",
		Provider:     "bedrock",
		Model:        "anthropic.claude-sonnet",
		TokensIn:     420,
		TokensOut:    95,
		CostUSD:      0.0021,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("record model invocation expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Tenant Alpha verifies flake quarantine via /api/v1/flakes.
	flakesAlpha := doCloudReq(t, h, "tok-alpha-analyst", http.MethodGet, "/api/v1/flakes", nil)
	if !strings.Contains(flakesAlpha.Body.String(), `"quarantined":true`) {
		t.Fatalf("expected tst_alpha_1 quarantined in tenant-alpha, got %s", flakesAlpha.Body.String())
	}

	// Tenant Beta must see zero runs, zero suites, zero tests, zero flakes, zero ACs, zero model invocations from Tenant Alpha.
	for _, ep := range []string{"/api/v1/suites", "/api/v1/tests", "/api/v1/runs", "/api/v1/flakes", "/api/v1/acceptance-criteria", "/api/v1/model-invocations"} {
		rec := doCloudReq(t, h, "tok-beta-lead", http.MethodGet, ep, nil)
		if strings.Contains(rec.Body.String(), "tst_alpha_1") || strings.Contains(rec.Body.String(), "suite-core") || strings.Contains(rec.Body.String(), "inv_1") {
			t.Fatalf("cross-tenant data leak on %s: %s", ep, rec.Body.String())
		}
	}

	// ADR-007 RBAC on /api/v1/approvals/{id}/decide: Analyst blocked on EXPECTATION_CHANGE, Lead approved; Beta cannot access.
	_ = doCloudReq(t, h, "tok-alpha-analyst", http.MethodPost, "/api/v1/approvals", ApprovalRecord{
		ApprovalID:           "apr_alpha_1",
		RunID:                "run_a_1",
		TestID:               "tst_alpha_1",
		PatchType:            heal.PatchExpectationChange,
		RequiresLeadApproval: true,
	})
	recBetaApr := doCloudReq(t, h, "tok-beta-lead", http.MethodPost, "/api/v1/approvals/apr_alpha_1/decide", map[string]any{
		"decision": "APPROVE",
		"role":     "lead",
	})
	if recBetaApr.Code != http.StatusNotFound {
		t.Fatalf("expected cross-tenant approval decide to return 404, got %d", recBetaApr.Code)
	}
	recAnalyst := doCloudReq(t, h, "tok-alpha-analyst", http.MethodPost, "/api/v1/approvals/apr_alpha_1/decide", map[string]any{
		"decision": "APPROVE",
		"role":     "analyst",
		"comment":  "trying without lead",
	})
	if recAnalyst.Code != http.StatusForbidden || !strings.Contains(recAnalyst.Body.String(), heal.ErrCodeLeadRequired) {
		t.Fatalf("expected 403 ASY-AUTH-LEAD_REQ for analyst, got %d: %s", recAnalyst.Code, recAnalyst.Body.String())
	}
	recLead := doCloudReq(t, h, "tok-alpha-lead", http.MethodPost, "/api/v1/approvals/apr_alpha_1/decide", map[string]any{
		"decision": "APPROVE",
		"role":     "lead",
		"comment":  "Lead verified",
	})
	if recLead.Code != http.StatusOK || !strings.Contains(recLead.Body.String(), `"status":"APPLIED"`) {
		t.Fatalf("expected 200 APPLIED for lead, got %d: %s", recLead.Code, recLead.Body.String())
	}
}

func TestCloudEvidenceRedactionGatePresignS3GCSAnd90DayPurge(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	nowMu := sync.Mutex{}
	currentNow := now
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return currentNow
	}

	store := NewMemoryStore(0)
	objStore := NewMemoryObjectStore()

	for _, provider := range []string{StorageProviderS3, StorageProviderGCS} {
		pipeline := NewArtifactPipeline(ObjectStorageConfig{
			Provider:        provider,
			Bucket:          "assay-cloud-bucket",
			Region:          "us-west-2",
			AccessKeyID:     "AKIA_TEST",
			SecretAccessKey: "SECRET_TEST",
			RetentionDays:   DefaultHostedRetentionDays,
		}, store, objStore)
		pipeline.nowFn = getNow

		// 1. Unredacted manifest MUST fail closed with ASY-SEC-REDACT (422).
		unredacted := evidence.Manifest{
			SchemaVersion: evidence.SchemaVersionV1,
			RunID:         "run_" + provider + "_bad",
			TestID:        "tst_1",
			StepOffsets:   []evidence.StepOffset{},
			RedactionSummary: evidence.RedactionSummary{
				RedactionVerified: false,
			},
		}
		_, err := pipeline.PresignUpload(context.Background(), "tenant-sec", PresignUploadRequest{
			Manifest: unredacted,
			Files:    []ArtifactFileSpec{{RelPath: "network.scrubbed.har"}},
		})
		var ce *CloudError
		if !errors.As(err, &ce) || ce.Code != ErrCodeRedactionRequired || ce.HTTPStatus != http.StatusUnprocessableEntity {
			t.Fatalf("[%s] expected 422 ASY-SEC-REDACT for unredacted bundle, got %v", provider, err)
		}

		// 2. Verified manifest generates presigned S3 SigV4 / GCS V4 PUT URLs and 90-day expiry.
		verified := evidence.Manifest{
			SchemaVersion: evidence.SchemaVersionV1,
			RunID:         "run_" + provider + "_ok",
			TestID:        "tst_1",
			StepOffsets:   []evidence.StepOffset{},
			RedactionSummary: evidence.RedactionSummary{
				HARHeadersScrubbedCount: 2,
				RedactionVerified:       true,
			},
		}
		res, err := pipeline.PresignUpload(context.Background(), "tenant-sec", PresignUploadRequest{
			Manifest: verified,
			Files: []ArtifactFileSpec{
				{RelPath: "network.scrubbed.har"},
				{RelPath: "steps/step_1/screenshot-fail.png"},
			},
		})
		if err != nil {
			t.Fatalf("[%s] PresignUpload verified failed: %v", provider, err)
		}
		if res.RetentionDays != 90 || !res.Evidence.RedactionVerified || len(res.UploadParts) != 3 {
			t.Fatalf("[%s] unexpected presign response: %+v", provider, res)
		}
		expectedExpiry := now.Add(90 * 24 * time.Hour)
		if !res.Evidence.ExpiresAt.Equal(expectedExpiry) {
			t.Fatalf("[%s] ExpiresAt=%s, want %s", provider, res.Evidence.ExpiresAt, expectedExpiry)
		}

		wantSigParam := "X-Amz-Signature="
		if provider == StorageProviderGCS {
			wantSigParam = "X-Goog-Signature="
		}
		for _, part := range res.UploadParts {
			if !strings.Contains(part.UploadURL, wantSigParam) {
				t.Fatalf("[%s] presigned URL missing %s: %s", provider, wantSigParam, part.UploadURL)
			}
			_ = objStore.PutObject(context.Background(), part.ObjectKey, part.ContentType, []byte("scrubbed"))
		}
		completed, err := pipeline.CompleteUpload(context.Background(), "tenant-sec", res.Evidence.EvidenceID)
		if err != nil || completed.Status != "AVAILABLE" {
			t.Fatalf("[%s] CompleteUpload failed: rec=%+v err=%v", provider, completed, err)
		}
	}

	// 3. Before 90 days elapse (day 89), purge must keep objects intact.
	pipelineCheck := NewArtifactPipeline(ObjectStorageConfig{Provider: StorageProviderS3, Bucket: "assay-cloud-bucket"}, store, objStore)
	rep89, err := pipelineCheck.PurgeExpired(context.Background(), now.Add(89*24*time.Hour))
	if err != nil || rep89.PurgedCount != 0 {
		t.Fatalf("expected 0 purged at day 89, got rep=%+v err=%v", rep89, err)
	}

	// 4. At day 91, purge removes both expired bundles and cleans up object storage prefixes.
	rep91, err := pipelineCheck.PurgeExpired(context.Background(), now.Add(91*24*time.Hour))
	if err != nil || rep91.PurgedCount != 2 || len(rep91.PurgedPrefixes) != 2 {
		t.Fatalf("expected 2 purged at day 91, got rep=%+v err=%v", rep91, err)
	}
	remaining, _ := objStore.ListPrefix(context.Background(), "tenants/tenant-sec/")
	if len(remaining) != 0 {
		t.Fatalf("expected all expired objects removed from object store, remaining=%v", remaining)
	}
}

func TestCloudControlPlaneConcurrentTenants(t *testing.T) {
	srv, err := NewServer(ServerConfig{
		TenantTokens: map[string]TenantIdentity{
			"tok-t1": {TenantID: "t1", Role: "analyst", Actor: "u1"},
			"tok-t2": {TenantID: "t2", Role: "analyst", Actor: "u2"},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok := "tok-t1"
			if idx%2 == 1 {
				tok = "tok-t2"
			}
			rec := doCloudReq(t, h, tok, http.MethodPost, "/api/v1/runs", RunRecord{
				RunID:      fmt.Sprintf("conc_run_%d", idx),
				TestID:     fmt.Sprintf("conc_test_%d", idx%2),
				FinalState: "PASS_RECORD",
				Passed:     true,
			})
			if rec.Code != http.StatusCreated {
				t.Errorf("concurrent run %d returned %d", idx, rec.Code)
			}
		}(g)
	}
	wg.Wait()
}
