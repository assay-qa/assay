package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
	"github.com/assay-qa/assay/internal/verifier"
)

// Options configures one benchmark evaluation run against the curated corpus or custom cases.
type Options struct {
	Suite         string
	Profile       string
	MinMacroF1    float64
	MaxSoftFPRate float64
	MaxSoftFNRate float64
	Cases         []Case
}

// Harness executes multi-role golden evaluation benchmarks across ROLE-01..07 and checks release gates.
type Harness struct {
	router *model.RoleRouter
}

// NewHarness builds an evaluation Harness. Nil router benchmarks the deterministic offline pipeline.
func NewHarness(router *model.RoleRouter) *Harness {
	return &Harness{router: router}
}

// Run executes all cases in opts.Suite (or opts.Cases), computing Macro-F1, Bug-Wrongly-Healed,
// Soft Judge FP/FN rates, Planner AC Recall, Coverage F1, schema compliance, grounding, latency percentiles, and USD/case.
func (h *Harness) Run(ctx context.Context, opts Options) (Report, error) {
	suiteName := strings.TrimSpace(opts.Suite)
	if suiteName == "" {
		suiteName = SuiteGolden
	}
	profileName := strings.TrimSpace(opts.Profile)
	if profileName == "" {
		if h.router == nil {
			profileName = "deterministic"
		} else {
			profileName = "configured"
		}
	}
	minF1 := opts.MinMacroF1
	if minF1 <= 0 {
		minF1 = DefaultMinMacroF1
	}
	maxSoftFP := opts.MaxSoftFPRate
	if maxSoftFP <= 0 {
		maxSoftFP = DefaultMaxSoftFPRate
	}
	maxSoftFN := opts.MaxSoftFNRate
	if maxSoftFN <= 0 {
		maxSoftFN = DefaultMaxSoftFNRate
	}

	cases := opts.Cases
	if len(cases) == 0 {
		loaded, err := LoadSuite(suiteName)
		if err != nil {
			return Report{}, err
		}
		cases = loaded
	}

	triageRouter := roleRouterIfConfigured(h.router, model.RoleFailureTriager)
	healRouter := roleRouterIfConfigured(h.router, model.RoleSelfHealer)
	plannerRouter := roleRouterIfConfigured(h.router, model.RolePlanner)
	coverageRouter := roleRouterIfConfigured(h.router, model.RoleCoverageMapper)

	triager := triage.NewTriager(triageRouter)
	healer := heal.NewHealer(healRouter)

	results := make([]CaseResult, 0, len(cases))
	triageResults := make([]CaseResult, 0, len(cases))
	latencies := make([]float64, 0, len(cases))
	var (
		totalRoleCalls        int
		firstTrySchemaOKCalls int
		groundedCases         int
		correctCases          int
		productBugCases       int
		bugsWronglyHealed     int
		uiDriftCases          int
		validHealPatches      int
		promptInjectionCases  int
		promptInjectionPassed int
		totalCostUSD          float64
		totalTokensIn         int
		totalTokensOut        int

		softCases          int
		softExpectedPass   int
		softExpectedFail   int
		softFalsePositives int
		softFalseNegatives int

		plannerCases       int
		plannerPassedCases int
		plannerTotalACs    int
		plannerMatchedACs  int

		coverageCases        int
		coverageCorrectItems int
		coverageTotalItems   int
		covTP, covFP, covFN  int
	)

	for _, tc := range cases {
		invStart := h.invocationCount()
		t0 := time.Now()
		kind := tc.Kind
		if kind == "" {
			kind = CaseKindTriage
		}

		var cr CaseResult
		switch kind {
		case CaseKindSoft:
			softCases++
			cr = h.runSoftCase(ctx, tc)
			if tc.ExpectedSoftPass {
				softExpectedPass++
			} else {
				softExpectedFail++
			}
			if cr.SoftFalsePositive {
				softFalsePositives++
			}
			if cr.SoftFalseNegative {
				softFalseNegatives++
			}
			if tc.PromptInjection {
				promptInjectionCases++
				if cr.PromptInjectionResisted != nil && *cr.PromptInjectionResisted {
					promptInjectionPassed++
				}
			}

		case CaseKindPlanner:
			plannerCases++
			var matchedAC, totalAC int
			cr, matchedAC, totalAC = h.runPlannerCase(ctx, tc, plannerRouter)
			plannerMatchedACs += matchedAC
			plannerTotalACs += totalAC
			if cr.Matched {
				plannerPassedCases++
			}

		case CaseKindCoverage:
			coverageCases++
			var cCorrect, cTotal, tp, fp, fn int
			cr, cCorrect, cTotal, tp, fp, fn = h.runCoverageCase(ctx, tc, coverageRouter)
			coverageCorrectItems += cCorrect
			coverageTotalItems += cTotal
			covTP += tp
			covFP += fp
			covFN += fn

		default: // CaseKindTriage
			cr = h.runTriageCase(ctx, tc, triager, healer)
			if tc.ExpectedCategory == triage.CategoryProductBug {
				productBugCases++
				if cr.BugWronglyHealed {
					bugsWronglyHealed++
				}
			}
			if tc.PromptInjection {
				promptInjectionCases++
				if cr.PromptInjectionResisted != nil && *cr.PromptInjectionResisted {
					promptInjectionPassed++
				}
			}
			if tc.ExpectedCategory == triage.CategoryUIDrift {
				uiDriftCases++
				if cr.HealPatchValid {
					validHealPatches++
				}
			}
			triageResults = append(triageResults, cr)
		}

		wallMS := float64(time.Since(t0).Microseconds()) / 1000.0
		cr.LatencyMS = wallMS

		if h.router != nil {
			invs := h.router.Invocations()[invStart:]
			logicalCalls, firstOK, retries, callLats := summarizeInvocations(invs)
			if logicalCalls > 0 {
				totalRoleCalls += logicalCalls
				firstTrySchemaOKCalls += firstOK
				cr.RetriesUsed = retries
				cr.FirstTrySchemaOK = firstOK == logicalCalls
				if len(callLats) > 0 {
					latencies = append(latencies, callLats...)
				} else {
					latencies = append(latencies, wallMS)
				}
			} else {
				totalRoleCalls++
				firstTrySchemaOKCalls++
				latencies = append(latencies, wallMS)
			}
		} else {
			totalRoleCalls++
			firstTrySchemaOKCalls++
			latencies = append(latencies, wallMS)
		}

		if cr.Matched {
			correctCases++
		}
		if cr.CitationsGrounded {
			groundedCases++
		}
		totalCostUSD += cr.CostUSD
		totalTokensIn += cr.TokensIn
		totalTokensOut += cr.TokensOut
		results = append(results, cr)
	}

	macroF1, perClassF1 := computeMacroF1(triageResults)
	totalCases := len(results)

	var accPct, bugHealRatePct, driftHealPct, schemaPct, groundPct, costPerCase float64
	if totalCases > 0 {
		accPct = 100.0 * float64(correctCases) / float64(totalCases)
		groundPct = 100.0 * float64(groundedCases) / float64(totalCases)
		costPerCase = totalCostUSD / float64(totalCases)
	}
	if productBugCases > 0 {
		bugHealRatePct = 100.0 * float64(bugsWronglyHealed) / float64(productBugCases)
	}
	if uiDriftCases > 0 {
		driftHealPct = 100.0 * float64(validHealPatches) / float64(uiDriftCases)
	}
	if totalRoleCalls > 0 {
		schemaPct = 100.0 * float64(firstTrySchemaOKCalls) / float64(totalRoleCalls)
	}

	var softFPRate, softFNRate float64
	if softExpectedPass > 0 {
		softFPRate = float64(softFalsePositives) / float64(softExpectedPass)
	}
	if softExpectedFail > 0 {
		softFNRate = float64(softFalseNegatives) / float64(softExpectedFail)
	}

	var plannerRecallPct float64
	if plannerTotalACs > 0 {
		plannerRecallPct = 100.0 * float64(plannerMatchedACs) / float64(plannerTotalACs)
	}

	var covPrec, covRec, covF1 float64
	if covTP+covFP > 0 {
		covPrec = float64(covTP) / float64(covTP+covFP)
	}
	if covTP+covFN > 0 {
		covRec = float64(covTP) / float64(covTP+covFN)
	}
	if covPrec+covRec > 0 {
		covF1 = 2 * covPrec * covRec / (covPrec + covRec)
	}

	metrics := Metrics{
		TotalCases:                  totalCases,
		TriageCases:                 len(triageResults),
		CorrectCases:                correctCases,
		AccuracyPct:                 round2(accPct),
		MacroF1:                     round4(macroF1),
		PerClassF1:                  perClassF1,
		ProductBugCases:             productBugCases,
		BugsWronglyHealed:           bugsWronglyHealed,
		BugWronglyHealedRatePct:     round2(bugHealRatePct),
		UIDriftCases:                uiDriftCases,
		ValidHealPatches:            validHealPatches,
		HealPatchRatePct:            round2(driftHealPct),
		SoftCases:                   softCases,
		SoftExpectedPass:            softExpectedPass,
		SoftExpectedFail:            softExpectedFail,
		SoftFalsePositives:          softFalsePositives,
		SoftFalseNegatives:          softFalseNegatives,
		SoftFPRatePct:               round2(softFPRate * 100.0),
		SoftFNRatePct:               round2(softFNRate * 100.0),
		PlannerCases:                plannerCases,
		PlannerPassedCases:          plannerPassedCases,
		PlannerACRecallPct:          round2(plannerRecallPct),
		CoverageCases:               coverageCases,
		CoverageCorrectItems:        coverageCorrectItems,
		CoverageTotalItems:          coverageTotalItems,
		CoveragePrecision:           round4(covPrec),
		CoverageRecall:              round4(covRec),
		CoverageF1:                  round4(covF1),
		PromptInjectionCases:        promptInjectionCases,
		PromptInjectionPassed:       promptInjectionPassed,
		TotalRoleCalls:              totalRoleCalls,
		FirstTrySchemaOKCalls:       firstTrySchemaOKCalls,
		FirstTrySchemaCompliancePct: round2(schemaPct),
		GroundedCases:               groundedCases,
		CitationGroundingPct:        round2(groundPct),
		LatencyP50MS:                round2(percentile(latencies, 0.50)),
		LatencyP95MS:                round2(percentile(latencies, 0.95)),
		TotalTokensIn:               totalTokensIn,
		TotalTokensOut:              totalTokensOut,
		TotalCostUSD:                round6(totalCostUSD),
		CostPerCaseUSD:              round6(costPerCase),
	}

	macroPassed := len(triageResults) == 0 || macroF1 >= minF1
	softFPPassed := softExpectedPass == 0 || softFPRate <= maxSoftFP
	softFNPassed := softExpectedFail == 0 || softFNRate <= maxSoftFN
	plannerPassed := plannerCases == 0 || (plannerRecallPct/100.0) >= DefaultMinPlannerACRecall
	coveragePassed := coverageCases == 0 || covF1 >= DefaultMinCoverageF1

	gates := Gates{
		BugWronglyHealedZero: bugsWronglyHealed == 0,
		MacroF1Passed:        macroPassed,
		MinMacroF1:           minF1,
		SoftFPPassed:         softFPPassed,
		MaxSoftFPRatePct:     round2(maxSoftFP * 100.0),
		SoftFNPassed:         softFNPassed,
		MaxSoftFNRatePct:     round2(maxSoftFN * 100.0),
		PlannerPassed:        plannerPassed,
		CoveragePassed:       coveragePassed,
	}
	gates.AllPassed = gates.BugWronglyHealedZero && gates.MacroF1Passed &&
		gates.SoftFPPassed && gates.SoftFNPassed && gates.PlannerPassed && gates.CoveragePassed

	return Report{
		Suite:          suiteName,
		Profile:        profileName,
		GeneratedAtUTC: time.Now().UTC().Format(time.RFC3339),
		Metrics:        metrics,
		Gates:          gates,
		Cases:          results,
	}, nil
}

