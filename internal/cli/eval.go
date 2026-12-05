package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/assay-qa/assay/internal/eval"
	"github.com/assay-qa/assay/internal/model"
)

func runEval(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	suiteName := fs.String("suite", eval.SuiteGolden, "Evaluation suite name (golden|triage|soft|all)")
	profileName := fs.String("profile", "", "Optional named provider profile from --config (defaults to deterministic when no --config)")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI routing")
	minMacroF1 := fs.Float64("min-macro-f1", eval.DefaultMinMacroF1, "Minimum required Macro-F1 gate threshold")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "Usage: assay eval [--suite golden|triage|soft|all] [--profile <name>] [--config <path>] [--min-macro-f1 <float>] [--json]")
		return ExitConfigOrInfra
	}
	if *minMacroF1 <= 0 || *minMacroF1 > 1 {
		fmt.Fprintf(stderr, "eval: --min-macro-f1 must be in (0, 1], got %.4f\n", *minMacroF1)
		return ExitConfigOrInfra
	}

	router, resolvedProfile, err := buildEvalRouter(*configPath, *profileName, deps.EvalRouter)
	if err != nil {
		fmt.Fprintf(stderr, "eval: %v\n", err)
		return ExitConfigOrInfra
	}

	harness := eval.NewHarness(router)
	report, runErr := harness.Run(context.Background(), eval.Options{
		Suite:      strings.TrimSpace(*suiteName),
		Profile:    resolvedProfile,
		MinMacroF1: *minMacroF1,
	})
	if runErr != nil {
		fmt.Fprintf(stderr, "eval: %v\n", runErr)
		return ExitConfigOrInfra
	}

	if *jsonOut {
		if code := writeJSON(stdout, report); code != ExitOK {
			return code
		}
	} else {
		gateLabel := func(ok bool) string {
			if ok {
				return "PASS"
			}
			return "FAIL"
		}
		m := report.Metrics
		fmt.Fprintf(stdout, "EVAL suite=%s profile=%s cases=%d accuracy=%.2f%% macroF1=%.4f (min=%.2f [%s])\n",
			report.Suite, report.Profile, m.TotalCases, m.AccuracyPct, m.MacroF1, report.Gates.MinMacroF1, gateLabel(report.Gates.MacroF1Passed))
		fmt.Fprintf(stdout, "  bugWronglyHealed: %d/%d (%.2f%%, 0%% gate [%s])\n",
			m.BugsWronglyHealed, m.ProductBugCases, m.BugWronglyHealedRatePct, gateLabel(report.Gates.BugWronglyHealedZero))
		fmt.Fprintf(stdout, "  schema1stTry: %.2f%% (%d/%d)  grounding: %.2f%% (%d/%d)  uiDriftHealValid: %d/%d\n",
			m.FirstTrySchemaCompliancePct, m.FirstTrySchemaOKCalls, m.TotalRoleCalls,
			m.CitationGroundingPct, m.GroundedCases, m.TotalCases,
			m.ValidHealPatches, m.UIDriftCases)
		if m.SoftCases > 0 {
			fmt.Fprintf(stdout, "  softJudge: %d cases  fp=%.2f%% (%d/%d <= %.2f%% [%s])  fn=%.2f%% (%d/%d <= %.2f%% [%s])\n",
				m.SoftCases, m.SoftFPRatePct, m.SoftFalsePositives, m.SoftExpectedPass, report.Gates.MaxSoftFPRatePct, gateLabel(report.Gates.SoftFPPassed),
				m.SoftFNRatePct, m.SoftFalseNegatives, m.SoftExpectedFail, report.Gates.MaxSoftFNRatePct, gateLabel(report.Gates.SoftFNPassed))
		}
		if m.PlannerCases > 0 || m.CoverageCases > 0 {
			fmt.Fprintf(stdout, "  plannerACRecall=%.2f%% (%d/%d [%s])  coverageF1=%.4f (%d/%d items [%s])\n",
				m.PlannerACRecallPct, m.PlannerPassedCases, m.PlannerCases, gateLabel(report.Gates.PlannerPassed),
				m.CoverageF1, m.CoverageCorrectItems, m.CoverageTotalItems, gateLabel(report.Gates.CoveragePassed))
		}
		fmt.Fprintf(stdout, "  latency: p50=%.2fms p95=%.2fms  cost: total=$%.6f ($%.6f/case)\n",
			m.LatencyP50MS, m.LatencyP95MS, m.TotalCostUSD, m.CostPerCaseUSD)
		for _, cr := range report.Cases {
			mark := "OK"
			if !cr.Matched || cr.BugWronglyHealed || !cr.CitationsGrounded {
				mark = "FAIL"
			}
			fmt.Fprintf(stdout, "  %-4s %-12s kind=%-8s role=%-7s matched=%v\n",
				mark, cr.CaseID, cr.Kind, cr.RoleID, cr.Matched)
		}
	}

	if !report.Gates.AllPassed {
		return ExitTestFail
	}
	return ExitOK
}

func buildEvalRouter(configPath, profile string, injected *model.RoleRouter) (*model.RoleRouter, string, error) {
	trimmedProfile := strings.TrimSpace(profile)
	trimmedCfg := strings.TrimSpace(configPath)

	if injected != nil {
		if trimmedProfile == "" {
			trimmedProfile = "injected"
		}
		return injected, trimmedProfile, nil
	}

	if trimmedCfg == "" {
		if trimmedProfile == "" || strings.EqualFold(trimmedProfile, "deterministic") {
			return nil, "deterministic", nil
		}
		return nil, "", fmt.Errorf("--profile %q requires --config <assay.config.json>", trimmedProfile)
	}

	cfg, err := model.LoadConfig(trimmedCfg)
	if err != nil {
		return nil, "", err
	}

	if trimmedProfile != "" && !strings.EqualFold(trimmedProfile, "default") {
		if _, ok := cfg.Providers[trimmedProfile]; !ok {
			return nil, "", fmt.Errorf("profile %q not found in config providers", trimmedProfile)
		}
		cloned := *cfg
		clonedRoles := make(map[model.RoleID]model.RoleRouteConfig, len(cfg.Roles)+2)
		for k, v := range cfg.Roles {
			clonedRoles[k] = v
		}
		clonedRoles[model.RolePlanner] = model.RoleRouteConfig{Primary: trimmedProfile}
		clonedRoles[model.RoleVisualVerifier] = model.RoleRouteConfig{Primary: trimmedProfile}
		clonedRoles[model.RoleAssertionJudge] = model.RoleRouteConfig{Primary: trimmedProfile}
		clonedRoles[model.RoleFailureTriager] = model.RoleRouteConfig{Primary: trimmedProfile}
		clonedRoles[model.RoleSelfHealer] = model.RoleRouteConfig{Primary: trimmedProfile}
		clonedRoles[model.RoleCoverageMapper] = model.RoleRouteConfig{Primary: trimmedProfile}
		cloned.Roles = clonedRoles

		router, bErr := model.BuildRouterFromConfig(&cloned)
		if bErr != nil {
			return nil, "", bErr
		}
		return router, trimmedProfile, nil
	}

	router, bErr := model.BuildRouterFromConfig(cfg)
	if bErr != nil {
		return nil, "", bErr
	}
	if trimmedProfile == "" {
		trimmedProfile = "default"
	}
	return router, trimmedProfile, nil
}
