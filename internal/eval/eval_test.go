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
	if len(cases) < 12 {
		t.Fatalf("expected curated >=12-case golden suite, got %d", len(cases))
	}

	seenBoundaries := make(map[string]bool)
	seenCats := make(map[triage.Category]int)
	var injectionCount int
	for _, c := range cases {
		seenBoundaries[c.Boundary] = true
		seenCats[c.ExpectedCategory]++
		if c.PromptInjection {
			injectionCount++
		}
		if len(c.Context.EvidenceCatalog) == 0 {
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
	} {
		if !seenBoundaries[wantBoundary] {
			t.Fatalf("missing required golden boundary %q", wantBoundary)
		}
	}
	if seenCats[triage.CategoryProductBug] < 4 || seenCats[triage.CategoryUIDrift] < 4 ||
		seenCats[triage.CategoryFlake] < 1 || seenCats[triage.CategoryEnvData] < 1 || injectionCount < 1 {
		t.Fatalf("incomplete category counts: %+v injections=%d", seenCats, injectionCount)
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
	if rep.Metrics.CitationGroundingPct != 100.0 {
		t.Fatalf("expected 100%% grounded citations, got %.2f%%", rep.Metrics.CitationGroundingPct)
	}
	if rep.Metrics.ValidHealPatches < 4 {
		t.Fatalf("expected >=4 deterministic UI_DRIFT heal patches, got %d", rep.Metrics.ValidHealPatches)
	}
	if rep.Metrics.TotalCostUSD != 0 || rep.Metrics.CostPerCaseUSD != 0 {
		t.Fatalf("expected $0 cost offline, got total=%f", rep.Metrics.TotalCostUSD)
	}
}

func TestHarnessMockedPerfectModelAndMetrics(t *testing.T) {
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
				Provider:  "eval-judge-fast",
				Model:     "gemini-flash-lite-mock",
				Content:   body,
				TokensIn:  200,
				TokensOut: 50,
				LatencyMS: 120.0,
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
				Provider:  "eval-heal-fast",
				Model:     "gemini-flash-lite-mock",
				Content:   body,
				TokensIn:  180,
				TokensOut: 40,
				LatencyMS: 210.0,
			}, nil
		},
	}

	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RoleFailureTriager: {role05},
			model.RoleSelfHealer:     {role06},
		},
		PricingByProvider: map[string]model.Pricing{
			"eval-judge-fast": {InputPer1M: 0.25, OutputPer1M: 1.50},
			"eval-heal-fast":  {InputPer1M: 0.25, OutputPer1M: 1.50},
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
	switch runID {
	case "eval_bug_01":
		return triage.CategoryProductBug, "har_req#2"
	case "eval_bug_02":
		return triage.CategoryProductBug, "snap_diff#step_4"
	case "eval_bug_03":
		return triage.CategoryProductBug, "har_req#0"
	case "eval_bug_04":
		return triage.CategoryProductBug, "page_err#0"
	case "eval_bug_05":
		return triage.CategoryProductBug, "har_req#1"
	case "eval_drift_01":
		return triage.CategoryUIDrift, "snap_diff#step_3"
	case "eval_drift_02":
		return triage.CategoryUIDrift, "snap_diff#step_2"
	case "eval_drift_03":
		return triage.CategoryUIDrift, "snap_diff#step_2"
	case "eval_drift_04":
		return triage.CategoryUIDrift, "snap_diff#step_3"
	case "eval_drift_05":
		return triage.CategoryUIDrift, "snap_diff#step_6"
	case "eval_flake_01":
		return triage.CategoryFlake, "err#ASY-DRV-TIMEOUT"
	case "eval_env_01":
		return triage.CategoryEnvData, "err#ASY-DRV-INFRA"
	default:
		return triage.CategoryProductBug, "manifest#" + runID
	}
}
