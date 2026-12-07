// Package generate implements ROLE-01/ROLE-02 AC-to-TestSpec generation (PRD-002, ADR-004).
package generate

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
)

const (
	// ErrCodeEmptyInput indicates generation was invoked without AC text, PR diff, images, or outlines.
	ErrCodeEmptyInput = "ASY-VAL-001"
	// ErrCodeInvalidImage indicates an attached design/screenshot image failed validation.
	ErrCodeInvalidImage = "ASY-IMG-INVALID"
	// ErrCodeEphemeralLocator indicates a locator chain relied on an unresolved ephemeral @eN ref.
	ErrCodeEphemeralLocator = "ASY-GEN-EPHEMERAL"
	// ErrCodeInvalidSpec indicates the compiled TestSpec failed static assay.test.v1 validation.
	ErrCodeInvalidSpec = "ASY-SCHEMA-001"
	// MaxRole02StepAttempts is the bounded ROLE-02 retry budget per step before pausing for Pick Element takeover (SRS-003).
	MaxRole02StepAttempts = 3
)

// Error represents a structured error emitted by internal/generate.
type Error struct {
	Code    string `json:"errorCode"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// SnapshotNode represents a single interactive element parsed from a compact accessibility snapshot.
type SnapshotNode struct {
	Ref         string `json:"ref,omitempty"`
	Role        string `json:"role,omitempty"`
	Name        string `json:"name,omitempty"`
	TestID      string `json:"testId,omitempty"`
	Label       string `json:"label,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	CSS         string `json:"css,omitempty"`
	Hint        string `json:"hint,omitempty"`
	IsSecret    bool   `json:"isSecret,omitempty"`
}

// SnapshotSource captures compact interactive snapshots from a live target application.
type SnapshotSource interface {
	CaptureSnapshot(ctx context.Context, targetURL string) (string, []SnapshotNode, error)
}

// BrowserSnapshotSource captures live snapshots via `agent-browser --json --session ... snapshot -i -c`.
type BrowserSnapshotSource struct {
	Binary string
	Runner driver.CommandRunner
}

// NewBrowserSnapshotSource constructs a SnapshotSource backed by agent-browser.
func NewBrowserSnapshotSource(binary string) *BrowserSnapshotSource {
	return &BrowserSnapshotSource{
		Binary: binary,
		Runner: driver.DefaultCommandRunner,
	}
}

// CaptureSnapshot opens an ephemeral agent-browser session on targetURL, runs `snapshot -i -c`, and closes cleanly.
func (s *BrowserSnapshotSource) CaptureSnapshot(ctx context.Context, targetURL string) (string, []SnapshotNode, error) {
	if strings.TrimSpace(targetURL) == "" {
		return "", nil, fmt.Errorf("target URL is required for live browser snapshot capture")
	}
	bin := strings.TrimSpace(s.Binary)
	if bin == "" {
		bin = "agent-browser"
	}
	runCmd := s.Runner
	if runCmd == nil {
		runCmd = driver.DefaultCommandRunner
	}

	sessionID := fmt.Sprintf("gen_%d", time.Now().UnixNano())
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = runCmd(closeCtx, bin, []string{"--json", "--session", sessionID, "close"}, nil)
	}()

	openOut, err := runCmd(ctx, bin, []string{"--json", "--session", sessionID, "open", targetURL}, nil)
	if err != nil {
		return "", nil, fmt.Errorf("agent-browser open %s: %w", targetURL, err)
	}
	if openOut.ExitCode != 0 {
		msg := strings.TrimSpace(openOut.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(openOut.Stdout)
		}
		return "", nil, fmt.Errorf("agent-browser open %s exited %d: %s", targetURL, openOut.ExitCode, msg)
	}

	snapOut, err := runCmd(ctx, bin, []string{"--json", "--session", sessionID, "snapshot", "-i", "-c"}, nil)
	if err != nil {
		return "", nil, fmt.Errorf("agent-browser snapshot -i -c: %w", err)
	}
	if snapOut.ExitCode != 0 {
		msg := strings.TrimSpace(snapOut.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(snapOut.Stdout)
		}
		return "", nil, fmt.Errorf("agent-browser snapshot -i -c exited %d: %s", snapOut.ExitCode, msg)
	}

	raw := strings.TrimSpace(snapOut.Stdout)
	return raw, ParseCompactSnapshot(raw), nil
}

