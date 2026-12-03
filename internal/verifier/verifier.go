// Package verifier implements Hard deterministic and Soft AI assertion contracts (TSD-MOD-06).
package verifier

import (
	"context"

	"github.com/assay-qa/assay/internal/spec"
)

// DefaultSoftConfidenceThreshold requires Soft checks to score >= 0.80 to avoid NEEDS_REVIEW.
const DefaultSoftConfidenceThreshold = 0.80

// Verdict represents the outcome of a Hard or Soft assertion evaluation.
type Verdict string

const (
	VerdictPass        Verdict = "PASS"
	VerdictFail        Verdict = "FAIL"
	VerdictNeedsReview Verdict = "NEEDS_REVIEW"
	VerdictAIJudged    Verdict = "AI_JUDGED"
)

// RegionBox marks a visual bounding box highlighted by ROLE-03.
type RegionBox struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// AssertionResult captures pass/fail state, cited evidence, and LLM cost accounting.
type AssertionResult struct {
	AssertionID      string      `json:"assertionId"`
	Kind             string      `json:"kind,omitempty"`
	Mode             string      `json:"mode"`
	Verdict          Verdict     `json:"verdict"`
	Confidence       *float64    `json:"confidence,omitempty"`
	CitedEvidenceIDs []string    `json:"citedEvidenceIds,omitempty"`
	Reasoning        string      `json:"reasoning,omitempty"`
	JudgeRole        string      `json:"judgeRole,omitempty"`
	RegionBoxes      []RegionBox `json:"regionBoxes,omitempty"`
	Actual           string      `json:"actual,omitempty"`
	Expected         string      `json:"expected,omitempty"`
	Error            string      `json:"error,omitempty"`
	DurationMS       int64       `json:"durationMs,omitempty"`
	CostUSD          float64     `json:"costUsd"`
}

// Verifier evaluates deterministic Hard assertions first and Soft assertions only when explicitly enabled.
type Verifier interface {
	EvaluateHard(ctx context.Context, a spec.Assertion) (AssertionResult, error)
	EvaluateSoft(ctx context.Context, a spec.Assertion, boundedEvidence string) (AssertionResult, error)
}
