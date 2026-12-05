// Package explore implements bounded read-only exploratory candidate discovery (PRD-021, SRS-025).
package explore

import (
	"context"
	"fmt"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/spec"
)

const (
	// DefaultMaxSteps caps navigation steps during bounded exploration (PRD-021).
	DefaultMaxSteps = 15
	// DefaultMaxDepth caps BFS link depth from startUrl (PRD-021).
	DefaultMaxDepth = 3
	// MaxAllowedSteps bounds caller-supplied --max-steps overrides.
	MaxAllowedSteps = 50
	// MaxAllowedDepth bounds caller-supplied --max-depth overrides.
	MaxAllowedDepth = 6
	// ErrCodeInvalidInput indicates invalid explore request parameters such as missing/malformed startUrl.
	ErrCodeInvalidInput = "ASY-VAL-001"
)

// ExploreDriver defines the read-only browser primitives required by Explorer (implemented by *driver.BrowserDriver).
type ExploreDriver interface {
	ConfigureSession(cfg driver.SessionConfig)
	OpenSession(ctx context.Context, sessionID string) error
	CloseSession(ctx context.Context, sessionID string) error
	ExecuteStep(ctx context.Context, step spec.Step) (driver.ActionResult, error)
	CompactSnapshot(ctx context.Context) (string, error)
	CurrentURL(ctx context.Context) (string, error)
}

// Error represents a structured validation or exploration failure.
type Error struct {
	Code    string `json:"errorCode"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Request configures one bounded read-only exploratory crawl.
type Request struct {
	StartURL       string   `json:"startUrl"`
	AllowedDomains []string `json:"allowedDomains"`
	MaxSteps       int      `json:"maxSteps,omitempty"`
	MaxDepth       int      `json:"maxDepth,omitempty"`
	OutDir         string   `json:"outDir,omitempty"`
	CompileDrafts  bool     `json:"compileDrafts,omitempty"`
}

// Landmark describes an interactive element observed on a discovered route.
type Landmark struct {
	Role        string `json:"role,omitempty"`
	Name        string `json:"name,omitempty"`
	TestID      string `json:"testId,omitempty"`
	Label       string `json:"label,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	CSS         string `json:"css,omitempty"`
	Href        string `json:"href,omitempty"`
}

// DiscoveredRoute summarizes a single visited allowlisted page.
type DiscoveredRoute struct {
	URL         string     `json:"url"`
	Path        string     `json:"path"`
	Depth       int        `json:"depth"`
	SourceLabel string     `json:"sourceLabel,omitempty"`
	Landmarks   []Landmark `json:"landmarks,omitempty"`
	Outbound    []string   `json:"outboundUrls,omitempty"`
}

// CandidateOutline represents a prioritized suggested E2E test candidate produced by exploration.
type CandidateOutline struct {
	ID            string               `json:"id"`
	Rank          int                  `json:"rank"`
	Priority      string               `json:"priority"`
	Score         int                  `json:"score"`
	Title         string               `json:"title"`
	Route         string               `json:"route"`
	Rationale     string               `json:"rationale"`
	Landmarks     []Landmark           `json:"landmarks,omitempty"`
	Outline       generate.TestOutline `json:"outline"`
	SuggestedPath string               `json:"suggestedPath,omitempty"`
	Spec          *spec.TestSpec       `json:"spec,omitempty"`
	SpecJSON      string               `json:"specJson,omitempty"`
	WrittenPath   string               `json:"writtenPath,omitempty"`
}

// Result captures the containment telemetry, discovered routes, and prioritized candidate outlines.
type Result struct {
	StartURL        string             `json:"startUrl"`
	AllowedDomains  []string           `json:"allowedDomains"`
	PolicyName      string             `json:"policyName"`
	MaxSteps        int                `json:"maxSteps"`
	MaxDepth        int                `json:"maxDepth"`
	StepsTaken      int                `json:"stepsTaken"`
	MaxDepthReached int                `json:"maxDepthReached"`
	StopReason      string             `json:"stopReason"`
	ExplorerSource  string             `json:"explorerSource"`
	Routes          []DiscoveredRoute  `json:"routes"`
	Candidates      []CandidateOutline `json:"candidates"`
	BlockedURLs     []string           `json:"blockedUrls,omitempty"`
	BlockedActions  []string           `json:"blockedActions,omitempty"`
	Warnings        []string           `json:"warnings,omitempty"`
	TokensIn        int                `json:"tokensIn,omitempty"`
	TokensOut       int                `json:"tokensOut,omitempty"`
	CostUSD         float64            `json:"costUsd"`
}
