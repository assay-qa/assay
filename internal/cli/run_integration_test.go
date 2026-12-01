package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/testfixture"
)

func requireLiveAgentBrowser(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping live agent-browser integration test in -short mode")
	}
	if _, err := exec.LookPath("agent-browser"); err != nil {
		t.Skip("skipping live integration test: agent-browser binary not found on PATH")
	}
}

func writeTempSpec(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write spec %s: %v", name, err)
	}
	return path
}

func TestRunIntegrationEndToEnd(t *testing.T) {
	requireLiveAgentBrowser(t)

	t.Run("happy_path_full_checkout_all_hard_assertions_zero_llm", func(t *testing.T) {
		srv := testfixture.NewServer(testfixture.Options{})
		defer srv.Close()

		specPath := writeTempSpec(t, "checkout.assay.json", `{
  "schemaVersion": "assay.test.v1",
  "id": "tst_e2e_checkout_01",
  "title": "Happy path checkout with promo code and blocked analytics",
  "driver": "web",
  "environment": {
    "baseUrlVar": "BASE_URL",
    "allowedDomains": ["127.0.0.1"],
    "networkMocks": [
      { "urlPattern": "**/analytics/**", "mode": "abort" }
    ]
  },
  "steps": [
    {
      "id": "step_1",
      "order": 1,
      "intent": "Open the cart page",
      "driverTarget": "web",
      "action": "open",
      "input": { "url": "{{BASE_URL}}/cart" },
      "assertions": [
        { "id": "a1_url", "mode": "hard", "kind": "url_matches", "expected": "**/cart*" },
        { "id": "a1_total", "mode": "hard", "kind": "text_equals", "target": { "primary": { "by": "testid", "value": "cart-total" } }, "expected": "$24.00" },
        { "id": "a1_con", "mode": "hard", "kind": "console_zero_errors", "expected": true }
      ]
    },
    {
      "id": "step_2",
      "order": 2,
      "intent": "Enter promo code SAVE20",
      "driverTarget": "web",
      "action": "fill",
      "target": {
        "primary": { "by": "label", "value": "Promo code" },
        "fallbacks": [{ "by": "testid", "value": "promo-code-input" }]
      },
      "input": { "value": "SAVE20", "isSecret": false }
    },
    {
      "id": "step_3",
      "order": 3,
      "intent": "Click Apply and verify discount",
      "driverTarget": "web",
      "action": "click",
      "target": {
        "primary": { "by": "role", "role": "button", "name": "Apply", "exact": true },
        "fallbacks": [{ "by": "testid", "value": "apply-promo-btn" }]
      },
      "assertions": [
        { "id": "a3_net", "mode": "hard", "kind": "network_status", "urlFilter": "/api/v2/promo/preview", "method": "POST", "expected": 200 },
        { "id": "a3_total", "mode": "hard", "kind": "text_equals", "target": { "primary": { "by": "testid", "value": "cart-total" } }, "expected": "$19.20" },
        { "id": "a3_badge", "mode": "hard", "kind": "visible", "target": { "primary": { "by": "testid", "value": "discount-badge" } }, "expected": true },
        { "id": "a3_con", "mode": "hard", "kind": "console_zero_errors", "expected": true }
      ]
    },
    {
      "id": "step_4",
      "order": 4,
      "intent": "Proceed to checkout",
      "driverTarget": "web",
      "action": "click",
      "target": { "primary": { "by": "testid", "value": "checkout-link" } },
      "assertions": [
        { "id": "a4_url", "mode": "hard", "kind": "url_matches", "expected": "**/checkout*" },
        { "id": "a4_total", "mode": "hard", "kind": "text_equals", "target": { "primary": { "by": "testid", "value": "checkout-total" } }, "expected": "$19.20" }
      ]
    },
    {
      "id": "step_5",
      "order": 5,
      "intent": "Place order and verify confirmation",
      "driverTarget": "web",
      "action": "click",
      "target": { "primary": { "by": "testid", "value": "place-order-btn" } },
      "assertions": [
        { "id": "a5_url", "mode": "hard", "kind": "url_matches", "expected": "**/order/confirmed*" },
        { "id": "a5_net", "mode": "hard", "kind": "network_status", "urlFilter": "/api/v2/orders", "method": "POST", "expected": 200 },
        { "id": "a5_oid", "mode": "hard", "kind": "text_equals", "target": { "primary": { "by": "testid", "value": "order-id" } }, "expected": "ORD-1001" },
        { "id": "a5_total", "mode": "hard", "kind": "text_equals", "target": { "primary": { "by": "testid", "value": "order-total" } }, "expected": "$19.20" }
      ]
    }
  ],
  "budget": { "maxStepRetries": 2, "timeoutMs": 15000 }
}`)

		sid := fmt.Sprintf("assay_e2e_happy_%d", time.Now().UnixNano())
		var out, errBuf bytes.Buffer
		code := Execute([]string{"run", "--json", "--session", sid, "--base-url", srv.URL, specPath}, &out, &errBuf)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d\nstdout=%s\nstderr=%s", code, out.String(), errBuf.String())
		}

		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode RunReport: %v\nraw=%s", err, out.String())
		}
		if !rep.AllPassed || rep.PassedSpecs != 1 || rep.TotalLLMCalls != 0 || rep.TotalCostUSD != 0 {
			t.Fatalf("unexpected RunReport: %+v", rep)
		}
		if srv.AnalyticsHits() != 0 {
			t.Fatalf("expected 0 analytics hits due to abort mock, got %d", srv.AnalyticsHits())
		}
	})

	t.Run("multi_locator_fallback_ADR004", func(t *testing.T) {
		srv := testfixture.NewServer(testfixture.Options{})
		defer srv.Close()

		specPath := writeTempSpec(t, "fallback.assay.json", `{
  "schemaVersion": "assay.test.v1",
  "id": "tst_e2e_fallback_02",
  "title": "Stale primary role locator recovers via fallback[0] testid",
  "driver": "web",
  "environment": {
    "baseUrlVar": "BASE_URL",
    "allowedDomains": ["127.0.0.1"]
  },
  "steps": [
    {
      "id": "step_1",
      "order": 1,
      "intent": "Open cart",
      "driverTarget": "web",
      "action": "open",
      "input": { "url": "{{BASE_URL}}/cart" }
    },
    {
      "id": "step_2",
      "order": 2,
      "intent": "Fill SAVE20",
      "driverTarget": "web",
      "action": "fill",
      "target": { "primary": { "by": "testid", "value": "promo-code-input" } },
      "input": { "value": "SAVE20" }
    },
    {
      "id": "step_3",
      "order": 3,
      "intent": "Click Apply with stale primary label",
      "driverTarget": "web",
      "action": "click",
      "target": {
        "primary": { "by": "role", "role": "button", "name": "Apply Old Label", "exact": true },
        "fallbacks": [
          { "by": "testid", "value": "apply-promo-btn" },
          { "by": "css", "value": "#promo-apply-btn" }
        ]
      },
      "assertions": [
        { "id": "a3_total", "mode": "hard", "kind": "text_equals", "target": { "primary": { "by": "testid", "value": "cart-total" } }, "expected": "$19.20" }
      ]
    }
  ],
  "budget": { "maxStepRetries": 1, "timeoutMs": 10000 }
}`)

		sid := fmt.Sprintf("assay_e2e_fb_%d", time.Now().UnixNano())
		var out, errBuf bytes.Buffer
		code := Execute([]string{"run", "--json", "--session", sid, "--base-url", srv.URL, specPath}, &out, &errBuf)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d\nstdout=%s\nstderr=%s", code, out.String(), errBuf.String())
		}

		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode RunReport: %v", err)
		}
		if !rep.AllPassed || rep.TotalLLMCalls != 0 {
			t.Fatalf("unexpected RunReport: %+v", rep)
		}
		if len(rep.Results) != 1 || len(rep.Results[0].Steps) != 3 || rep.Results[0].Steps[2].MatchedBy != "fallback[0]" {
			t.Fatalf("expected step_3 MatchedBy=fallback[0], got %+v", rep.Results)
		}
	})

	t.Run("bug_500_failure_returns_exit_1", func(t *testing.T) {
		srv := testfixture.NewServer(testfixture.Options{Bug500Mode: true})
		defer srv.Close()

		specPath := writeTempSpec(t, "bug500.assay.json", `{
  "schemaVersion": "assay.test.v1",
  "id": "tst_e2e_bug500_03",
  "title": "HTTP 500 from promo API fails hard assertion with exit 1",
  "driver": "web",
  "environment": {
    "baseUrlVar": "BASE_URL",
    "allowedDomains": ["127.0.0.1"]
  },
  "steps": [
    {
      "id": "step_1",
      "order": 1,
      "intent": "Open cart",
      "driverTarget": "web",
      "action": "open",
      "input": { "url": "{{BASE_URL}}/cart" }
    },
    {
      "id": "step_2",
      "order": 2,
      "intent": "Fill SAVE20",
      "driverTarget": "web",
      "action": "fill",
      "target": { "primary": { "by": "testid", "value": "promo-code-input" } },
      "input": { "value": "SAVE20" }
    },
    {
      "id": "step_3",
      "order": 3,
      "intent": "Click Apply and expect 200",
      "driverTarget": "web",
      "action": "click",
      "target": { "primary": { "by": "testid", "value": "apply-promo-btn" } },
      "assertions": [
        { "id": "a3_net", "mode": "hard", "kind": "network_status", "urlFilter": "/api/v2/promo/preview", "method": "POST", "expected": 200 }
      ]
    }
  ],
  "budget": { "maxStepRetries": 0, "timeoutMs": 10000 }
}`)

		sid := fmt.Sprintf("assay_e2e_500_%d", time.Now().UnixNano())
		var out, errBuf bytes.Buffer
		code := Execute([]string{"run", "--json", "--session", sid, "--base-url", srv.URL, specPath}, &out, &errBuf)
		if code != ExitTestFail {
			t.Fatalf("expected exit %d on HTTP 500 failure, got %d\nstdout=%s\nstderr=%s", ExitTestFail, code, out.String(), errBuf.String())
		}

		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode RunReport: %v", err)
		}
		if rep.AllPassed || rep.FailedSpecs != 1 || rep.TotalLLMCalls != 0 {
			t.Fatalf("expected FailedSpecs=1, AllPassed=false, TotalLLMCalls=0; got %+v", rep)
		}
	})

	t.Run("drift_self_heal_dry_run_and_apply", func(t *testing.T) {
		srv := testfixture.NewServer(testfixture.Options{DriftMode: true})
		defer srv.Close()

		specPath := writeTempSpec(t, "drift-heal.assay.json", `{
  "schemaVersion": "assay.test.v1",
  "id": "tst_e2e_drift_heal_04",
  "title": "UI drift detection and approval-gated self-heal with live Dry-Run replay",
  "driver": "web",
  "environment": {
    "baseUrlVar": "BASE_URL",
    "allowedDomains": ["127.0.0.1"]
  },
  "steps": [
    {
      "id": "step_1",
      "order": 1,
      "intent": "Open cart",
      "driverTarget": "web",
      "action": "open",
      "input": { "url": "{{BASE_URL}}/cart" }
    },
    {
      "id": "step_2",
      "order": 2,
      "intent": "Fill SAVE20",
      "driverTarget": "web",
      "action": "fill",
      "target": { "primary": { "by": "testid", "value": "promo-code-input" } },
      "input": { "value": "SAVE20" }
    },
    {
      "id": "step_3",
      "order": 3,
      "intent": "Click Apply button to discount cart total",
      "driverTarget": "web",
      "action": "click",
      "target": {
        "primary": { "by": "role", "role": "button", "name": "Apply", "exact": true }
      },
      "assertions": [
        { "id": "a3_total", "mode": "hard", "kind": "text_equals", "target": { "primary": { "by": "testid", "value": "cart-total" } }, "expected": "$19.20" }
      ]
    }
  ],
  "budget": { "maxStepRetries": 0, "timeoutMs": 10000 }
}`)

		evDir := filepath.Join(t.TempDir(), "evidence")
		sid := fmt.Sprintf("assay_e2e_drift_%d", time.Now().UnixNano())
		var out, errBuf bytes.Buffer
		code := Execute([]string{"run", "--json", "--session", sid, "--evidence-dir", evDir, "--heal-draft", "--base-url", srv.URL, specPath}, &out, &errBuf)
		if code != ExitTestFail {
			t.Fatalf("expected exit %d on drifted button, got %d\nstdout=%s\nstderr=%s", ExitTestFail, code, out.String(), errBuf.String())
		}

		var runRep RunReport
		if err := json.Unmarshal(out.Bytes(), &runRep); err != nil {
			t.Fatalf("decode RunReport: %v\nraw=%s", err, out.String())
		}
		if len(runRep.Results) != 1 || len(runRep.HealDrafts) != 1 {
			t.Fatalf("expected 1 result and 1 heal draft, got results=%d drafts=%d", len(runRep.Results), len(runRep.HealDrafts))
		}
		draft := runRep.HealDrafts["tst_e2e_drift_heal_04"]
		if draft.Status != heal.StatusDraft || !strings.Contains(draft.UnifiedDiff, "Apply Discount Code") {
			t.Fatalf("unexpected heal draft: %+v", draft)
		}

		// Now approve & apply via live $0-LLM agent-browser Dry-Run replay.
		out.Reset()
		errBuf.Reset()
		runID := runRep.Results[0].RunID
		healCode := Execute([]string{"heal", "--evidence-dir", evDir, "--apply-approved", "--approver", "analyst", "--json", runID}, &out, &errBuf)
		if healCode != ExitOK {
			t.Fatalf("expected exit 0 from assay heal --apply-approved, got %d\nstdout=%s\nstderr=%s", healCode, out.String(), errBuf.String())
		}

		var healRep HealCLIReport
		if err := json.Unmarshal(out.Bytes(), &healRep); err != nil {
			t.Fatalf("decode HealCLIReport: %v\nraw=%s", err, out.String())
		}
		if len(healRep.Results) != 1 || !healRep.Results[0].Applied || !healRep.Results[0].Draft.DryRun.Passed || healRep.Results[0].Draft.DryRun.LLMCalls != 0 {
			t.Fatalf("unexpected HealCLIReport: %+v", healRep)
		}

		healedSpec, err := spec.LoadFile(specPath)
		if err != nil {
			t.Fatalf("LoadFile healed spec: %v", err)
		}
		if healedSpec.Steps[2].Target.Primary.Name != "Apply Discount Code" {
			t.Fatalf("expected healed primary name 'Apply Discount Code', got %q", healedSpec.Steps[2].Target.Primary.Name)
		}
	})
}