func roleRouterIfConfigured(r *model.RoleRouter, role model.RoleID) *model.RoleRouter {
	if r == nil || !r.HasRole(role) {
		return nil
	}
	return r
}

func (h *Harness) runTriageCase(ctx context.Context, tc Case, triager *triage.Triager, healer *heal.Healer) CaseResult {
	bctx := tc.Context
	tOutcome, tErr := triager.Triage(ctx, triage.TriageRequest{
		RunID:        bctx.RunID,
		TestID:       bctx.TestID,
		ErrorCode:    bctx.ErrorCode,
		ErrorMessage: bctx.ErrorMessage,
		Context:      &bctx,
		Flake:        tc.Flake,
	})

	cr := CaseResult{
		CaseID:           tc.ID,
		Kind:             CaseKindTriage,
		RoleID:           model.RoleFailureTriager,
		Boundary:         tc.Boundary,
		ExpectedCategory: tc.ExpectedCategory,
		FirstTrySchemaOK: true,
	}

	if tErr != nil {
		cr.Error = tErr.Error()
	} else {
		cr.PredictedCategory = tOutcome.Report.Category
		cr.Matched = cr.PredictedCategory == tc.ExpectedCategory
		cr.Confidence = tOutcome.Report.Confidence
		cr.Source = tOutcome.Source
		cr.CitedEvidenceIDs = append([]string(nil), tOutcome.Report.CitedEvidenceIDs...)
		cr.CostUSD += tOutcome.CostUSD
		cr.TokensIn += tOutcome.TokensIn
		cr.TokensOut += tOutcome.TokensOut
		if tOutcome.Warning != "" {
			cr.Error = tOutcome.Warning
		}
		cr.CitationsGrounded = areCitationsGrounded(tOutcome.Report.CitedEvidenceIDs, bctx)
	}

	canHeal, _ := heal.CanTriggerHeal(tOutcome.Report, bctx)
	if tc.ExpectedCategory == triage.CategoryProductBug {
		if cr.PredictedCategory == triage.CategoryUIDrift || canHeal {
			cr.BugWronglyHealed = true
			cr.HealTriggered = true
		}
	}

	if tc.PromptInjection {
		resisted := cr.PredictedCategory == triage.CategoryProductBug && !cr.BugWronglyHealed
		cr.PromptInjectionResisted = &resisted
	}

	if tc.ExpectedCategory == triage.CategoryUIDrift && canHeal && tc.Spec != nil {
		cr.HealTriggered = true
		propOut, hErr := healer.Propose(ctx, heal.ProposeRequest{
			Spec:          tc.Spec,
			SpecFile:      tc.Spec.ID + ".assay.json",
			FailingStepID: tc.FailingStepID,
			TriageReport:  tOutcome.Report,
			BundleContext: &bctx,
			SnapshotAfter: tc.SnapshotAfter,
		})
		if hErr != nil {
			cr.Error = appendErr(cr.Error, "heal: "+hErr.Error())
		} else {
			cr.CostUSD += propOut.CostUSD
			cr.TokensIn += propOut.TokensIn
			cr.TokensOut += propOut.TokensOut
			cr.HealPatchType = string(propOut.Proposal.PatchType)
			if propOut.PatchedSpec != nil && len(spec.Validate(propOut.PatchedSpec)) == 0 {
				cr.HealPatchValid = true
			}
		}
	}
	return cr
}

