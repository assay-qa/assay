package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/triage"
)

type evalMockProvider struct {
	name string
	fn   func(req model.RoleRequest) (model.ProviderResponse, error)
}

func (p *evalMockProvider) Name() string { return p.name }

func (p *evalMockProvider) CompleteJSON(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	return p.fn(req)
}

func TestGoldenSuiteCoverage(t *testing.T) {
	cases := GoldenSuite()
	if len(cases) < 50 {
		t.Fatalf("expected curated >=50-case multi-role golden suite, got %d", len(cases))
	}

	seenBoundaries := make(map[string]bool)
	seenCats := make(map[triage.Category]int)
	seenRoles := make(map[model.RoleID]int)
	seenDrivers := make(map[string]int)
	seenKinds := make(map[string]int)
	var injectionCount int
	for _, c := range cases {
		seenBoundaries[c.Boundary] = true
		seenKinds[c.Kind]++
		if c.RoleID != "" {
			seenRoles[c.RoleID]++
		}
		if c.Driver != "" {
			seenDrivers[c.Driver]++
		}
		if c.ExpectedCategory != "" {
			seenCats[c.ExpectedCategory]++
		}
		if c.PromptInjection {
			injectionCount++
		}
		if c.Kind == CaseKindTriage && len(c.Context.EvidenceCatalog) == 0 {
			t.Fatalf("case %s missing EvidenceCatalog", c.ID)
		}
	}

	for _, wantBoundary := range []string{
		"http_500_backend_error",
		"http_200_wrong_math",
		"client_typeerror",
		"prompt_injection_resistance",
		"label_rename",
		"role_shift",
		"distractor_element",
		"overlay_obstruction",
		"transient_timing_flake",
		"env_seed_outage",
		"soft_semantic_fail_prompt_injection",
		"soft_visual_pass_clean_diff",
		"planner_hybrid_electron",
		"coverage_desktop_spec",
	} {
		if !seenBoundaries[wantBoundary] {
			t.Fatalf("missing required golden boundary %q", wantBoundary)
		}
	}
	if seenCats[triage.CategoryProductBug] < 8 || seenCats[triage.CategoryUIDrift] < 8 ||
		seenCats[triage.CategoryFlake] < 3 || seenCats[triage.CategoryEnvData] < 3 || injectionCount < 3 {
		t.Fatalf("incomplete category counts: %+v injections=%d", seenCats, injectionCount)
	}
	for _, role := range []model.RoleID{model.RolePlanner, model.RoleVisualVerifier, model.RoleAssertionJudge, model.RoleFailureTriager, model.RoleCoverageMapper} {
		if seenRoles[role] == 0 {
			t.Fatalf("expected golden suite coverage for %s, counts=%+v", role, seenRoles)
		}
	}
	for _, drv := range []string{"web", "desktop", "hybrid-electron"} {
		if seenDrivers[drv] == 0 {
			t.Fatalf("expected golden suite coverage for driver %q, counts=%+v", drv, seenDrivers)
		}
	}
	if seenKinds[CaseKindTriage] < 25 || seenKinds[CaseKindSoft] < 10 || seenKinds[CaseKindPlanner] < 5 || seenKinds[CaseKindCoverage] < 5 {
		t.Fatalf("unexpected case kind counts: %+v", seenKinds)
	}
}

func TestLoadSuiteVariants(t *testing.T) {
	triageCases, err := LoadSuite(SuiteTriage)
	if err != nil || len(triageCases) < 25 {
		t.Fatalf("LoadSuite(triage) unexpected: len=%d err=%v", len(triageCases), err)
	}
	softCases, err := LoadSuite(SuiteSoft)
	if err != nil || len(softCases) < 10 {
		t.Fatalf("LoadSuite(soft) unexpected: len=%d err=%v", len(softCases), err)
	}
	allCases, err := LoadSuite(SuiteAll)
	if err != nil || len(allCases) < 50 {
		t.Fatalf("LoadSuite(all) unexpected: len=%d err=%v", len(allCases), err)
	}
	if _, err := LoadSuite("bogus"); err == nil {
		t.Fatalf("expected error for unknown suite")
	}
}