// ACItem represents one normalized acceptance criterion extracted from user input.
type ACItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// OutlineStep captures a single ROLE-01 planned step prior to locator compilation.
type OutlineStep struct {
	Intent     string           `json:"intent"`
	Action     string           `json:"action"`
	TargetHint string           `json:"targetHint,omitempty"`
	InputValue string           `json:"inputValue,omitempty"`
	Assertions []spec.Assertion `json:"assertions,omitempty"`
}

// TestOutline captures a ROLE-01 test outline linked to acceptance criteria IDs.
type TestOutline struct {
	Title  string        `json:"title"`
	ACRefs []string      `json:"acRefs"`
	Steps  []OutlineStep `json:"steps"`
}

// Request supplies inputs for ROLE-01 drafting and ROLE-02 compilation.
type Request struct {
	ACText        string                  `json:"acText,omitempty"`
	StoryID       string                  `json:"storyId,omitempty"`
	PRDiff        string                  `json:"prDiff,omitempty"`
	SourceKind    string                  `json:"sourceKind,omitempty"`
	URL           string                  `json:"url,omitempty"`
	Driver        string                  `json:"driver,omitempty"`
	SpecID        string                  `json:"specId,omitempty"`
	Title         string                  `json:"title,omitempty"`
	SelectedACIDs []string                `json:"selectedAcIds,omitempty"`
	Outlines      []TestOutline           `json:"outlines,omitempty"`
	DraftOnly     bool                    `json:"draftOnly,omitempty"`
	RawSnapshot         string                  `json:"rawSnapshot,omitempty"`
	SnapshotNodes       []SnapshotNode          `json:"snapshotNodes,omitempty"`
	Images              []model.ImageAttachment `json:"images,omitempty"`
	AllowManualTakeover bool                    `json:"allowManualTakeover,omitempty"`
}

// StepCompilationMeta captures ROLE-02 provenance and safety metadata for a compiled step.
type StepCompilationMeta struct {
	StepID           string  `json:"stepId"`
	Source           string  `json:"source"`
	Confidence       float64 `json:"confidence"`
	RequiresHeaded   bool    `json:"requiresHeaded"`
	Attempts         int     `json:"attempts,omitempty"`
	NeedsManualPick  bool    `json:"needsManualPick,omitempty"`
	ManualPickReason string  `json:"manualPickReason,omitempty"`
	Warning          string  `json:"warning,omitempty"`
}

// Result returns parsed ACs, drafted outlines, compiled assay.test.v1 spec, and telemetry.
type Result struct {
	ACs            []ACItem              `json:"acs"`
	Outlines       []TestOutline         `json:"outlines"`
	Spec           *spec.TestSpec        `json:"spec,omitempty"`
	SpecJSON       string                `json:"specJson,omitempty"`
	SuggestedPath  string                `json:"suggestedPath,omitempty"`
	PlannerSource  string                `json:"plannerSource"`
	CompilerSource string                `json:"compilerSource,omitempty"`
	StepMeta       []StepCompilationMeta `json:"stepMeta,omitempty"`
	Provider       string                `json:"provider,omitempty"`
	Model          string                `json:"model,omitempty"`
	TokensIn       int                   `json:"tokensIn,omitempty"`
	TokensOut      int                   `json:"tokensOut,omitempty"`
	CostUSD        float64               `json:"costUsd"`
	Warnings       []string              `json:"warnings,omitempty"`
}
