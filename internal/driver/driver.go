// Package driver defines the normalized execution contracts above agent-browser and agent-desktop (TSD-MOD-03).
package driver

import (
	"context"

	"github.com/assay-qa/assay/internal/spec"
)

// Target identifies which driver runtime owns a step.
type Target string

const (
	// TargetWeb routes commands to agent-browser (web / Electron CDP).
	TargetWeb Target = "web"
	// TargetDesktop routes commands to agent-desktop (OS AX / UIA / AT-SPI).
	TargetDesktop Target = "desktop"
)

// RetrySafety mirrors agent-desktop's disposition.retry safety classification (ADR-005).
type RetrySafety string

const (
	RetrySafe    RetrySafety = "safe"
	RetryUnsafe  RetrySafety = "unsafe"
	RetryUnknown RetrySafety = "unknown"
)

// Disposition reports delivery guarantees returned by driver adapters.
type Disposition struct {
	Delivery       string      `json:"delivery"`
	Retry          RetrySafety `json:"retry"`
	OutcomeUnknown bool        `json:"outcomeUnknown,omitempty"`
}

// ActionResult normalizes browser and desktop driver command outcomes.
type ActionResult struct {
	OK          bool        `json:"ok"`
	Snapshot    string      `json:"snapshot,omitempty"`
	ErrorCode   string      `json:"errorCode,omitempty"`
	ErrorMsg    string      `json:"errorMsg,omitempty"`
	Disposition Disposition `json:"disposition"`
	Artifacts   []string    `json:"artifacts,omitempty"`
}

// Driver abstracts web (agent-browser) and desktop (agent-desktop) execution adapters.
type Driver interface {
	Target() Target
	OpenSession(ctx context.Context, sessionID string) error
	ExecuteStep(ctx context.Context, step spec.Step) (ActionResult, error)
	Snapshot(ctx context.Context) (string, error)
	CloseSession(ctx context.Context, sessionID string) error
}