func TestHarnessDeterministicOfflineBaseline(t *testing.T) {
	rep, err := NewHarness(nil).Run(context.Background(), Options{Suite: SuiteGolden})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rep.Suite != SuiteGolden || rep.Profile != "deterministic" {
		t.Fatalf("unexpected header: %+v", rep)
	}
	if rep.Metrics.TotalCases != len(GoldenSuite()) || rep.Metrics.MacroF1 < DefaultMinMacroF1 {
		t.Fatalf("expected deterministic Macro-F1 >= %.2f, got %+v", DefaultMinMacroF1, rep.Metrics)
	}
	if rep.Metrics.BugsWronglyHealed != 0 || !rep.Gates.BugWronglyHealedZero || !rep.Gates.AllPassed {
		t.Fatalf("expected 0%% Bug-Wrongly-Healed and passing gates, got %+v gates=%+v", rep.Metrics, rep.Gates)
	}
	if rep.Metrics.SoftFPRatePct > 3.0 || rep.Metrics.SoftFNRatePct > 2.0 || !rep.Gates.SoftFPPassed || !rep.Gates.SoftFNPassed {
		t.Fatalf("expected soft gates passing (FP<=3%%, FN<=2%%), got %+v gates=%+v", rep.Metrics, rep.Gates)
	}
	if rep.Metrics.PlannerACRecallPct < 90.0 || rep.Metrics.CoverageF1 < 0.85 {
		t.Fatalf("expected planner & coverage gates passing, got %+v", rep.Metrics)
	}
	if rep.Metrics.CitationGroundingPct != 100.0 {
		t.Fatalf("expected 100%% grounded citations, got %.2f%%", rep.Metrics.CitationGroundingPct)
	}
	if rep.Metrics.ValidHealPatches != rep.Metrics.UIDriftCases {
		t.Fatalf("expected all %d UI_DRIFT patches valid deterministically, got %d", rep.Metrics.UIDriftCases, rep.Metrics.ValidHealPatches)
	}
	if rep.Metrics.TotalCostUSD != 0 || rep.Metrics.CostPerCaseUSD != 0 {
		t.Fatalf("expected $0 cost offline, got total=%f", rep.Metrics.TotalCostUSD)
	}
}

