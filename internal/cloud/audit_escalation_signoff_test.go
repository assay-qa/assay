package cloud

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/heal"
)

type toggleFailAuditSink struct {
	inner     *MemoryAuditSink
	failWrite atomic.Bool
}

func (s *toggleFailAuditSink) Append(ctx context.Context, entry AuditEntry) error {
	if s.failWrite.Load() {
		return errors.New("simulated WORM audit sink outage")
	}
	return s.inner.Append(ctx, entry)
}

func (s *toggleFailAuditSink) List(ctx context.Context, tenantID string) ([]AuditEntry, error) {
	return s.inner.List(ctx, tenantID)
}

func (s *toggleFailAuditSink) ListAll(ctx context.Context) ([]AuditEntry, error) {
	return s.inner.ListAll(ctx)
}

func TestMandatoryLeadApprovalQueueAuditHashChainAndReleaseSignOff(t *testing.T) {
	now := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)

	var slackHits atomic.Int32
	var slackLastBody string
	slackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		slackLastBody = buf.String()
		slackHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer slackSrv.Close()

	auditFile := filepath.Join(t.TempDir(), "audit-worm.jsonl")
	fileSink, err := NewFileAuditSink(auditFile)
	if err != nil {
		t.Fatalf("NewFileAuditSink: %v", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	_ = pub
	signOffSvc, err := NewSignOffService("enterprise-k1", priv, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewSignOffService: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		AuditSink: fileSink,
		EscalationWebhooks: EscalationWebhookConfig{
			SlackWebhookURL: slackSrv.URL,
			EnvName:         "production",
		},
		SignOffService: signOffSvc,
		TenantTokens: map[string]TenantIdentity{
			"tok-author": {TenantID: "acme-ent", Role: RoleAuthor, Actor: "alice.author"},
			"tok-lead":   {TenantID: "acme-ent", Role: RoleLead, Actor: "bob.qalead"},
			"tok-admin":  {TenantID: "acme-ent", Role: RoleAdmin, Actor: "carol.admin"},
		},
		RetentionNowFn: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// Seed suite, ACs, passing run, and an EXPECTATION_CHANGE heal draft.
	_ = doCloudReq(t, h, "tok-author", http.MethodPost, "/api/v1/suites", SuiteRecord{SuiteID: "checkout", Name: "Checkout E2E"})
	_ = doCloudReq(t, h, "tok-author", http.MethodPost, "/api/v1/acceptance-criteria", AcceptanceCriterionRecord{
		ACID: "CHK-1#AC-1", SuiteID: "checkout", Title: "Total calculates tax accurately", Status: "COVERED_PASSING",
	})
	_ = doCloudReq(t, h, "tok-author", http.MethodPost, "/api/v1/runs", RunRecord{
		RunID: "run_1", SuiteID: "checkout", TestID: "t_tax", FinalState: "PASS_RECORD", Passed: true, BuildSHA: "deadbeef1234",
	})
	recApr := doCloudReq(t, h, "tok-author", http.MethodPost, "/api/v1/approvals", ApprovalRecord{
		ApprovalID:           "apr_exp_1",
		RunID:                "run_1",
		TestID:               "t_tax",
		SpecFile:             "tests/checkout.assay.json",
		PatchType:            heal.PatchExpectationChange,
		RequiresLeadApproval: true,
	})
	if recApr.Code != http.StatusCreated {
		t.Fatalf("create approval expected 201, got %d: %s", recApr.Code, recApr.Body.String())
	}
	if slackHits.Load() < 1 || !strings.Contains(slackLastBody, "LEAD_APPROVAL") {
		t.Fatalf("expected Slack QA Lead escalation webhook dispatch, hits=%d body=%s", slackHits.Load(), slackLastBody)
	}

	// Non-Lead Author attempts to spoof `"role": "lead"` in request body -> MUST fail with 403 ASY-AUTH-LEAD_REQ
	// AND record an immutable APPROVAL_DENIED_LEAD_REQ audit entry.
	recSpoof := doCloudReq(t, h, "tok-author", http.MethodPost, "/api/v1/approvals/apr_exp_1/decide", map[string]any{
		"decision": "APPROVE",
		"role":     "lead",
		"comment":  "spoofed role escalation attempt",
	})
	if recSpoof.Code != http.StatusForbidden || !strings.Contains(recSpoof.Body.String(), heal.ErrCodeLeadRequired) {
		t.Fatalf("expected 403 ASY-AUTH-LEAD_REQ for Author spoofing Lead, got %d: %s", recSpoof.Code, recSpoof.Body.String())
	}

	// Confirm pending Lead queue still contains apr_exp_1.
	recQueue := doCloudReq(t, h, "tok-author", http.MethodGet, "/api/v1/approvals/lead-queue", nil)
	if recQueue.Code != http.StatusOK || !strings.Contains(recQueue.Body.String(), "apr_exp_1") {
		t.Fatalf("expected apr_exp_1 in lead queue, got %d: %s", recQueue.Code, recQueue.Body.String())
	}

	// Author triggers manual escalation notify -> Slack hit increments.
	recEsc := doCloudReq(t, h, "tok-author", http.MethodPost, "/api/v1/approvals/apr_exp_1/escalate", map[string]any{
		"reason": "Release blocker; please verify tax expectation bump",
	})
	if recEsc.Code != http.StatusOK || slackHits.Load() < 2 {
		t.Fatalf("expected second Slack escalation hit, code=%d hits=%d", recEsc.Code, slackHits.Load())
	}

	// QA Lead approves EXPECTATION_CHANGE -> 200 APPLIED & Lead queue clears.
	recLeadApprove := doCloudReq(t, h, "tok-lead", http.MethodPost, "/api/v1/approvals/apr_exp_1/decide", map[string]any{
		"decision": "APPROVE",
		"role":     "lead",
		"comment":  "Reviewed tax rate law update in Jira FIN-88",
	})
	if recLeadApprove.Code != http.StatusOK || !strings.Contains(recLeadApprove.Body.String(), `"status":"APPLIED"`) {
		t.Fatalf("expected Lead approval APPLIED, got %d: %s", recLeadApprove.Code, recLeadApprove.Body.String())
	}

	// Export cryptographically signed Release Sign-Off pack (JSON + PDF) as QA Lead.
	recJSON := doCloudReq(t, h, "tok-lead", http.MethodPost, "/api/v1/release-signoff", ReleaseSignOffRequest{
		ReleaseTag: "v0.1.0-rc1",
		BuildSHA:   "deadbeef1234",
		SuiteID:    "checkout",
	})
	if recJSON.Code != http.StatusOK {
		t.Fatalf("Release Sign-Off JSON expected 200, got %d: %s", recJSON.Code, recJSON.Body.String())
	}
	var pack ReleaseSignOffPack
	if err := json.Unmarshal(recJSON.Body.Bytes(), &pack); err != nil {
		t.Fatalf("decode ReleaseSignOffPack: %v", err)
	}
	if valid, vErr := VerifyReleaseSignOffPack(pack); !valid || vErr != nil {
		t.Fatalf("VerifyReleaseSignOffPack failed: valid=%t err=%v", valid, vErr)
	}
	if len(pack.ExpectationApprovals) != 1 || pack.ExpectationApprovals[0].ApprovedByActor != "bob.qalead" {
		t.Fatalf("expected QA Lead approval recorded in signoff pack: %+v", pack.ExpectationApprovals)
	}
	if !pack.AuditProof.ChainValid || pack.AuditProof.TotalAuditEvents < 6 {
		t.Fatalf("expected valid audit proof in signoff pack: %+v", pack.AuditProof)
	}

	// Tampered BuildSHA MUST fail Release Sign-Off verification.
	tamperedPack := pack
	tamperedPack.BuildSHA = "000000tamper"
	if valid, _ := VerifyReleaseSignOffPack(tamperedPack); valid {
		t.Fatal("expected tampered ReleaseSignOffPack to fail Ed25519 verification")
	}

	// Verify PDF export produces valid %PDF-1.4 payload with trailer/%%EOF and signature headers.
	recPDF := doCloudReq(t, h, "tok-lead", http.MethodPost, "/api/v1/release-signoff?format=pdf", ReleaseSignOffRequest{
		ReleaseTag: "v0.1.0-rc1",
		BuildSHA:   "deadbeef1234",
		SuiteID:    "checkout",
	})
	if recPDF.Code != http.StatusOK || recPDF.Header().Get("Content-Type") != "application/pdf" {
		t.Fatalf("Release Sign-Off PDF expected 200 application/pdf, got %d ct=%s body=%s", recPDF.Code, recPDF.Header().Get("Content-Type"), recPDF.Body.String())
	}
	pdfStr := recPDF.Body.String()
	if !strings.HasPrefix(pdfStr, "%PDF-1.4") || !strings.Contains(pdfStr, "%%EOF") || !strings.Contains(pdfStr, "v0.1.0-rc1") {
		t.Fatalf("unexpected PDF payload structure")
	}
	if recPDF.Header().Get("X-Assay-Signoff-Signature") == "" || recPDF.Header().Get("X-Assay-Signoff-SHA256") == "" {
		t.Fatalf("expected cryptographic headers on PDF sign-off export")
	}

	// Verify full hash chain integrity over HTTP and on disk NDJSON sink, plus tamper detection.
	recVer := doCloudReq(t, h, "tok-lead", http.MethodGet, "/api/v1/audit/verify", nil)
	if recVer.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit/verify expected 200, got %d", recVer.Code)
	}
	var verRep AuditVerificationReport
	_ = json.Unmarshal(recVer.Body.Bytes(), &verRep)
	if !verRep.Valid || verRep.CheckedCount < 7 {
		t.Fatalf("expected valid audit chain >= 7 entries, got %+v", verRep)
	}

	entries, _ := fileSink.ListAll(context.Background())
	if rep := VerifyAuditChain(entries); !rep.Valid {
		t.Fatalf("expected disk file audit chain valid, got %+v", rep)
	}
	tamperedEntries := append([]AuditEntry(nil), entries...)
	tamperedEntries[2].Action = "TAMPERED_ACTION"
	tamperRep := VerifyAuditChain(tamperedEntries)
	if tamperRep.Valid || tamperRep.FirstTamperedSeq != tamperedEntries[2].Seq {
		t.Fatalf("expected tamper detected at seq %d, got %+v", tamperedEntries[2].Seq, tamperRep)
	}
}

func TestStrictComplianceAuditOutageFailsClosedWithASYAUD001(t *testing.T) {
	sink := &toggleFailAuditSink{inner: NewMemoryAuditSink()}
	store := NewMemoryStore(0)

	srv, err := NewServer(ServerConfig{
		Store:            store,
		AuditSink:        sink,
		StrictCompliance: true,
		TenantTokens: map[string]TenantIdentity{
			"tok-author": {TenantID: "acme-strict", Role: RoleAuthor, Actor: "alice"},
			"tok-admin":  {TenantID: "acme-strict", Role: RoleAdmin, Actor: "admin"},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// Healthy audit sink -> mutation succeeds.
	if rec := doCloudReq(t, h, "tok-author", http.MethodPost, "/api/v1/suites", SuiteRecord{SuiteID: "s1", Name: "OK"}); rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 when strict audit sink healthy, got %d: %s", rec.Code, rec.Body.String())
	}

	// Simulate synchronous audit sink outage -> mutation MUST reject with 503 ASY-AUD-001 AND NOT mutate store!
	sink.failWrite.Store(true)
	recOutage := doCloudReq(t, h, "tok-author", http.MethodPost, "/api/v1/suites", SuiteRecord{SuiteID: "s2-blocked", Name: "MustNotPersist"})
	if recOutage.Code != http.StatusServiceUnavailable || !strings.Contains(recOutage.Body.String(), ErrCodeAuditUnavailable) {
		t.Fatalf("expected 503 ASY-AUD-001 during strict audit outage, got %d: %s", recOutage.Code, recOutage.Body.String())
	}
	suites, _ := store.ListSuites(context.Background(), "acme-strict")
	if len(suites) != 1 || suites[0].SuiteID != "s1" {
		t.Fatalf("expected blocked mutation not to touch store, got suites=%+v", suites)
	}

	// Admin policy change also blocked with ASY-AUD-001 during outage.
	recPolicy := doCloudReq(t, h, "tok-admin", http.MethodPut, "/api/v1/ai/budget", OrgAIBudgetPolicy{Mode: AIModeBYOK, MonthlySpendCapUSD: 500})
	if recPolicy.Code != http.StatusServiceUnavailable || !strings.Contains(recPolicy.Body.String(), ErrCodeAuditUnavailable) {
		t.Fatalf("expected policy change 503 ASY-AUD-001 during outage, got %d: %s", recPolicy.Code, recPolicy.Body.String())
	}
}
