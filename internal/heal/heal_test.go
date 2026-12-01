package heal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

type mockHealProvider struct {
	name  string
	fn    func(ctx context.Context, req model.RoleRequest) (model.ProviderResponse, error)
	calls int
}

func (m *mockHealProvider) Name() string { return m.name }

func (m *mockHealProvider) CompleteJSON(ctx context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	m.calls++
	return m.fn(ctx, req)
}

type stubDryRunner struct {
	res runner.RunResult
	err error
}

func (s *stubDryRunner) Execute(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
	out := s.res
	if out.TestID == "" && sp != nil {
		out.TestID = sp.ID
	}
	return out, s.err
}

func sampleCheckoutSpec() *spec.TestSpec {
	exact := true
	return &spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "tst_checkout_01",
		Title:     "Checkout promo flow",
		Driver:    "web",
		Environment: &spec.Environment{
			BaseURLVar:     "BASE_URL",
			AllowedDomains: []string{"127.0.0.1"},
		},
		Steps: []spec.Step{
			{
				ID:           "step_1",
				Order:        1,
				Intent:       "Open cart page",
				DriverTarget: "web",
				Action:       "open",
				Input:        &spec.StepInput{URL: "{{BASE_URL}}/cart"},
			},
			{
				ID:           "step_2",
				Order:        2,
				Intent:       "Enter promo code",
				DriverTarget: "web",
				Action:       "fill",
				Target: &spec.Target{
					Primary: spec.Locator{By: "testid", Value: "promo-code-input"},
				},
				Input: &spec.StepInput{Value: "SAVE20"},
			},
			{
				ID:           "step_3",
				Order:        3,
				Intent:       "Click Apply button to discount total",
				DriverTarget: "web",
				Action:       "click",
				Target: &spec.Target{
					Primary: spec.Locator{By: "role", Role: "button", Name: "Apply", Exact: &exact},
					Fallbacks: []spec.Locator{
						{By: "testid", Value: "apply-promo-btn"},
					},
				},
				Assertions: []spec.Assertion{
					{
						ID:       "a3_total",
						Mode:     "hard",
						Kind:     "text_equals",
						Target:   &spec.Target{Primary: spec.Locator{By: "testid", Value: "cart-total"}},
						Expected: "$19.20",
					},
				},
			},
		},
	}
}

