// Package driver defines the normalized execution contracts above agent-browser and agent-desktop (TSD-MOD-03).
package driver

import (
	"context"
	"time"

	"github.com/assay-qa/assay/internal/spec"
)

// Target identifies which driver runtime owns a step.
type Target string

const (
	// TargetWeb routes commands to agent-browser (web / Electron CDP).
	TargetWeb Target = "web"
	// TargetDesktop routes commands to agent-desktop (OS AX / UIA / AT-SPI).
	TargetDesktop Target = "desktop"
	// TargetHybrid routes steps dynamically across DesktopDriver and BrowserDriver for hybrid-electron specs.
	TargetHybrid Target = "hybrid-electron"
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

// LocatorAttempt records a single locator resolution probe or action attempt (ADR-004).
type LocatorAttempt struct {
	Label  string `json:"label"`
	By     string `json:"by"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// ActionResult normalizes browser and desktop driver command outcomes.
type ActionResult struct {
	OK             bool             `json:"ok"`
	Snapshot       string           `json:"snapshot,omitempty"`
	ErrorCode      string           `json:"errorCode,omitempty"`
	ErrorMsg       string           `json:"errorMsg,omitempty"`
	Disposition    Disposition      `json:"disposition"`
	Artifacts      []string         `json:"artifacts,omitempty"`
	MatchedBy      string           `json:"matchedBy,omitempty"`
	MatchedLocator *spec.Locator    `json:"matchedLocator,omitempty"`
	Attempts       []LocatorAttempt `json:"attempts,omitempty"`
	DurationMS     int64            `json:"durationMs,omitempty"`
	Data           map[string]any   `json:"data,omitempty"`
}

// SessionConfig supplies pre-navigation containment, mocks, and runtime options for a driver session.
type SessionConfig struct {
	Env                  string             `json:"env,omitempty"`
	BaseURL              string             `json:"baseUrl,omitempty"`
	AllowedDomains       []string           `json:"allowedDomains,omitempty"`
	ActionPolicy         *ActionPolicy      `json:"actionPolicy,omitempty"`
	AuthProfile          string             `json:"authProfile,omitempty"`
	AuthStatePath        string             `json:"authStatePath,omitempty"`
	BrowserProfile       string             `json:"browserProfile,omitempty"`
	AuthMode             string             `json:"authMode,omitempty"`
	DeferAuthLoginToStep bool               `json:"deferAuthLoginToStep,omitempty"`
	AppName              string             `json:"appName,omitempty"`
	DesktopArgs     []string           `json:"desktopArgs,omitempty"`
	CleanupCloseApp bool               `json:"cleanupCloseApp,omitempty"`
	NetworkMocks    []spec.NetworkMock `json:"networkMocks,omitempty"`
	Headed          bool               `json:"headed,omitempty"`
	DefaultTimeout  time.Duration      `json:"defaultTimeout,omitempty"`
	ProbeTimeout    time.Duration      `json:"probeTimeout,omitempty"`
}

// NetworkRequest represents a captured browser network request returned by agent-browser.
type NetworkRequest struct {
	RequestID    string `json:"requestId,omitempty"`
	Method       string `json:"method,omitempty"`
	URL          string `json:"url,omitempty"`
	Status       *int   `json:"status,omitempty"`
	ResourceType string `json:"resourceType,omitempty"`
}

// ConsoleMessage represents a browser console entry returned by agent-browser.
type ConsoleMessage struct {
	Type  string `json:"type,omitempty"`
	Level string `json:"level,omitempty"`
	Text  string `json:"text,omitempty"`
}

// PageError represents an uncaught page error returned by agent-browser.
type PageError struct {
	Message string `json:"message,omitempty"`
	Stack   string `json:"stack,omitempty"`
}

// A11yViolation represents one accessibility rule violation returned by `agent-browser a11y --json`.
type A11yViolation struct {
	ID          string `json:"id,omitempty"`
	Impact      string `json:"impact,omitempty"`
	Description string `json:"description,omitempty"`
	Help        string `json:"help,omitempty"`
	Nodes       int    `json:"nodes,omitempty"`
}

// PixelDiffResult summarizes a `diff screenshot --baseline` comparison.
type PixelDiffResult struct {
	MismatchRatio    float64 `json:"mismatchRatio"`
	MismatchedPixels int     `json:"mismatchedPixels,omitempty"`
	DiffPath         string  `json:"diffPath,omitempty"`
	BaselinePath     string  `json:"baselinePath,omitempty"`
	CurrentPath      string  `json:"currentPath,omitempty"`
}

// Box captures element bounding coordinates in CSS pixels.
type Box struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// Driver abstracts web (agent-browser) and desktop (agent-desktop) execution adapters.
type Driver interface {
	Target() Target
	OpenSession(ctx context.Context, sessionID string) error
	ExecuteStep(ctx context.Context, step spec.Step) (ActionResult, error)
	Snapshot(ctx context.Context) (string, error)
	CloseSession(ctx context.Context, sessionID string) error
}

// ConfigurableSessionDriver is optionally implemented by drivers that accept pre-session configuration.
type ConfigurableSessionDriver interface {
	Driver
	ConfigureSession(cfg SessionConfig)
}

// MultiTargetDriver is implemented by hybrid drivers (e.g. HybridElectronBridge) that accept multiple step targets.
type MultiTargetDriver interface {
	Driver
	SupportsTarget(target Target) bool
}

// TraceEvent captures an individual timestamped event from `agent-desktop trace show`.
type TraceEvent struct {
	Event   string         `json:"event"`
	Command string         `json:"command,omitempty"`
	EpochMS float64        `json:"epochMs"`
	StepID  string         `json:"stepId,omitempty"`
	Raw     map[string]any `json:"raw,omitempty"`
}

// AlignedTraceEvent pairs a desktop trace event with its offset inside an ADR-010 external video recording.
type AlignedTraceEvent struct {
	Event         string  `json:"event"`
	EpochMS       float64 `json:"epochMs"`
	VideoOffsetMS float64 `json:"videoOffsetMs"`
	InBounds      bool    `json:"inBounds"`
}

// DesktopProbe exposes deterministic desktop OS accessibility queries used by the Hard verifier.
type DesktopProbe interface {
	WindowExists(ctx context.Context, appOrTitle string) (bool, error)
	SurfacePresent(ctx context.Context, surface string) (bool, error)
	NotificationText(ctx context.Context) (string, error)
}

// DesktopPropertyProbe extends DesktopProbe with element property queries (`desktop_prop`, TSD §5).
type DesktopPropertyProbe interface {
	DesktopProbe
	DesktopProperty(ctx context.Context, target spec.Target, property string) (string, error)
}

// WebProbe exposes deterministic browser state queries used by the Hard verifier (TSD-MOD-06).
type WebProbe interface {
	CurrentURL(ctx context.Context) (string, error)
	WaitForURL(ctx context.Context, pattern string, timeout time.Duration) (string, bool, error)
	ElementText(ctx context.Context, target spec.Target) (string, error)
	ElementVisible(ctx context.Context, target spec.Target) (bool, error)
	NetworkRequests(ctx context.Context, urlFilter, method string) ([]NetworkRequest, error)
	ConsoleMessages(ctx context.Context) ([]ConsoleMessage, error)
	PageErrors(ctx context.Context) ([]PageError, error)
	AbortedMockPatterns() []string
}

// ExtendedWebProbe exposes deterministic state, accessibility, and screenshot diff probes (TSD-MOD-06).
type ExtendedWebProbe interface {
	ElementEnabled(ctx context.Context, target spec.Target) (bool, error)
	ElementChecked(ctx context.Context, target spec.Target) (bool, error)
	A11yViolations(ctx context.Context) ([]A11yViolation, error)
	DiffScreenshot(ctx context.Context, baselinePath string, threshold float64) (PixelDiffResult, error)
}

// WebVitals captures Core Web Vitals and hydration timing metrics returned by `agent-browser vitals --json`.
type WebVitals struct {
	LCP  *float64 `json:"lcp,omitempty"`
	CLS  *float64 `json:"cls,omitempty"`
	TTFB *float64 `json:"ttfb,omitempty"`
	FCP  *float64 `json:"fcp,omitempty"`
	INP  *float64 `json:"inp,omitempty"`
}

// VitalsProbe exposes Core Web Vitals measurement for `vitals_threshold` Hard assertions (SRS-010).
type VitalsProbe interface {
	WebVitals(ctx context.Context) (WebVitals, error)
}
