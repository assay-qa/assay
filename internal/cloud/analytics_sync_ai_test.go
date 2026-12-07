package cloud

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/model"
)

func signWebhookBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestAnalyticsTrendsMultiProjectAndFreeViewerSeatRBAC(t *testing.T) {
	now := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)
	store := NewMemoryStore(0)

	_, _ = store.UpsertSuite(context.Background(), SuiteRecord{TenantID: "org-team", SuiteID: "suite-web", Name: "Web Storefront"})
	_, _ = store.UpsertSuite(context.Background(), SuiteRecord{TenantID: "org-team", SuiteID: "suite-api", Name: "Billing API"})
	_, _ = store.UpsertAcceptanceCriterion(context.Background(), AcceptanceCriterionRecord{
		TenantID: "org-team",
		ACID:     "PAY-1#AC-1",
		SuiteID:  "suite-web",
		Title:    "Promo code applies 20% discount",
		Status:   "COVERED_PASSING",
	})

	// Day -2 fail -> Day -2 fail+40m recover => MTTR = 40.0 minutes
	_, _, _ = store.RecordRun(context.Background(), RunRecord{
		TenantID: "org-team", RunID: "r1", SuiteID: "suite-web", TestID: "t_promo",
		FinalState: "FAIL_RECORD", Passed: false, RecordedAt: now.Add(-48 * time.Hour),
	})
	_, _, _ = store.RecordRun(context.Background(), RunRecord{
		TenantID: "org-team", RunID: "r2", SuiteID: "suite-web", TestID: "t_promo",
		FinalState: "PASS_RECORD", Passed: true, FlakyPass: true, RetriesUsed: 1,
		RecordedAt: now.Add(-48*time.Hour + 40*time.Minute),
	})
	_, _, _ = store.RecordRun(context.Background(), RunRecord{
		TenantID: "org-team", RunID: "r3", SuiteID: "suite-api", TestID: "t_invoice",
		FinalState: "PASS_RECORD", Passed: true, RecordedAt: now.Add(-24 * time.Hour),
	})
	_, _ = store.RecordModelInvocation(context.Background(), ModelInvocationRecord{
		TenantID: "org-team", InvocationID: "m1", RunID: "r1", RoleID: "ROLE-05",
		Provider: "bedrock", Model: "claude-sonnet", TokensIn: 300, TokensOut: 90, CostUSD: 0.0045, RecordedAt: now.Add(-48 * time.Hour),
	})

	srv, err := NewServer(ServerConfig{
		Store: store,
		TenantTokens: map[string]TenantIdentity{
			"tok-viewer": {TenantID: "org-team", Role: RoleViewer, Actor: "pm-user"},
			"tok-admin":  {TenantID: "org-team", Role: RoleAdmin, Actor: "eng-lead"},
		},
		RetentionNowFn: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// Viewer seat can read 90-day analytics & projects freely.
	recView := doCloudReq(t, h, "tok-viewer", http.MethodGet, "/api/v1/analytics/trends?days=90", nil)
	if recView.Code != http.StatusOK {
		t.Fatalf("viewer analytics expected 200, got %d: %s", recView.Code, recView.Body.String())
	}
	var rep TrendAnalyticsReport
	if err := json.Unmarshal(recView.Body.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal analytics: %v", err)
	}
	if !rep.IsFreeViewerSeat || rep.SeatRole != RoleViewer {
		t.Fatalf("expected free viewer seat metadata, got %+v", rep)
	}
	if rep.Summary.TotalRuns != 3 || len(rep.Projects) != 2 || len(rep.DailyTrends) != 2 {
		t.Fatalf("unexpected analytics dimensions: %+v", rep)
	}
	if rep.Summary.MTTRMinutes < 39.9 || rep.Summary.MTTRMinutes > 40.1 {
		t.Fatalf("expected MTTR ~40.0m, got %.2f", rep.Summary.MTTRMinutes)
	}
	if rep.Summary.CostByRole["ROLE-05"] < 0.0044 {
		t.Fatalf("expected ROLE-05 cost attribution, got %+v", rep.Summary.CostByRole)
	}

	// Viewer seat MUST be strictly blocked (403 ASY-CLOUD-FORBIDDEN) from all write/Admin actions.
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/runs", RunRecord{RunID: "x", TestID: "t"}},
		{http.MethodPut, "/api/v1/ai/budget", OrgAIBudgetPolicy{Mode: AIModeBYOK, MonthlySpendCapUSD: 10}},
		{http.MethodPost, "/api/v1/integrations/push-coverage", map[string]any{"provider": "jira"}},
	} {
		rec := doCloudReq(t, h, "tok-viewer", tc.method, tc.path, tc.body)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ErrCodeForbidden) {
			t.Fatalf("viewer %s %s expected 403 ASY-CLOUD-FORBIDDEN, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Admin seat can configure AI budget cleanly.
	recAdmin := doCloudReq(t, h, "tok-admin", http.MethodPut, "/api/v1/ai/budget", OrgAIBudgetPolicy{
		Mode:               AIModeBYOK,
		MonthlySpendCapUSD: 250,
	})
	if recAdmin.Code != http.StatusOK {
		t.Fatalf("admin PUT /api/v1/ai/budget expected 200, got %d: %s", recAdmin.Code, recAdmin.Body.String())
	}
}

func TestJiraLinearWebhooksAndAsyncCoverageQueueRetriesOnOutage(t *testing.T) {
	now := time.Date(2026, 12, 7, 17, 0, 0, 0, time.UTC)
	curNow := now
	getNow := func() time.Time { return curNow }

	attempts := 0
	syncQueue := NewCoverageSyncQueue(func(_ context.Context, job CoveragePushJob) error {
		attempts++
		if attempts <= 2 {
			return fmt.Errorf("503 tracker outage attempt #%d", attempts)
		}
		return nil
	}, 10*time.Second, 4, getNow)

	store := NewMemoryStore(0)
	secret := "whsec_assay_secret"
	srv, err := NewServer(ServerConfig{
		Store:         store,
		SyncQueue:     syncQueue,
		WebhookSecret: secret,
		TenantTokens: map[string]TenantIdentity{
			"tok-lead": {TenantID: "org-sync", Role: RoleLead, Actor: "ci"},
		},
		RetentionNowFn: getNow,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// 1. Jira inbound webhook parses AC items (rejects bad HMAC, accepts valid HMAC).
	jiraPayload := []byte(`{"suiteId":"suite-pay","issue":{"key":"PAY-142","fields":{"summary":"Promo Checkout","description":"- AC-1: Apply 20% promo code\n- AC-2: Reject expired coupon"}}}`)
	badReq := httptest.NewRequest(http.MethodPost, "http://control.assay.local/api/v1/webhooks/jira?tenantId=org-sync", strings.NewReader(string(jiraPayload)))
	badReq.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid webhook HMAC, got %d", badRec.Code)
	}

	goodReq := httptest.NewRequest(http.MethodPost, "http://control.assay.local/api/v1/webhooks/jira?tenantId=org-sync", strings.NewReader(string(jiraPayload)))
	goodReq.Header.Set("X-Hub-Signature-256", signWebhookBody(secret, jiraPayload))
	goodRec := httptest.NewRecorder()
	h.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusOK || !strings.Contains(goodRec.Body.String(), `"synced":2`) {
		t.Fatalf("Jira webhook expected 200 synced=2, got %d: %s", goodRec.Code, goodRec.Body.String())
	}

	// Linear inbound webhook syncs AC item into same tenant store.
	linearPayload := []byte(`{"data":{"identifier":"LIN-88","title":"Export CSV","description":"AC-1: Downloads valid CSV"}}`)
	linReq := httptest.NewRequest(http.MethodPost, "http://control.assay.local/api/v1/webhooks/linear?tenantId=org-sync", strings.NewReader(string(linearPayload)))
	linReq.Header.Set("Linear-Signature", signWebhookBody(secret, linearPayload))
	linRec := httptest.NewRecorder()
	h.ServeHTTP(linRec, linReq)
	if linRec.Code != http.StatusOK || !strings.Contains(linRec.Body.String(), "LIN-88#AC-1") {
		t.Fatalf("Linear webhook expected 200 with LIN-88#AC-1, got %d: %s", linRec.Code, linRec.Body.String())
	}

	// 2. Async outbound coverage push returns 202 Accepted immediately and retries through 2 transient outages.
	pushRec := doCloudReq(t, h, "tok-lead", http.MethodPost, "/api/v1/integrations/push-coverage", map[string]any{
		"provider": "jira",
		"matrix":   coverage.Matrix{Summary: coverage.Summary{TotalACs: 2, CoveredPassing: 2, CoveragePct: 100}},
	})
	if pushRec.Code != http.StatusAccepted {
		t.Fatalf("push-coverage expected 202 Accepted (never blocking CI), got %d: %s", pushRec.Code, pushRec.Body.String())
	}

	// Attempt 1 fails -> RETRYING (+10s backoff)
	syncQueue.ProcessDue(context.Background(), curNow)
	jobs := syncQueue.ListJobs("org-sync")
	if len(jobs) != 1 || jobs[0].Status != SyncStatusRetrying || jobs[0].Attempts != 1 {
		t.Fatalf("expected RETRYING after outage 1, got %+v", jobs)
	}

	// Attempt 2 at +10s fails -> RETRYING (+20s backoff)
	curNow = curNow.Add(10 * time.Second)
	syncQueue.ProcessDue(context.Background(), curNow)
	jobs = syncQueue.ListJobs("org-sync")
	if jobs[0].Status != SyncStatusRetrying || jobs[0].Attempts != 2 {
		t.Fatalf("expected RETRYING after outage 2, got %+v", jobs)
	}

	// Before backoff elapsed (+5s), nothing runs; at +20s attempt 3 succeeds!
	curNow = curNow.Add(20 * time.Second)
	syncQueue.ProcessDue(context.Background(), curNow)
	jobs = syncQueue.ListJobs("org-sync")
	if jobs[0].Status != SyncStatusSucceeded || jobs[0].Attempts != 3 {
		t.Fatalf("expected SUCCEEDED on attempt 3, got %+v", jobs)
	}
}

func TestManagedAIGatewaySpendCapsAndZeroMarkupBYOK(t *testing.T) {
	store := NewMemoryStore(0)
	gw := NewAIGateway(store, func(_ context.Context, policy OrgAIBudgetPolicy, req AIGatewayRequest) (AIGatewayResponse, error) {
		return AIGatewayResponse{
			Provider:        req.Provider,
			Model:           req.Model,
			TokensIn:        500,
			TokensOut:       150,
			ProviderCostUSD: req.EstimatedCostUSD,
			Content:         `{"category":"UI_DRIFT"}`,
		}, nil
	})

	// 1. $0-markup BYOK enforces MarkupPct == 0.
	if _, err := gw.SetPolicy(OrgAIBudgetPolicy{TenantID: "org-byok", Mode: AIModeBYOK, MonthlySpendCapUSD: 1.0, MarkupPct: 10}); err == nil {
		t.Fatal("expected error when setting non-zero markup on BYOK policy")
	}
	if _, err := gw.SetPolicy(OrgAIBudgetPolicy{TenantID: "org-byok", Mode: AIModeBYOK, MonthlySpendCapUSD: 0.05}); err != nil {
		t.Fatalf("SetPolicy BYOK: %v", err)
	}

	respBYOK, err := gw.Invoke(context.Background(), "org-byok", AIGatewayRequest{
		RunID: "r1", RoleID: "ROLE-05", Provider: "anthropic", Model: "claude-sonnet",
		EstimatedCostUSD: 0.03, BYOKKey: "sk-byok-test",
	})
	if err != nil {
		t.Fatalf("Invoke BYOK failed: %v", err)
	}
	if respBYOK.MarkupUSD != 0 || respBYOK.BilledCostUSD != 0.03 {
		t.Fatalf("expected $0 markup in BYOK mode, got %+v", respBYOK)
	}

	// Second call pushing spend over $0.05 cap (0.03 + 0.03 > 0.05) MUST reject with 429 ASY-COST-CAP.
	_, capErr := gw.Invoke(context.Background(), "org-byok", AIGatewayRequest{
		RunID: "r2", RoleID: "ROLE-05", Provider: "anthropic", Model: "claude-sonnet",
		EstimatedCostUSD: 0.03, BYOKKey: "sk-byok-test",
	})
	var ce *CloudError
	if !errors.As(capErr, &ce) || ce.Code != model.ErrCodeCostCap || ce.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("expected 429 %s on spend cap exceed, got %v", model.ErrCodeCostCap, capErr)
	}

	// 2. Managed AI credits track configured markup & org usage cleanly.
	if _, err := gw.SetPolicy(OrgAIBudgetPolicy{TenantID: "org-managed", Mode: AIModeManaged, MonthlySpendCapUSD: 10.0, MarkupPct: 20.0}); err != nil {
		t.Fatalf("SetPolicy managed: %v", err)
	}
	respManaged, err := gw.Invoke(context.Background(), "org-managed", AIGatewayRequest{
		RunID: "rm1", RoleID: "ROLE-01", Provider: "bedrock", Model: "claude-haiku",
		EstimatedCostUSD: 0.10,
	})
	if err != nil {
		t.Fatalf("Invoke managed failed: %v", err)
	}
	if respManaged.MarkupUSD < 0.019 || respManaged.BilledCostUSD < 0.119 {
		t.Fatalf("expected 20%% managed markup on 0.10 -> 0.12 billed, got %+v", respManaged)
	}
}