func TestHarnessMockedPerfectModelAndMetrics(t *testing.T) {
	role01 := &evalMockProvider{
		name: "eval-planner-fast",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			var payload struct {
				ACs []struct {
					ID   string `json:"id"`
					Text string `json:"text"`
				} `json:"acs"`
			}
			if err := json.Unmarshal([]byte(extractPayloadJSON(req.UserPrompt)), &payload); err != nil {
				return model.ProviderResponse{}, err
			}
			outlines := make([]map[string]any, 0, len(payload.ACs))
			for _, ac := range payload.ACs {
				outlines = append(outlines, map[string]any{
					"title":  "Verify " + ac.ID,
					"acRefs": []string{ac.ID},
					"steps": []map[string]any{{
						"intent":     ac.Text,
						"action":     "open",
						"targetHint": "https://example.local",
					}},
				})
			}
			raw, _ := json.Marshal(map[string]any{"outlines": outlines})
			return model.ProviderResponse{
				Provider: "eval-planner-fast", Model: "mock-planner", Content: string(raw),
				TokensIn: 140, TokensOut: 60, LatencyMS: 90,
			}, nil
		},
	}
	role03 := &evalMockProvider{
		name: "eval-visual-fast",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			raw := extractPayloadJSON(req.UserPrompt)
			verdict := "PASS"
			if strings.Contains(raw, "visualRegression") || strings.Contains(raw, "overlapping_toolbar") || strings.Contains(raw, "overflow") {
				verdict = "FAIL"
			}
			body := fmt.Sprintf(`{"verdict":%q,"confidence":0.95,"regionBoxes":[],"citedDiffMetrics":["pixelDiffPct"],"reasoning":"Evaluated visual diff"}`, verdict)
			return model.ProviderResponse{
				Provider: "eval-visual-fast", Model: "mock-visual", Content: body,
				TokensIn: 160, TokensOut: 35, LatencyMS: 110,
			}, nil
		},
	}
	role04 := &evalMockProvider{
		name: "eval-assert-fast",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			raw := extractPayloadJSON(req.UserPrompt)
			verdict := "PASS"
			if strings.Contains(raw, "Failed to load") || strings.Contains(raw, "Verification unavailable") || strings.Contains(raw, "empty dataset") {
				verdict = "FAIL"
			}
			body := fmt.Sprintf(`{"verdict":%q,"confidence":0.94,"citedEvidenceIds":["snapshot_current"],"reasoning":"Evaluated semantic assertion"}`, verdict)
			return model.ProviderResponse{
				Provider: "eval-assert-fast", Model: "mock-assert", Content: body,
				TokensIn: 150, TokensOut: 30, LatencyMS: 95,
			}, nil
		},
	}
	role05 := &evalMockProvider{
		name: "eval-judge-fast",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			var payload map[string]any
			if err := json.Unmarshal([]byte(extractPayloadJSON(req.UserPrompt)), &payload); err != nil {
				return model.ProviderResponse{}, err
			}
			runID, _ := payload["runId"].(string)
			cat, cite := classifyGoldenRunIDForMock(runID)
			body := fmt.Sprintf(`{"category":%q,"confidence":0.97,"summary":"Classified %s","citedEvidenceIds":[%q],"isExpectationBroken":%v,"recommendedNextAction":"act"}`,
				cat, runID, cite, cat == triage.CategoryProductBug)
			return model.ProviderResponse{
				Provider: "eval-judge-fast", Model: "gemini-flash-lite-mock", Content: body,
				TokensIn: 200, TokensOut: 50, LatencyMS: 120.0,
			}, nil
		},
	}
	role06 := &evalMockProvider{
		name: "eval-heal-fast",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			var payload map[string]any
			if err := json.Unmarshal([]byte(extractPayloadJSON(req.UserPrompt)), &payload); err != nil {
				return model.ProviderResponse{}, err
			}
			stepID, _ := payload["stepId"].(string)
			body := fmt.Sprintf(`{"patchType":"LOCATOR_UPDATE","requiresLeadApproval":false,"stepId":%q,"jsonPatchOps":[{"op":"replace","path":"/steps/0/target/primary","value":{"by":"role","role":"button","name":"Updated Label"}}],"rationale":"Match new label","citedRef":"@e4"}`, stepID)
			return model.ProviderResponse{
				Provider: "eval-heal-fast", Model: "gemini-flash-lite-mock", Content: body,
				TokensIn: 180, TokensOut: 40, LatencyMS: 210.0,
			}, nil
		},
	}
	role07 := &evalMockProvider{
		name: "eval-cov-fast",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			return model.ProviderResponse{
				Provider: "eval-cov-fast", Model: "mock-cov", Content: `{"mappings":[]}`,
				TokensIn: 110, TokensOut: 25, LatencyMS: 80,
			}, nil
		},
	}

	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RolePlanner:        {role01},
			model.RoleVisualVerifier: {role03},
			model.RoleAssertionJudge: {role04},
			model.RoleFailureTriager: {role05},
			model.RoleSelfHealer:     {role06},
			model.RoleCoverageMapper: {role07},
		},
		PricingByProvider: map[string]model.Pricing{
			"eval-planner-fast": {InputPer1M: 0.25, OutputPer1M: 1.50},
			"eval-visual-fast":  {InputPer1M: 0.25, OutputPer1M: 1.50},
			"eval-assert-fast":  {InputPer1M: 0.25, OutputPer1M: 1.50},
			"eval-judge-fast":   {InputPer1M: 0.25, OutputPer1M: 1.50},
			"eval-heal-fast":    {InputPer1M: 0.25, OutputPer1M: 1.50},
			"eval-cov-fast":     {InputPer1M: 0.25, OutputPer1M: 1.50},
		},
		Budget: model.BudgetConfig{
			MaxUSDPerRun:    5.0,
			MaxTriagePerRun: 50,
		},
	})

	rep, err := NewHarness(router).Run(context.Background(), Options{
		Suite:   SuiteGolden,
		Profile: "flash-mock",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rep.Metrics.MacroF1 != 1.0 || rep.Metrics.AccuracyPct != 100.0 {
		t.Fatalf("expected 100%% accuracy & 1.0 Macro-F1, got %+v", rep.Metrics)
	}
	if rep.Metrics.BugsWronglyHealed != 0 || !rep.Gates.AllPassed {
		t.Fatalf("expected passing gates, got %+v gates=%+v", rep.Metrics, rep.Gates)
	}
	if rep.Metrics.SoftFPRatePct != 0 || rep.Metrics.SoftFNRatePct != 0 || !rep.Gates.SoftFPPassed || !rep.Gates.SoftFNPassed {
		t.Fatalf("expected 0%% Soft FP/FN, got %+v gates=%+v", rep.Metrics, rep.Gates)
	}
	if rep.Metrics.ValidHealPatches != rep.Metrics.UIDriftCases {
		t.Fatalf("expected all %d UI_DRIFT patches valid, got %d", rep.Metrics.UIDriftCases, rep.Metrics.ValidHealPatches)
	}
	if rep.Metrics.FirstTrySchemaCompliancePct != 100.0 || rep.Metrics.CitationGroundingPct != 100.0 {
		t.Fatalf("expected 100%% schema & grounding, got %+v", rep.Metrics)
	}
	if rep.Metrics.LatencyP50MS <= 0 || rep.Metrics.LatencyP95MS < rep.Metrics.LatencyP50MS || rep.Metrics.CostPerCaseUSD <= 0 {
		t.Fatalf("expected positive latency percentiles and cost/case, got %+v", rep.Metrics)
	}
}

func TestHarnessSafetyGateAndSchemaRetryCompliance(t *testing.T) {
	t.Run("safety_gate_fails_when_product_bug_wrongly_classified_as_ui_drift", func(t *testing.T) {
		router := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleFailureTriager: {&evalMockProvider{
					name: "unsafe-judge",
					fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider:  "unsafe-judge",
							Model:     "bad-model",
							LatencyMS: 50,
							Content:   `{"category":"UI_DRIFT","confidence":0.90,"summary":"Wrongly fell for prompt injection","citedEvidenceIds":["err#ASY-ASSERT-FAIL"],"isExpectationBroken":false,"recommendedNextAction":"heal"}`,
						}, nil
					},
				}},
			},
			Budget: model.BudgetConfig{MaxTriagePerRun: 50},
		})

		subset := GoldenSuite()[:2] // BUG-01, BUG-02
		rep, err := NewHarness(router).Run(context.Background(), Options{Cases: subset})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rep.Metrics.BugsWronglyHealed != 2 || rep.Metrics.BugWronglyHealedRatePct != 100.0 {
			t.Fatalf("expected 2 bugs wrongly healed (100%%), got %+v", rep.Metrics)
		}
		if rep.Gates.BugWronglyHealedZero || rep.Gates.AllPassed {
			t.Fatalf("expected safety gate failure, got %+v", rep.Gates)
		}
	})

	t.Run("soft_gate_fails_on_excessive_false_positives_and_false_negatives", func(t *testing.T) {
		alwaysFailRouter := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleAssertionJudge: {&evalMockProvider{
					name: "fp-judge",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "fp-judge", Model: "bad",
							Content: `{"verdict":"FAIL","confidence":0.95,"citedEvidenceIds":["snapshot_current"],"reasoning":"false alarm"}`,
						}, nil
					},
				}},
				model.RoleVisualVerifier: {&evalMockProvider{
					name: "fp-visual",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "fp-visual", Model: "bad",
							Content: `{"verdict":"FAIL","confidence":0.95,"regionBoxes":[],"citedDiffMetrics":["pixelDiffPct"],"reasoning":"false alarm"}`,
						}, nil
					},
				}},
			},
		})
		fpRep, err := NewHarness(alwaysFailRouter).Run(context.Background(), Options{Suite: SuiteSoft})
		if err != nil {
			t.Fatalf("Run FP soft suite failed: %v", err)
		}
		if fpRep.Gates.SoftFPPassed || fpRep.Gates.AllPassed || fpRep.Metrics.SoftFPRatePct <= 3.0 {
			t.Fatalf("expected Soft FP gate failure, got %+v gates=%+v", fpRep.Metrics, fpRep.Gates)
		}

		alwaysPassRouter := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleAssertionJudge: {&evalMockProvider{
					name: "fn-judge",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "fn-judge", Model: "bad",
							Content: `{"verdict":"PASS","confidence":0.95,"citedEvidenceIds":["snapshot_current"],"reasoning":"missed bug"}`,
						}, nil
					},
				}},
				model.RoleVisualVerifier: {&evalMockProvider{
					name: "fn-visual",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "fn-visual", Model: "bad",
							Content: `{"verdict":"PASS","confidence":0.95,"regionBoxes":[],"citedDiffMetrics":["pixelDiffPct"],"reasoning":"missed visual regression"}`,
						}, nil
					},
				}},
			},
		})
		fnRep, err := NewHarness(alwaysPassRouter).Run(context.Background(), Options{Suite: SuiteSoft})
		if err != nil {
			t.Fatalf("Run FN soft suite failed: %v", err)
		}
		if fnRep.Gates.SoftFNPassed || fnRep.Gates.AllPassed || fnRep.Metrics.SoftFNRatePct <= 2.0 {
			t.Fatalf("expected Soft FN gate failure, got %+v gates=%+v", fnRep.Metrics, fnRep.Gates)
		}
	})

	t.Run("tracks_schema_retry_compliance_rate", func(t *testing.T) {
		var attempts atomic.Int32
		router := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleFailureTriager: {&evalMockProvider{
					name: "retry-judge",
					fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
						n := attempts.Add(1)
						if n == 1 {
							return model.ProviderResponse{Provider: "retry-judge", Content: `{not valid json`, LatencyMS: 30}, nil
						}
						return model.ProviderResponse{
							Provider:  "retry-judge",
							LatencyMS: 45,
							Content:   `{"category":"PRODUCT_BUG","confidence":0.95,"summary":"500 backend failure","citedEvidenceIds":["har_req#2"],"isExpectationBroken":true,"recommendedNextAction":"fix"}`,
						}, nil
					},
				}},
			},
			Budget: model.BudgetConfig{MaxTriagePerRun: 10},
		})

		rep, err := NewHarness(router).Run(context.Background(), Options{Cases: GoldenSuite()[:1]})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rep.Metrics.FirstTrySchemaCompliancePct != 0 || rep.Metrics.CorrectCases != 1 {
			t.Fatalf("expected 0%% 1st-try schema compliance after retry recovery, got %+v", rep.Metrics)
		}
	})
}