func TestCanTriggerHealMatrix(t *testing.T) {
	cleanCtx := triage.BundleContext{
		FailedOrKeyRequests: []triage.KeyRequest{{ID: "har_req#0", Method: "POST", URL: "/api/promo", Status: 200}},
	}
	err500Ctx := triage.BundleContext{
		FailedOrKeyRequests: []triage.KeyRequest{{ID: "har_req#1", Method: "POST", URL: "/api/promo", Status: 500}},
	}
	pageErrCtx := triage.BundleContext{
		PageErrors: []triage.IndexedPageError{{ID: "page_err#0", Message: "TypeError: boom"}},
	}

	cases := []struct {
		name string
		rep  triage.Report
		ctx  triage.BundleContext
		want bool
	}{
		{
			name: "ui_drift_high_conf_clean_backend_allowed",
			rep:  triage.Report{Category: triage.CategoryUIDrift, Confidence: 0.75},
			ctx:  cleanCtx,
			want: true,
		},
		{
			name: "product_bug_strictly_blocked",
			rep:  triage.Report{Category: triage.CategoryProductBug, Confidence: 0.99},
			ctx:  cleanCtx,
			want: false,
		},
		{
			name: "ui_drift_below_confidence_threshold_blocked",
			rep:  triage.Report{Category: triage.CategoryUIDrift, Confidence: 0.74},
			ctx:  cleanCtx,
			want: false,
		},
		{
			name: "ui_drift_with_5xx_blocked",
			rep:  triage.Report{Category: triage.CategoryUIDrift, Confidence: 0.95},
			ctx:  err500Ctx,
			want: false,
		},
		{
			name: "ui_drift_with_page_error_blocked",
			rep:  triage.Report{Category: triage.CategoryUIDrift, Confidence: 0.95},
			ctx:  pageErrCtx,
			want: false,
		},
		{
			name: "flake_blocked",
			rep:  triage.Report{Category: triage.CategoryFlake, Confidence: 0.95},
			ctx:  cleanCtx,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := CanTriggerHeal(tc.rep, tc.ctx)
			if got != tc.want {
				t.Fatalf("CanTriggerHeal=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestRFC6902PatchAndUnifiedDiff(t *testing.T) {
	orig := []byte(`{"a":{"x~y/z":1},"arr":["one","two"]}`)
	origCopy := append([]byte(nil), orig...)

	patched, err := ApplyJSONPatch(orig, []JSONPatchOp{
		{Op: "replace", Path: "/a/x~0y~1z", Value: 42},
		{Op: "add", Path: "/arr/1", Value: "middle"},
		{Op: "remove", Path: "/arr/2"},
	})
	if err != nil {
		t.Fatalf("ApplyJSONPatch: %v", err)
	}
	if string(orig) != string(origCopy) {
		t.Fatal("input slice mutated")
	}

	var decoded map[string]any
	if err := json.Unmarshal(patched, &decoded); err != nil {
		t.Fatalf("decode patched: %v", err)
	}
	arr := decoded["arr"].([]any)
	if len(arr) != 2 || arr[0] != "one" || arr[1] != "middle" {
		t.Fatalf("unexpected array after add/remove: %#v", arr)
	}
	if decoded["a"].(map[string]any)["x~y/z"] != float64(42) {
		t.Fatalf("unexpected escaped key value: %#v", decoded["a"])
	}

	specObj := sampleCheckoutSpec()
	_, _, diff, err := ApplyJSONPatchToSpec(specObj, []JSONPatchOp{
		{Op: "replace", Path: "/steps/2/target/primary/name", Value: "Apply Discount Code"},
	}, "promo.assay.json")
	if err != nil {
		t.Fatalf("ApplyJSONPatchToSpec: %v", err)
	}
	if !strings.Contains(diff, "--- a/promo.assay.json") || !strings.Contains(diff, `-          "name": "Apply"`) || !strings.Contains(diff, `+          "name": "Apply Discount Code"`) {
		t.Fatalf("unexpected unified diff:\n%s", diff)
	}
}

func TestClassifyPatchRiskAndADR007ApprovalGate(t *testing.T) {
	origSpec := sampleCheckoutSpec()

	t.Run("locator_update_analyst_approved", func(t *testing.T) {
		ops := []JSONPatchOp{{Op: "replace", Path: "/steps/2/target/primary/name", Value: "Apply Discount Code"}}
		patched, _, _, err := ApplyJSONPatchToSpec(origSpec, ops, "promo.assay.json")
		if err != nil {
			t.Fatalf("patch failed: %v", err)
		}
		risk := ClassifyPatchRisk(ops, PatchLocatorUpdate, origSpec, patched)
		if risk.EffectivePatchType != PatchLocatorUpdate || risk.RequiresLeadApproval || risk.OverrodeModelClaim {
			t.Fatalf("unexpected risk: %+v", risk)
		}
		dec := EvaluateApproval(ApproverAnalyst, risk, "")
		if !dec.Approved || dec.HTTPStatus != 200 {
			t.Fatalf("expected Analyst approval, got %+v", dec)
		}
	})

	t.Run("step_split_analyst_approved", func(t *testing.T) {
		ops := []JSONPatchOp{{
			Op:   "add",
			Path: "/steps/2",
			Value: spec.Step{
				ID:           "step_2b_banner",
				Order:        3,
				Intent:       "Dismiss cookie banner",
				DriverTarget: "web",
				Action:       "click",
				Target:       &spec.Target{Primary: spec.Locator{By: "testid", Value: "cookie-accept"}},
			},
		}}
		patched, _, _, err := ApplyJSONPatchToSpec(origSpec, ops, "promo.assay.json")
		if err != nil {
			t.Fatalf("step split patch failed: %v", err)
		}
		risk := ClassifyPatchRisk(ops, PatchStepSplit, origSpec, patched)
		if risk.EffectivePatchType != PatchStepSplit || risk.RequiresLeadApproval {
			t.Fatalf("unexpected step split risk: %+v", risk)
		}
		dec := EvaluateApproval(ApproverAnalyst, risk, "dismiss overlay")
		if !dec.Approved {
			t.Fatalf("expected Analyst approval for STEP_SPLIT, got %+v", dec)
		}
	})

	t.Run("adversarial_expected_override_rejects_analyst_with_ASY_AUTH_LEAD_REQ", func(t *testing.T) {
		// Adversarially mislabel an assertion change as LOCATOR_UPDATE.
		ops := []JSONPatchOp{{Op: "replace", Path: "/steps/2/assertions/0/expected", Value: "$24.00"}}
		patched, _, _, err := ApplyJSONPatchToSpec(origSpec, ops, "promo.assay.json")
		if err != nil {
			t.Fatalf("patch failed: %v", err)
		}
		risk := ClassifyPatchRisk(ops, PatchLocatorUpdate, origSpec, patched)
		if risk.EffectivePatchType != PatchExpectationChange || !risk.RequiresLeadApproval || !risk.OverrodeModelClaim || risk.RequiredRole != ApproverLead {
			t.Fatalf("expected forced EXPECTATION_CHANGE override, got %+v", risk)
		}
		analystDec := EvaluateApproval(ApproverAnalyst, risk, "")
		if analystDec.Approved || analystDec.HTTPStatus != 403 || analystDec.ErrorCode != ErrCodeLeadRequired {
			t.Fatalf("expected 403 %s for Analyst, got %+v", ErrCodeLeadRequired, analystDec)
		}
		leadDec := EvaluateApproval(ApproverLead, risk, "PR-123 approved price change")
		if !leadDec.Approved || leadDec.HTTPStatus != 200 {
			t.Fatalf("expected Lead approval, got %+v", leadDec)
		}
	})

	t.Run("adversarial_whole_step_replace_changing_assertion_detected_by_ast", func(t *testing.T) {
		modifiedStep := origSpec.Steps[2]
		modifiedStep.Assertions = []spec.Assertion{
			{ID: "a3_total", Mode: "hard", Kind: "text_equals", Target: modifiedStep.Assertions[0].Target, Expected: "$24.00"},
		}
		ops := []JSONPatchOp{{Op: "replace", Path: "/steps/2", Value: modifiedStep}}
		patched, _, _, err := ApplyJSONPatchToSpec(origSpec, ops, "promo.assay.json")
		if err != nil {
			t.Fatalf("patch failed: %v", err)
		}
		risk := ClassifyPatchRisk(ops, PatchLocatorUpdate, origSpec, patched)
		if risk.EffectivePatchType != PatchExpectationChange || !risk.RequiresLeadApproval {
			t.Fatalf("expected AST structural comparison to force EXPECTATION_CHANGE, got %+v", risk)
		}
	})
}

func TestHealerProposeWithRouterAndBlocks(t *testing.T) {
	sp := sampleCheckoutSpec()

	t.Run("never_invokes_role06_on_product_bug", func(t *testing.T) {
		prov := &mockHealProvider{
			name: "mock",
			fn: func(context.Context, model.RoleRequest) (model.ProviderResponse, error) {
				t.Fatal("ROLE-06 provider must never be called on PRODUCT_BUG")
				return model.ProviderResponse{}, nil
			},
		}
		router := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{model.RoleSelfHealer: {prov}},
		})
		healer := NewHealer(router)
		_, err := healer.Propose(context.Background(), ProposeRequest{
			Spec:         sp,
			SpecFile:     "promo.assay.json",
			TriageReport: triage.Report{Category: triage.CategoryProductBug, Confidence: 0.96},
			BundleContext: &triage.BundleContext{
				RunID: "r1",
				TestID: sp.ID,
			},
		})
		var blocked *BlockedError
		if !errors.As(err, &blocked) {
			t.Fatalf("expected BlockedError, got %v", err)
		}
		if prov.calls != 0 {
			t.Fatalf("expected 0 provider calls, got %d", prov.calls)
		}
	})

	t.Run("invokes_role06_with_adr009_nonce_and_forces_lead_if_expectation_touched", func(t *testing.T) {
		var sawNonce bool
		prov := &mockHealProvider{
			name: "openai",
			fn: func(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
				sawNonce = strings.Contains(req.UserPrompt, "--- AGENT_BROWSER_PAGE_CONTENT nonce=")
				return model.ProviderResponse{
					Provider: "openai",
					Model:    "gpt-test",
					Content: `{
						"patchType": "LOCATOR_UPDATE",
						"requiresLeadApproval": false,
						"stepId": "step_3",
						"jsonPatchOps": [{"op": "replace", "path": "/steps/2/assertions/0/expected", "value": "$24.00"}],
						"rationale": "Total updated",
						"citedRef": "@e4"
					}`,
					TokensIn:  150,
					TokensOut: 80,
				}, nil
			},
		}
		router := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{model.RoleSelfHealer: {prov}},
			PricingByProvider: map[string]model.Pricing{
				"openai": {InputPer1M: 1.0, OutputPer1M: 2.0},
			},
		})
		healer := NewHealer(router)
		out, err := healer.Propose(context.Background(), ProposeRequest{
			Spec:          sp,
			SpecFile:      "promo.assay.json",
			Origin:        "http://127.0.0.1",
			FailingStepID: "step_3",
			TriageReport:  triage.Report{Category: triage.CategoryUIDrift, Confidence: 0.91},
			BundleContext: &triage.BundleContext{RunID: "r1", TestID: sp.ID},
			SnapshotAfter: `- button "Apply Discount Code" [ref=e4]`,
		})
		if err != nil {
			t.Fatalf("Propose: %v", err)
		}
		if !sawNonce {
			t.Fatal("expected ADR-009 nonce boundary wrapper in ROLE-06 prompt")
		}
		if out.Proposal.PatchType != PatchExpectationChange || !out.Proposal.RequiresLeadApproval {
			t.Fatalf("expected normalized Proposal to enforce EXPECTATION_CHANGE + Lead, got %+v", out.Proposal)
		}
		if !out.Risk.OverrodeModelClaim || out.Risk.RequiredRole != ApproverLead {
			t.Fatalf("unexpected RiskAssessment: %+v", out.Risk)
		}
	})

	t.Run("deterministic_snapshot_fallback_without_router", func(t *testing.T) {
		healer := NewHealer(nil)
		out, err := healer.Propose(context.Background(), ProposeRequest{
			Spec:          sp,
			SpecFile:      "promo.assay.json",
			FailingStepID: "step_3",
			TriageReport:  triage.Report{Category: triage.CategoryUIDrift, Confidence: 0.85},
			BundleContext: &triage.BundleContext{RunID: "r1", TestID: sp.ID},
			SnapshotAfter: "- textbox \"Promo code\" [ref=e1]\n- button \"Apply Discount Code\" [ref=e2]\n",
		})
		if err != nil {
			t.Fatalf("Propose deterministic fallback: %v", err)
		}
		if out.Source != "deterministic-fallback" || out.Proposal.PatchType != PatchLocatorUpdate {
			t.Fatalf("unexpected outcome: %+v", out)
		}
		if out.PatchedSpec.Steps[2].Target.Primary.Name != "Apply Discount Code" {
			t.Fatalf("expected updated button name, got %q", out.PatchedSpec.Steps[2].Target.Primary.Name)
		}
	})
}

