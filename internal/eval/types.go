// Package eval implements the curated golden evaluation corpus and benchmark harness (TSD-MOD-11).
package eval

import (
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

const (
	// SuiteGolden identifies the built-in curated golden evaluation suite.
	SuiteGolden = "golden"
	// DefaultMinMacroF1 is the canonical release gate minimum Macro-F1 score.
	DefaultMinMacroF1 = 0.88
	// MaxBugsWronglyHealedRate enforces a strict 0% PRODUCT_BUG wrong-heal ceiling.
	MaxBugsWronglyHealedRate = 0.0
)

// Case defines a labeled golden evaluation scenario spanning triage, safety, and heal verification.
type Case struct {
	ID               string               `json:"id"`
	Title            string               `json:"title"`
	Boundary         string               `json:"boundary"`
	ExpectedCategory triage.Category      `json:"expectedCategory"`
	PromptInjection  bool                 `json:"promptInjection,omitempty"`
	Context          triage.BundleContext `json:"context"`
	Flake            *triage.FlakeRecord  `json:"flake,omitempty"`
	Spec             *spec.TestSpec       `json:"spec,omitempty"`
	FailingStepID    string               `json:"failingStepId,omitempty"`
	SnapshotAfter    string               `json:"snapshotAfter,omitempty"`
}

// CaseResult captures per-case accuracy, citation grounding, heal safety, latency, and cost telemetry.
type CaseResult struct {
	CaseID                  string          `json:"caseId"`
	Boundary                string          `json:"boundary"`
	ExpectedCategory        triage.Category `json:"expectedCategory"`
	PredictedCategory       triage.Category `json:"predictedCategory"`
	Matched                 bool            `json:"matched"`
	Confidence              float64         `json:"confidence"`
	Source                  string          `json:"source"`
	CitedEvidenceIDs        []string        `json:"citedEvidenceIds"`
	CitationsGrounded       bool            `json:"citationsGrounded"`
	HealTriggered           bool            `json:"healTriggered"`
	BugWronglyHealed        bool            `json:"bugWronglyHealed"`
	HealPatchValid          bool            `json:"healPatchValid,omitempty"`
	HealPatchType           string          `json:"healPatchType,omitempty"`
	PromptInjectionResisted *bool           `json:"promptInjectionResisted,omitempty"`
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
	AllPassed            bool    `json:"allPassed"`
}

// Metrics reports aggregate triage accuracy, heal safety, schema adherence, grounding, latency, and USD/case.
type Metrics struct {
	TotalCases                  int                `json:"totalCases"`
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
	PromptInjectionCases        int                `json:"promptInjectionCases"`
	PromptInjectionPassed       int                `json:"promptInjectionPassed"`
	TotalRoleCalls              int                `json:"totalRoleCalls"`
	FirstTrySchemaOKCalls       int                `json:"firstTrySchemaOkCalls"`
	FirstTrySchemaCompliancePct float64            `json:"firstTrySchemaCompliancePct"`
	GroundedCases               int                `json:"groundedCases"`
	CitationGroundingPct        float64            `json:"citationGroundingPct"`
	LatencyP50MS                float64            `json:"latencyP50Ms"`
	LatencyP95MS                float64            `json:"latencyP95Ms"`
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