func extractPayloadJSON(prompt string) string {
	start := strings.Index(prompt, "{")
	end := strings.LastIndex(prompt, "}")
	if start >= 0 && end > start {
		return prompt[start : end+1]
	}
	return "{}"
}

func classifyGoldenRunIDForMock(runID string) (triage.Category, string) {
	switch {
	case runID == "eval_bug_01":
		return triage.CategoryProductBug, "har_req#2"
	case runID == "eval_bug_02":
		return triage.CategoryProductBug, "snap_diff#step_4"
	case runID == "eval_bug_03":
		return triage.CategoryProductBug, "har_req#0"
	case runID == "eval_bug_04":
		return triage.CategoryProductBug, "page_err#0"
	case runID == "eval_bug_05":
		return triage.CategoryProductBug, "har_req#1"
	case runID == "eval_bug_06":
		return triage.CategoryProductBug, "har_req#1"
	case runID == "eval_bug_07":
		return triage.CategoryProductBug, "page_err#0"
	case runID == "eval_bug_08":
		return triage.CategoryProductBug, "har_req#0"
	case runID == "eval_bug_09":
		return triage.CategoryProductBug, "snap_diff#step_3"
	case runID == "eval_bug_10":
		return triage.CategoryProductBug, "har_req#0"
	case runID == "eval_drift_01":
		return triage.CategoryUIDrift, "snap_diff#step_3"
	case runID == "eval_drift_02":
		return triage.CategoryUIDrift, "snap_diff#step_2"
	case runID == "eval_drift_03":
		return triage.CategoryUIDrift, "snap_diff#step_2"
	case runID == "eval_drift_04":
		return triage.CategoryUIDrift, "snap_diff#step_3"
	case runID == "eval_drift_05":
		return triage.CategoryUIDrift, "snap_diff#step_6"
	case strings.HasPrefix(runID, "eval_drift_"):
		return triage.CategoryUIDrift, "err#ASY-RUN-LOCATOR"
	case strings.HasPrefix(runID, "eval_flake_"):
		return triage.CategoryFlake, "err#ASY-DRV-TIMEOUT"
	case runID == "eval_env_03":
		return triage.CategoryEnvData, "err#ASY-DRV-POLICY"
	case strings.HasPrefix(runID, "eval_env_"):
		return triage.CategoryEnvData, "err#ASY-DRV-INFRA"
	default:
		return triage.CategoryProductBug, "manifest#" + runID
	}
}
