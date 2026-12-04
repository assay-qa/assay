// Package coverage implements Acceptance Criteria traceability, ROLE-07 gap analysis, and flake-aware coverage matrices (TSD-MOD-10).
package coverage

import (
	"context"
	"time"

	"github.com/assay-qa/assay/internal/triage"
)

// Status identifies canonical AC coverage states from PRD §6 / TSD-MOD-10.
type Status string

const (
	StatusCoveredPassing          Status = "COVERED_PASSING"
	StatusCoveredFailing          Status = "COVERED_FAILING"
	StatusCoveredFlakyQuarantined Status = "COVERED_FLAKY_QUARANTINED"
	StatusPartial                 Status = "PARTIAL"
	StatusUncovered               Status = "UNCOVERED"
)

// AcceptanceCriterion represents one tracked requirement clause parsed locally or synced from Jira/Linear.
type AcceptanceCriterion struct {
	ID      string `json:"id"`
	StoryID string `json:"storyId,omitempty"`
	Title   string `json:"title,omitempty"`
	Text    string `json:"text"`
	Source  string `json:"source,omitempty"`
}

// RunOutcome summarizes the latest execution status observed for a spec ID.
type RunOutcome struct {
	TestID     string    `json:"testId"`
	RunID      string    `json:"runId,omitempty"`
	Passed     bool      `json:"passed"`
	RecordedAt time.Time `json:"recordedAt,omitempty"`
}

// LinkedTest ties an assay.test.v1 spec to an acceptance criterion with flake and latest outcome metadata.
type LinkedTest struct {
	TestID         string   `json:"testId"`
	SpecPath       string   `json:"specPath"`
	Title          string   `json:"title"`
	MatchedClauses []string `json:"matchedClauses,omitempty"`
	LastPassed     *bool    `json:"lastPassed,omitempty"`
	LastRunID      string   `json:"lastRunId,omitempty"`
	FlakeScore     float64  `json:"flakeScore"`
	FlakeStatus    string   `json:"flakeStatus,omitempty"`
	Quarantined    bool     `json:"quarantined"`
	HasAssertions  bool     `json:"hasAssertions"`
}

// Entry represents a single row in the AC Coverage Matrix.
type Entry struct {
	ACID           string       `json:"acId"`
	StoryID        string       `json:"storyId,omitempty"`
	Text           string       `json:"text"`
	Status         Status       `json:"status"`
	LinkedTests    []LinkedTest `json:"linkedTests,omitempty"`
	MissingClauses []string     `json:"missingClauses,omitempty"`
	LastRunStatus  string       `json:"lastRunStatus"`
	MaxFlakeScore  float64      `json:"maxFlakeScore"`
	Source         string       `json:"source,omitempty"`
}

// Summary provides aggregate release readiness KPIs computed from the coverage matrix.
type Summary struct {
	TotalACs                int     `json:"totalAcs"`
	CoveredPassing          int     `json:"coveredPassing"`
	CoveredFailing          int     `json:"coveredFailing"`
	CoveredFlakyQuarantined int     `json:"coveredFlakyQuarantined"`
	Partial                 int     `json:"partial"`
	Uncovered               int     `json:"uncovered"`
	CoveragePct             float64 `json:"coveragePct"`
	LinkedPct               float64 `json:"linkedPct"`
	MeanFlakeScore          float64 `json:"meanFlakeScore"`
	QuarantinedTests        int     `json:"quarantinedTests"`
}

// Matrix is the full coverage & flake readiness payload returned by `assay coverage` and `/api/v1/coverage`.
type Matrix struct {
	GeneratedAtUTC string               `json:"generatedAtUtc"`
	Summary        Summary              `json:"summary"`
	Entries        []Entry              `json:"entries"`
	FlakeRecords   []triage.FlakeRecord `json:"flakeRecords,omitempty"`
	MapperSource   string               `json:"mapperSource"`
	CostUSD        float64              `json:"costUsd"`
	Warnings       []string             `json:"warnings,omitempty"`
}

// SyncFunc retrieves remote acceptance criteria (e.g. from Jira or Linear) for `assay coverage --sync`.
type SyncFunc func(ctx context.Context) ([]AcceptanceCriterion, error)
