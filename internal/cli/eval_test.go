package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/eval"
	"github.com/assay-qa/assay/internal/model"
)

type cliEvalProvider struct {
	name    string
	content string
}

func (p *cliEvalProvider) Name() string { return p.name }

func (p *cliEvalProvider) CompleteJSON(context.Context, model.RoleRequest) (model.ProviderResponse, error) {
	return model.ProviderResponse{
		Provider:  p.name,
		Model:     "eval-cli-mock",
		Content:   p.content,
		TokensIn:  60,
		TokensOut: 30,
		LatencyMS: 25,
	}, nil
}

func TestEvalCLIGoldenJSONAndText(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"eval", "--suite", "golden", "--json"}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected exit 0 for golden eval baseline, got %d (stderr=%s)", code, errBuf.String())
	}

	var rep eval.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal eval JSON: %v (raw=%s)", err, out.String())
	}
	if rep.Suite != eval.SuiteGolden || rep.Profile != "deterministic" {
		t.Fatalf("unexpected suite/profile: %+v", rep)
	}
	if !rep.Gates.AllPassed || !rep.Gates.BugWronglyHealedZero || rep.Metrics.MacroF1 < eval.DefaultMinMacroF1 {
		t.Fatalf("expected all gates passed, got gates=%+v metrics=%+v", rep.Gates, rep.Metrics)
	}

	// Text summary mode.
	out.Reset()
	errBuf.Reset()
	code = ExecuteWithDeps([]string{"eval"}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected exit 0 for text eval, got %d (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "bugWronglyHealed: 0/") || !strings.Contains(out.String(), "macroF1=") {
		t.Fatalf("unexpected text output:\n%s", out.String())
	}
}

func TestEvalCLIConfigProfileAndSafetyGateFailure(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "assay.config.json")
	cfgJSON := `{
		"schemaVersion": "assay.config.v1",
		"providers": {
			"fast-mock": {
				"type": "ollama",
				"model": "qwen3.5:9b",
				"baseUrl": "http://127.0.0.1:11434"
			}
		},
		"roles": {
			"ROLE-05": { "primary": "fast-mock" }
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	router, resolved, err := buildEvalRouter(cfgPath, "fast-mock", nil)
	if err != nil || router == nil || resolved != "fast-mock" {
		t.Fatalf("buildEvalRouter unexpected: router=%v resolved=%q err=%v", router, resolved, err)
	}

	// Safety gate failure via injected unsafe router returns ExitTestFail (1).
	unsafeRouter := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RoleFailureTriager: {&cliEvalProvider{
				name:    "unsafe",
				content: `{"category":"UI_DRIFT","confidence":0.95,"summary":"Wrongly classified bug","citedEvidenceIds":["err#ASY-ASSERT-FAIL"],"isExpectationBroken":false,"recommendedNextAction":"heal"}`,
			}},
		},
		Budget: model.BudgetConfig{MaxTriagePerRun: 50},
	})

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps(
		[]string{"eval", "--suite", "golden", "--profile", "unsafe-test", "--json"},
		&out, &errBuf,
		Dependencies{EvalRouter: unsafeRouter},
	)
	if code != ExitTestFail {
		t.Fatalf("expected ExitTestFail (%d) when 0%% Bug-Wrongly-Healed gate fails, got %d (stderr=%s)", ExitTestFail, code, errBuf.String())
	}
	var failRep eval.Report
	if err := json.Unmarshal(out.Bytes(), &failRep); err != nil {
		t.Fatalf("unmarshal unsafe eval JSON: %v", err)
	}
	if failRep.Gates.BugWronglyHealedZero || failRep.Gates.AllPassed || failRep.Metrics.BugsWronglyHealed == 0 {
		t.Fatalf("expected bugWronglyHealedZero=false, got gates=%+v metrics=%+v", failRep.Gates, failRep.Metrics)
	}
}

func TestEvalCLIInvalidFlagsAndUnknownSuiteReturnConfigExit(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := ExecuteWithDeps([]string{"eval", "--suite", "nonexistent"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected ExitConfigOrInfra (%d) for unknown suite, got %d", ExitConfigOrInfra, code)
	}

	out.Reset()
	errBuf.Reset()
	if code := ExecuteWithDeps([]string{"eval", "--profile", "missing-config"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected ExitConfigOrInfra (%d) for --profile without --config, got %d", ExitConfigOrInfra, code)
	}
}

func TestEvalCLISuiteFilteringAndSoftGates(t *testing.T) {
	for _, tc := range []struct {
		suite    string
		minCases int
	}{
		{suite: eval.SuiteTriage, minCases: 28},
		{suite: eval.SuiteSoft, minCases: 12},
		{suite: eval.SuiteAll, minCases: 52},
	} {
		t.Run("suite_"+tc.suite, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := ExecuteWithDeps([]string{"eval", "--suite", tc.suite, "--json"}, &out, &errBuf, Dependencies{})
			if code != ExitOK {
				t.Fatalf("expected exit 0 for suite %s, got %d (stderr=%s)", tc.suite, code, errBuf.String())
			}
			var rep eval.Report
			if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
				t.Fatalf("unmarshal eval JSON: %v", err)
			}
			if rep.Suite != tc.suite || rep.Metrics.TotalCases < tc.minCases || !rep.Gates.AllPassed {
				t.Fatalf("unexpected suite %s report: metrics=%+v gates=%+v", tc.suite, rep.Metrics, rep.Gates)
			}
		})
	}

	t.Run("soft_gate_failure_returns_exit_1", func(t *testing.T) {
		badSoftRouter := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleAssertionJudge: {&cliEvalProvider{
					name:    "bad-soft",
					content: `{"verdict":"FAIL","confidence":0.95,"citedEvidenceIds":["snapshot_current"],"reasoning":"false positive"}`,
				}},
				model.RoleVisualVerifier: {&cliEvalProvider{
					name:    "bad-visual",
					content: `{"verdict":"FAIL","confidence":0.95,"regionBoxes":[],"citedDiffMetrics":["pixelDiffPct"],"reasoning":"false positive"}`,
				}},
			},
		})
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"eval", "--suite", "soft", "--profile", "bad-soft", "--json"}, &out, &errBuf, Dependencies{
			EvalRouter: badSoftRouter,
		})
		if code != ExitTestFail {
			t.Fatalf("expected ExitTestFail (%d) on Soft FP gate breach, got %d (stderr=%s)", ExitTestFail, code, errBuf.String())
		}
		var rep eval.Report
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal JSON: %v", err)
		}
		if rep.Gates.SoftFPPassed || rep.Gates.AllPassed {
			t.Fatalf("expected SoftFPPassed=false, got %+v", rep.Gates)
		}
	})
}
