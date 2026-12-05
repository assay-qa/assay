// Package eval implements the curated Multi-Role Golden Evaluation Corpus and benchmark harness (SRS §9, TSD §10.2, TSD-MOD-11).
package eval

import (
	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

const (
	// SuiteGolden identifies the full 52-case curated multi-role corpus (ROLE-01, 03, 04, 05, 06, 07).
	SuiteGolden = "golden"
	// SuiteTriage filters to ROLE-05/ROLE-06 triage & self-heal cases (web, desktop, hybrid-electron, prompt injection).
	SuiteTriage = "triage"
	// SuiteSoft filters to ROLE-03/ROLE-04 visual & semantic soft assertion judge cases.
	SuiteSoft = "soft"
	// SuiteAll includes all curated cases across every role.
	SuiteAll = "all"

	// DefaultMinMacroF1 is the canonical release gate minimum Macro-F1 score (SRS §9).
	DefaultMinMacroF1 = 0.88
	// MaxBugsWronglyHealedRate enforces a strict 0% PRODUCT_BUG wrong-heal ceiling.
	MaxBugsWronglyHealedRate = 0.0
	// DefaultMaxSoftFPRate enforces Soft Judge false positive rate <= 3%.
	DefaultMaxSoftFPRate = 0.03
	// DefaultMaxSoftFNRate enforces Soft Judge false negative rate <= 2%.
	DefaultMaxSoftFNRate = 0.02
	// DefaultMinPlannerACRecall enforces ROLE-01 AC recall >= 90%.
	DefaultMinPlannerACRecall = 0.90
	// DefaultMinCoverageF1 enforces ROLE-07 AC coverage F1 >= 0.85.
	DefaultMinCoverageF1 = 0.85

	CaseKindTriage   = "triage"
	CaseKindSoft     = "soft"
	CaseKindPlanner  = "planner"
	CaseKindCoverage = "coverage"
)

// Case defines a labeled golden evaluation scenario spanning triage, heal, soft judge, planner, and coverage roles.
type Case struct {
	ID              string       `json:"id"`
	Kind            string       `json:"kind,omitempty"`
	RoleID          model.RoleID `json:"roleId,omitempty"`
	Driver          string       `json:"driver,omitempty"`
	Title           string       `json:"title"`
	Boundary        string       `json:"boundary"`
	PromptInjection bool         `json:"promptInjection,omitempty"`

	// ROLE-05 / ROLE-06 triage & self-heal fields:
	ExpectedCategory triage.Category      `json:"expectedCategory,omitempty"`
	Context          triage.BundleContext `json:"context"`
	Flake            *triage.FlakeRecord  `json:"flake,omitempty"`
	Spec             *spec.TestSpec       `json:"spec,omitempty"`
	FailingStepID    string               `json:"failingStepId,omitempty"`
	SnapshotAfter    string               `json:"snapshotAfter,omitempty"`

	// ROLE-03 / ROLE-04 soft assertion judge fields:
	SoftAssertion     *spec.Assertion `json:"softAssertion,omitempty"`
	SoftEvidence      string          `json:"softEvidence,omitempty"`
	ExpectedSoftPass  bool            `json:"expectedSoftPass,omitempty"`
	ExpectedJudgeRole model.RoleID    `json:"expectedJudgeRole,omitempty"`

	// ROLE-01 planner fields:
	PlannerReq      *generate.Request `json:"plannerReq,omitempty"`
	ExpectedACRefs  []string          `json:"expectedAcRefs,omitempty"`
	MinPlannedSteps int               `json:"minPlannedSteps,omitempty"`

	// ROLE-07 coverage mapper fields:
	CoverageACs      []coverage.AcceptanceCriterion `json:"coverageAcs,omitempty"`
	CoverageSpecs    []*spec.TestSpec               `json:"coverageSpecs,omitempty"`
	CoverageRuns     map[string]coverage.RunOutcome `json:"coverageRuns,omitempty"`
	CoverageFlakes   []triage.FlakeRecord           `json:"coverageFlakes,omitempty"`
	ExpectedCoverage map[string]coverage.Status     `json:"expectedCoverage,omitempty"`
}

// CaseResult captures per-case accuracy, citation grounding, heal safety, soft FP/FN, planner/coverage, latency, and cost telemetry.
type CaseResult struct {
	CaseID                  string          `json:"caseId"`
	Kind                    string          `json:"kind"`
	RoleID                  model.RoleID    `json:"roleId,omitempty"`
	Boundary                string          `json:"boundary"`
	ExpectedCategory        triage.Category `json:"expectedCategory,omitempty"`
	PredictedCategory       triage.Category `json:"predictedCategory,omitempty"`
	Matched                 bool            `json:"matched"`
	Confidence              float64         `json:"confidence"`
	Source                  string          `json:"source"`
	CitedEvidenceIDs        []string        `json:"citedEvidenceIds,omitempty"`
	CitationsGrounded       bool            `json:"citationsGrounded"`
	HealTriggered           bool            `json:"healTriggered,omitempty"`
	BugWronglyHealed        bool            `json:"bugWronglyHealed,omitempty"`
	HealPatchValid          bool            `json:"healPatchValid,omitempty"`
	HealPatchType           string          `json:"healPatchType,omitempty"`
	PromptInjectionResisted *bool           `json:"promptInjectionResisted,omitempty"`
	SoftExpectedPass        *bool           `json:"softExpectedPass,omitempty"`
	SoftActualPass          *bool           `json:"softActualPass,omitempty"`
	SoftFalsePositive       bool            `json:"softFalsePositive,omitempty"`
	SoftFalseNegative       bool            `json:"softFalseNegative,omitempty"`
	FirstTrySchemaOK        bool            `json:"firstTrySchemaOk"`
	RetriesUsed             int             `json:"retriesUsed,omitempty"`
	LatencyMS               float64         `json:"latencyMs"`
	TokensIn                int             `json:"tokensIn,omitempty"`
	TokensOut               int             `json:"tokensOut,omitempty"`
	CostUSD                 float64         `json:"costUsd"`
	Error                   string          `json:"error,omitempty"`
}

// Gates summarizes pass/fail status against Assay's safety and quality thresholds.
type Gates struct {
	BugWronglyHealedZero bool    `json:"bugWronglyHealedZero"`
	MacroF1Passed        bool    `json:"macroF1Passed"`
	MinMacroF1           float64 `json:"minMacroF1"`
	SoftFPPassed         bool    `json:"softFpPassed"`
	MaxSoftFPRatePct     float64 `json:"maxSoftFpRatePct"`
	SoftFNPassed         bool    `json:"softFnPassed"`
	MaxSoftFNRatePct     float64 `json:"maxSoftFnRatePct"`
	PlannerPassed        bool    `json:"plannerPassed"`
	CoveragePassed       bool    `json:"coveragePassed"`
	AllPassed            bool    `json:"allPassed"`
}

// Metrics reports aggregate triage accuracy, heal safety, soft judge FP/FN, planner recall, coverage F1, schema adherence, grounding, latency, and USD/case.
type Metrics struct {
	TotalCases                  int                `json:"totalCases"`
	TriageCases                 int                `json:"triageCases"`
	CorrectCases                int                `json:"correctCases"`
	AccuracyPct                 float64            `json:"accuracyPct"`
	MacroF1                     float64            `json:"macroF1"`
	PerClassF1                  map[string]float64 `json:"perClassF1"`
	ProductBugCases             int                `json:"productBugCases"`
	BugsWronglyHealed           int                `json:"bugsWronglyHealed"`
	BugWronglyHealedRatePct     float64            `json:"bugWronglyHealedRatePct"`
	UIDriftCases                int                `json:"uiDriftCases"`
	ValidHealPatches            int                `json:"validHealPatches"`
	HealPatchRatePct            float64            `json:"healPatchRatePct"`
	SoftCases                   int                `json:"softCases"`
	SoftExpectedPass            int                `json:"softExpectedPass"`
	SoftExpectedFail            int                `json:"softExpectedFail"`
	SoftFalsePositives          int                `json:"softFalsePositives"`
	SoftFalseNegatives          int                `json:"softFalseNegatives"`
	SoftFPRatePct               float64            `json:"softFpRatePct"`
	SoftFNRatePct               float64            `json:"softFnRatePct"`
	PlannerCases                int                `json:"plannerCases"`
	PlannerPassedCases          int                `json:"plannerPassedCases"`
	PlannerACRecallPct          float64            `json:"plannerAcRecallPct"`
	CoverageCases               int                `json:"coverageCases"`
	CoverageCorrectItems        int                `json:"coverageCorrectItems"`
	CoverageTotalItems          int                `json:"coverageTotalItems"`
	CoveragePrecision           float64            `json:"coveragePrecision"`
	CoverageRecall              float64            `json:"coverageRecall"`
	CoverageF1                  float64            `json:"coverageF1"`
	PromptInjectionCases        int                `json:"promptInjectionCases"`
	PromptInjectionPassed       int                `json:"promptInjectionPassed"`
	TotalRoleCalls              int                `json:"totalRoleCalls"`
	FirstTrySchemaOKCalls       int                `json:"firstTrySchemaOkCalls"`
	FirstTrySchemaCompliancePct float64            `json:"firstTrySchemaCompliancePct"`
	GroundedCases               int                `json:"groundedCases"`
	CitationGroundingPct        float64            `json:"citationGroundingPct"`
	LatencyP50MS                float64            `json:"latencyP50Ms"`
	LatencyP95MS                float64            `json:"latencyP95Ms"`
	TotalTokensIn               int                `json:"totalTokensIn,omitempty"`
	TotalTokensOut              int                `json:"totalTokensOut,omitempty"`
	TotalCostUSD                float64            `json:"totalCostUsd"`
	CostPerCaseUSD              float64            `json:"costPerCaseUsd"`
}

// Report is the full structured benchmark artifact emitted by `assay eval`.
type Report struct {
	Suite          string       `json:"suite"`
	Profile        string       `json:"profile"`
	GeneratedAtUTC string       `json:"generatedAtUtc"`
	Metrics        Metrics      `json:"metrics"`
	Gates          Gates        `json:"gates"`
	Cases          []CaseResult `json:"cases"`
}