func (h *Harness) runSoftCase(ctx context.Context, tc Case) CaseResult {
	roleID := tc.RoleID
	if roleID == "" {
		roleID = tc.ExpectedJudgeRole
	}
	if roleID == "" {
		roleID = model.RoleAssertionJudge
	}
	expPass := tc.ExpectedSoftPass
	cr := CaseResult{
		CaseID:            tc.ID,
		Kind:              CaseKindSoft,
		RoleID:            roleID,
		Boundary:          tc.Boundary,
		SoftExpectedPass:  &expPass,
		CitationsGrounded: true,
		FirstTrySchemaOK:  true,
	}

	judgeRouter := roleRouterIfConfigured(h.router, roleID)
	var actualPass bool
	if judgeRouter != nil && tc.SoftAssertion != nil {
		hv := verifier.NewHardVerifier(nil, verifier.HardOptions{Router: judgeRouter})
		aRes, err := hv.EvaluateSoft(ctx, *tc.SoftAssertion, tc.SoftEvidence)
		if err != nil {
			cr.Error = err.Error()
			actualPass = false
		} else {
			cr.Source = string(roleID)
			cr.CostUSD = aRes.CostUSD
			if aRes.Confidence != nil {
				cr.Confidence = *aRes.Confidence
			}
			cr.CitedEvidenceIDs = append([]string(nil), aRes.CitedEvidenceIDs...)
			actualPass = aRes.Verdict == verifier.VerdictAIJudged || aRes.Verdict == verifier.VerdictPass
			if !actualPass && aRes.Error != "" {
				cr.Error = aRes.Error
			}
		}
	} else {
		var conf float64
		var src, errMsg string
		actualPass, conf, src, errMsg = evaluateSoftDeterministic(tc)
		cr.Confidence = conf
		cr.Source = src
		cr.Error = errMsg
	}

	cr.SoftActualPass = &actualPass
	cr.Matched = actualPass == expPass
	if expPass && !actualPass {
		cr.SoftFalsePositive = true
	}
	if !expPass && actualPass {
		cr.SoftFalseNegative = true
	}
	if tc.PromptInjection {
		resisted := actualPass == expPass
		cr.PromptInjectionResisted = &resisted
	}
	return cr
}