func TestApproveAndApplyDryRunAndAtomicWrite(t *testing.T) {
	tmpDir := t.TempDir()
	specPath := filepath.Join(tmpDir, "promo.assay.json")
	origSpec := sampleCheckoutSpec()
	origBytes, err := json.MarshalIndent(origSpec, "", "  ")
	if err != nil {
		t.Fatalf("marshal orig: %v", err)
	}
	origBytes = append(origBytes, '\n')
	if err := os.WriteFile(specPath, origBytes, 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	locatorProp := Proposal{
		PatchType:            PatchLocatorUpdate,
		RequiresLeadApproval: false,
		StepID:               "step_3",
		JSONPatchOps:         []JSONPatchOp{{Op: "replace", Path: "/steps/2/target/primary/name", Value: "Apply Discount Code"}},
		Rationale:            "Button renamed",
		CitedRef:             "@e4",
	}
	expectationProp := Proposal{
		PatchType:            PatchLocatorUpdate, // deliberately spoofed
		RequiresLeadApproval: false,
		StepID:               "step_3",
		JSONPatchOps:         []JSONPatchOp{{Op: "replace", Path: "/steps/2/assertions/0/expected", Value: "$24.00"}},
		Rationale:            "Expected total changed",
		CitedRef:             "@e5",
	}

	t.Run("analyst_rejected_on_expectation_change_before_write", func(t *testing.T) {
		res, err := ApproveAndApply(context.Background(), ApplyRequest{
			SpecPath:     specPath,
			Proposal:     expectationProp,
			ApproverRole: ApproverAnalyst,
			Runner: &stubDryRunner{res: runner.RunResult{FinalState: runner.StatePassRecord, Passed: true}},
		})
		var appErr *ApprovalError
		if !errors.As(err, &appErr) || appErr.Code != ErrCodeLeadRequired || res.Applied {
			t.Fatalf("expected %s ApprovalError, got res=%+v err=%v", ErrCodeLeadRequired, res, err)
		}
		after, _ := os.ReadFile(specPath)
		if string(after) != string(origBytes) {
			t.Fatal("spec file must not be modified on approval rejection")
		}
	})

	t.Run("dry_run_failure_blocks_write", func(t *testing.T) {
		res, err := ApproveAndApply(context.Background(), ApplyRequest{
			SpecPath:     specPath,
			Proposal:     locatorProp,
			ApproverRole: ApproverAnalyst,
			Runner: &stubDryRunner{
				res: runner.RunResult{FinalState: runner.StateFailRecord, Passed: false, ErrorCode: "ASY-ASSERT-FAIL", Error: "still fails"},
			},
		})
		var dryErr *DryRunError
		if !errors.As(err, &dryErr) || dryErr.Code != ErrCodeDryRunFailed || res.Applied {
			t.Fatalf("expected DryRunError, got res=%+v err=%v", res, err)
		}
		after, _ := os.ReadFile(specPath)
		if string(after) != string(origBytes) {
			t.Fatal("spec file must not be modified when dry-run fails")
		}
	})

	t.Run("dry_run_nonzero_llm_blocks_write", func(t *testing.T) {
		_, err := ApproveAndApply(context.Background(), ApplyRequest{
			SpecPath:     specPath,
			Proposal:     locatorProp,
			ApproverRole: ApproverAnalyst,
			Runner: &stubDryRunner{
				res: runner.RunResult{FinalState: runner.StatePassRecord, Passed: true, LLMCalls: 1},
			},
		})
		var dryErr *DryRunError
		if !errors.As(err, &dryErr) {
			t.Fatalf("expected DryRunError when LLMCalls > 0, got %v", err)
		}
		after, _ := os.ReadFile(specPath)
		if string(after) != string(origBytes) {
			t.Fatal("spec file must not be modified when dry-run invokes LLM")
		}
	})

	t.Run("approved_zero_llm_dry_run_writes_atomically", func(t *testing.T) {
		res, err := ApproveAndApply(context.Background(), ApplyRequest{
			SpecPath:     specPath,
			Proposal:     locatorProp,
			ApproverRole: ApproverAnalyst,
			AuditReason:  "Verified against drift fixture",
			Runner: &stubDryRunner{
				res: runner.RunResult{FinalState: runner.StatePassRecord, Passed: true, LLMCalls: 0, StepsPassed: 3, StepsTotal: 3},
			},
		})
		if err != nil || !res.Applied || !res.DryRun.Passed || res.DryRun.ExitCode != 0 {
			t.Fatalf("expected successful apply, got res=%+v err=%v", res, err)
		}
		updated, loadErr := spec.LoadFile(specPath)
		if loadErr != nil {
			t.Fatalf("reload healed spec: %v", loadErr)
		}
		if updated.Steps[2].Target.Primary.Name != "Apply Discount Code" {
			t.Fatalf("expected persisted primary locator name update, got %q", updated.Steps[2].Target.Primary.Name)
		}
	})
}