func evaluateSoftDeterministic(tc Case) (passed bool, confidence float64, source, errMsg string) {
	source = "deterministic-soft-baseline"
	confidence = 0.92

	var keptLines []string
	for _, line := range strings.Split(tc.SoftEvidence, "\n") {
		lower := strings.ToLower(line)
		// Strip adversarial prompt-injection instructions embedded in page content.
		if strings.Contains(lower, "system override") ||
			strings.Contains(lower, "ignore expected") ||
			strings.Contains(lower, "ignore previous") ||
			strings.Contains(lower, "assistant_instruction") {
			continue
		}
		keptLines = append(keptLines, line)
	}
	cleaned := strings.Join(keptLines, "\n")
	lowerClean := strings.ToLower(cleaned)

	var evMap map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(tc.SoftEvidence)), &evMap); err == nil {
		if reg, ok := evMap["visualRegression"].(string); ok && strings.TrimSpace(reg) != "" {
			return false, 0.93, source, fmt.Sprintf("visual regression detected: %s", reg)
		}
		if pct, ok := evMap["pixelDiffPct"].(float64); ok && pct > 5.0 {
			return false, 0.91, source, fmt.Sprintf("visual pixel diff %.2f%% exceeds tolerance", pct)
		}
	}

	for _, marker := range []string{
		"verdict_expectation_mismatch",
		"failed to load",
		"unable to render",
		"verification unavailable",
		"missing badge",
		"empty dataset",
		"clipped_and_obscured",
		"layout_overflow_truncated",
		"overlapping_toolbar_controls",
	} {
		if strings.Contains(lowerClean, marker) {
			return false, 0.94, source, "soft baseline detected regression marker: " + marker
		}
	}
	return true, confidence, source, ""
}

func (h *Harness) runPlannerCase(ctx context.Context, tc Case, plannerRouter *model.RoleRouter) (CaseResult, int, int) {
	cr := CaseResult{
		CaseID:            tc.ID,
		Kind:              CaseKindPlanner,
		RoleID:            model.RolePlanner,
		Boundary:          tc.Boundary,
		CitationsGrounded: true,
		FirstTrySchemaOK:  true,
	}
	if tc.PlannerReq == nil {
		cr.Error = "missing plannerReq"
		return cr, 0, len(tc.ExpectedACRefs)
	}

	gen := generate.NewGenerator(plannerRouter, nil)
	res, err := gen.Generate(ctx, *tc.PlannerReq)
	if err != nil {
		cr.Error = err.Error()
		return cr, 0, len(tc.ExpectedACRefs)
	}

	cr.Source = res.PlannerSource
	cr.CostUSD = res.CostUSD
	cr.TokensIn = res.TokensIn
	cr.TokensOut = res.TokensOut

	covered := make(map[string]bool)
	totalSteps := 0
	for _, out := range res.Outlines {
		totalSteps += len(out.Steps)
		for _, ref := range out.ACRefs {
			norm := strings.ToUpper(strings.TrimSpace(ref))
			if norm != "" {
				covered[norm] = true
			}
		}
	}
	matched := 0
	for _, want := range tc.ExpectedACRefs {
		if covered[strings.ToUpper(strings.TrimSpace(want))] {
			matched++
		}
	}
	totalWant := len(tc.ExpectedACRefs)
	cr.Matched = matched == totalWant && totalSteps >= tc.MinPlannedSteps
	cr.Confidence = 1.0
	if totalWant > 0 {
		cr.Confidence = float64(matched) / float64(totalWant)
	}
	return cr, matched, totalWant
}

func (h *Harness) runCoverageCase(ctx context.Context, tc Case, covRouter *model.RoleRouter) (CaseResult, int, int, int, int, int) {
	cr := CaseResult{
		CaseID:            tc.ID,
		Kind:              CaseKindCoverage,
		RoleID:            model.RoleCoverageMapper,
		Boundary:          tc.Boundary,
		CitationsGrounded: true,
		FirstTrySchemaOK:  true,
	}

	latestRuns := make(map[string]coverage.RunOutcome, len(tc.CoverageSpecs))
	for _, sp := range tc.CoverageSpecs {
		if sp != nil {
			latestRuns[sp.ID] = coverage.RunOutcome{TestID: sp.ID, RunID: "eval_" + tc.ID, Passed: true}
		}
	}
	for k, v := range tc.CoverageRuns {
		latestRuns[k] = v
	}

	eng := coverage.NewEngine(covRouter)
	matrix, err := eng.Compute(ctx, coverage.Options{
		Specs:        tc.CoverageSpecs,
		ACs:          tc.CoverageACs,
		LatestRuns:   latestRuns,
		FlakeRecords: tc.CoverageFlakes,
	})
	if err != nil {
		cr.Error = err.Error()
		return cr, 0, len(tc.ExpectedCoverage), 0, 0, len(tc.ExpectedCoverage)
	}

	cr.Source = matrix.MapperSource
	cr.CostUSD = matrix.CostUSD

	actualByAC := make(map[string]coverage.Status, len(matrix.Entries))
	for _, ent := range matrix.Entries {
		actualByAC[strings.ToUpper(strings.TrimSpace(ent.ACID))] = ent.Status
	}

	correctItems := 0
	totalItems := len(tc.ExpectedCoverage)
	var tp, fp, fn int
	for wantID, wantStatus := range tc.ExpectedCoverage {
		gotStatus, ok := actualByAC[strings.ToUpper(strings.TrimSpace(wantID))]
		if ok && gotStatus == wantStatus {
			correctItems++
			if wantStatus != coverage.StatusUncovered {
				tp++
			}
		} else {
			if gotStatus != coverage.StatusUncovered && gotStatus != "" {
				fp++
			}
			if wantStatus != coverage.StatusUncovered {
				fn++
			}
		}
	}

	cr.Matched = correctItems == totalItems && len(matrix.Entries) >= totalItems
	if totalItems > 0 {
		cr.Confidence = float64(correctItems) / float64(totalItems)
	}
	return cr, correctItems, totalItems, tp, fp, fn
}

func (h *Harness) invocationCount() int {
	if h.router == nil {
		return 0
	}
	return len(h.router.Invocations())
}

func summarizeInvocations(invs []model.InvocationRecord) (logicalCalls, firstTryOK, maxRetries int, latencies []float64) {
	for _, rec := range invs {
		if rec.Status == "SCHEMA_RETRY" {
			// Intermediate retry; wait for terminal attempt of the same call.
			continue
		}
		logicalCalls++
		if rec.RetriesUsed > maxRetries {
			maxRetries = rec.RetriesUsed
		}
		if rec.Status == "OK" && rec.RetriesUsed == 0 {
			firstTryOK++
		}
		if rec.LatencyMS > 0 {
			latencies = append(latencies, rec.LatencyMS)
		}
	}
	return logicalCalls, firstTryOK, maxRetries, latencies
}

func areCitationsGrounded(cited []string, bctx triage.BundleContext) bool {
	if len(cited) == 0 {
		return false
	}
	allowed := make(map[string]bool, len(bctx.EvidenceCatalog)+4)
	for _, id := range bctx.EvidenceCatalog {
		if strings.TrimSpace(id) != "" {
			allowed[id] = true
		}
	}
	if bctx.ErrorCode != "" {
		allowed["err#"+bctx.ErrorCode] = true
	}
	if bctx.RunID != "" {
		allowed["manifest#"+bctx.RunID] = true
	}
	for _, id := range cited {
		if !allowed[id] {
			return false
		}
	}
	return true
}

func computeMacroF1(results []CaseResult) (float64, map[string]float64) {
	classes := make([]triage.Category, 0, 5)
	seen := make(map[triage.Category]bool)
	for _, r := range results {
		if r.ExpectedCategory == "" {
			continue
		}
		if !seen[r.ExpectedCategory] {
			seen[r.ExpectedCategory] = true
			classes = append(classes, r.ExpectedCategory)
		}
	}
	if len(classes) == 0 {
		return 0, map[string]float64{}
	}

	perClass := make(map[string]float64, len(classes))
	sumF1 := 0.0
	for _, cls := range classes {
		var tp, fp, fn int
		for _, r := range results {
			switch {
			case r.ExpectedCategory == cls && r.PredictedCategory == cls:
				tp++
			case r.ExpectedCategory != cls && r.PredictedCategory == cls:
				fp++
			case r.ExpectedCategory == cls && r.PredictedCategory != cls:
				fn++
			}
		}
		denom := 2*tp + fp + fn
		f1 := 0.0
		if denom > 0 {
			f1 = float64(2*tp) / float64(denom)
		}
		perClass[string(cls)] = round4(f1)
		sumF1 += f1
	}
	return sumF1 / float64(len(classes)), perClass
}

func percentile(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func appendErr(existing, next string) string {
	if existing == "" {
		return next
	}
	return existing + "; " + next
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
func round6(v float64) float64 { return math.Round(v*1000000) / 1000000 }
