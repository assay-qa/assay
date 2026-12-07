// Package spec implements loading and static validation for assay.test.v1 specs (TSD-MOD-02).
package spec

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// SchemaVersionV1 is the canonical schema identifier for Assay v1 test specs.
const SchemaVersionV1 = "assay.test.v1"

// TestSpec represents an intent-preserving Git-native Assay test specification.
type TestSpec struct {
	Schema      string       `json:"$schema,omitempty"`
	SchemaVer   string       `json:"schemaVersion"`
	ID          string       `json:"id"`
	Title       string       `json:"title"`
	Driver      string       `json:"driver"`
	Metadata    *Metadata    `json:"metadata,omitempty"`
	Environment *Environment `json:"environment,omitempty"`
	Steps       []Step       `json:"steps"`
	Budget      *Budget      `json:"budget,omitempty"`
}

// Metadata captures AC traceability links, ownership, tags, and read-only safety.
type Metadata struct {
	ACRefs       []string `json:"acRefs,omitempty"`
	Owner        string   `json:"owner,omitempty"`
	AuthoredBy   string   `json:"authoredBy,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	ReadOnlySafe bool     `json:"readOnlySafe,omitempty"`
}

// Environment defines target variables, domain containment, auth profiles, and mocks.
type Environment struct {
	BaseURLVar      string        `json:"baseUrlVar,omitempty"`
	AllowedDomains  []string      `json:"allowedDomains,omitempty"`
	AuthProfile     string        `json:"authProfile,omitempty"`
	AuthStatePath   string        `json:"authStatePath,omitempty"`
	AuthMode        string        `json:"authMode,omitempty"`
	AppName         string        `json:"appName,omitempty"`
	DesktopArgs     []string      `json:"desktopArgs,omitempty"`
	CleanupCloseApp bool          `json:"cleanupCloseApp,omitempty"`
	NetworkMocks    []NetworkMock `json:"networkMocks,omitempty"`
}

// NetworkMock defines deterministic pre-navigation request interception rules.
type NetworkMock struct {
	URLPattern    string   `json:"urlPattern"`
	Mode          string   `json:"mode"`
	ResourceTypes []string `json:"resourceTypes,omitempty"`
	Status        int      `json:"status,omitempty"`
	AllowOrigin   string   `json:"allowOrigin,omitempty"`
	Body          any      `json:"body,omitempty"`
}

// Step pairs mandatory plain-English intent with compiled actions, locators, and assertions.
type Step struct {
	ID             string      `json:"id"`
	Order          int         `json:"order"`
	Intent         string      `json:"intent"`
	DriverTarget   string      `json:"driverTarget"`
	Action         string      `json:"action"`
	Surface        string      `json:"surface,omitempty"`
	Target         *Target     `json:"target,omitempty"`
	Input          *StepInput  `json:"input,omitempty"`
	RequiresHeaded bool        `json:"requiresHeaded,omitempty"`
	TimeoutMS      int         `json:"timeoutMs,omitempty"`
	Assertions     []Assertion `json:"assertions,omitempty"`
}

// Target encodes a durable primary locator and ordered fallback chain (ADR-004).
type Target struct {
	Primary   Locator   `json:"primary"`
	Fallbacks []Locator `json:"fallbacks,omitempty"`
}

// Locator identifies an interactive web or native OS element without relying on ephemeral refs.
type Locator struct {
	By    string `json:"by"`
	Value string `json:"value,omitempty"`
	Role  string `json:"role,omitempty"`
	Name  string `json:"name,omitempty"`
	Exact *bool  `json:"exact,omitempty"`
}

// StepInput holds URL, text/secret value references, auth profile, or desktop launch options.
type StepInput struct {
	URL        string `json:"url,omitempty"`
	Value      string `json:"value,omitempty"`
	SecretRef  string `json:"secretRef,omitempty"`
	IsSecret   bool   `json:"isSecret,omitempty"`
	Profile    string `json:"profile,omitempty"`
	App        string `json:"app,omitempty"`
	WaitTreeMS int    `json:"waitTreeMs,omitempty"`
}

// Assertion defines a Hard deterministic check or explicitly flagged Soft AI check.
type Assertion struct {
	ID                  string   `json:"id"`
	Mode                string   `json:"mode"`
	Kind                string   `json:"kind"`
	Target              *Target  `json:"target,omitempty"`
	URLFilter           string   `json:"urlFilter,omitempty"`
	Method              string   `json:"method,omitempty"`
	Expected            any      `json:"expected,omitempty"`
	ACClauseID          string   `json:"acClauseId,omitempty"`
	ConfidenceThreshold *float64 `json:"confidenceThreshold,omitempty"`
}

// Budget configures per-test retry and timeout caps.
type Budget struct {
	MaxStepRetries int `json:"maxStepRetries,omitempty"`
	TimeoutMS      int `json:"timeoutMs,omitempty"`
}

// ValidationError describes a schema or structural violation tied to a JSON path.
type ValidationError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (e ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Path, e.Message)
}

var (
	validDrivers = map[string]bool{
		"web":             true,
		"desktop":         true,
		"hybrid-electron": true,
	}
	validDriverTargets = map[string]bool{
		"web":     true,
		"desktop": true,
	}
	validAssertionModes = map[string]bool{
		"hard": true,
		"soft": true,
	}
	validLocatorBys = map[string]bool{
		"testid":            true,
		"role":              true,
		"label":             true,
		"placeholder":       true,
		"native_id":         true,
		"desktop_role_name": true,
		"hint":              true,
		"css":               true,
		"xpath":             true,
		"text":              true,
	}
)

// LoadFile reads and decodes a JSON assay.test.v1 file from disk.
func LoadFile(path string) (*TestSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read spec %s: %w", path, err)
	}
	var s TestSpec
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse spec JSON %s: %w", path, err)
	}
	return &s, nil
}

// Validate checks structural, semantic, and safety invariants for an assay.test.v1 spec.
func Validate(s *TestSpec) []ValidationError {
	if s == nil {
		return []ValidationError{{Path: "/", Message: "spec cannot be nil"}}
	}
	var errs []ValidationError
	addErr := func(path, msg string) {
		errs = append(errs, ValidationError{Path: path, Message: msg})
	}

	if s.SchemaVer != SchemaVersionV1 {
		addErr("/schemaVersion", fmt.Sprintf("must be %q, got %q", SchemaVersionV1, s.SchemaVer))
	}
	if strings.TrimSpace(s.ID) == "" {
		addErr("/id", "id must be a non-empty string")
	}
	if strings.TrimSpace(s.Title) == "" {
		addErr("/title", "title must be a non-empty string")
	}
	if !validDrivers[s.Driver] {
		addErr("/driver", fmt.Sprintf("invalid driver %q (expected web, desktop, or hybrid-electron)", s.Driver))
	}
	if len(s.Steps) == 0 {
		addErr("/steps", "steps must contain at least one step")
	}

	seenSteps := make(map[string]bool, len(s.Steps))
	for i, step := range s.Steps {
		sp := fmt.Sprintf("/steps/%d", i)
		if strings.TrimSpace(step.ID) == "" {
			addErr(sp+"/id", "step id must be non-empty")
		} else if seenSteps[step.ID] {
			addErr(sp+"/id", fmt.Sprintf("duplicate step id %q", step.ID))
		} else {
			seenSteps[step.ID] = true
		}
		if step.Order < 1 {
			addErr(sp+"/order", "step order must be >= 1")
		}
		if strings.TrimSpace(step.Intent) == "" {
			addErr(sp+"/intent", "plain-English intent is mandatory")
		}
		if !validDriverTargets[step.DriverTarget] {
			addErr(sp+"/driverTarget", fmt.Sprintf("invalid driverTarget %q (expected web or desktop)", step.DriverTarget))
		}
		if strings.TrimSpace(step.Action) == "" {
			addErr(sp+"/action", "step action must be non-empty")
		}
		if step.Target != nil {
			validateTarget(sp+"/target", step.Target, addErr)
		}
		for j, a := range step.Assertions {
			ap := fmt.Sprintf("%s/assertions/%d", sp, j)
			if strings.TrimSpace(a.ID) == "" {
				addErr(ap+"/id", "assertion id must be non-empty")
			}
			if !validAssertionModes[a.Mode] {
				addErr(ap+"/mode", fmt.Sprintf("invalid assertion mode %q (expected hard or soft)", a.Mode))
			}
			if strings.TrimSpace(a.Kind) == "" {
				addErr(ap+"/kind", "assertion kind must be non-empty")
			}
			if a.ConfidenceThreshold != nil && (*a.ConfidenceThreshold <= 0 || *a.ConfidenceThreshold > 1) {
				addErr(ap+"/confidenceThreshold", "confidenceThreshold must be in (0, 1]")
			}
			if a.Target != nil {
				validateTarget(ap+"/target", a.Target, addErr)
			}
		}
	}

	if s.Budget != nil {
		if s.Budget.MaxStepRetries < 0 {
			addErr("/budget/maxStepRetries", "maxStepRetries must be >= 0")
		}
		if s.Budget.TimeoutMS < 0 {
			addErr("/budget/timeoutMs", "timeoutMs must be >= 0")
		}
	}

	return errs
}

func validateTarget(basePath string, t *Target, addErr func(string, string)) {
	if !validLocatorBys[t.Primary.By] {
		addErr(basePath+"/primary/by", fmt.Sprintf("unsupported locator strategy %q", t.Primary.By))
	}
	for k, fb := range t.Fallbacks {
		if !validLocatorBys[fb.By] {
			addErr(fmt.Sprintf("%s/fallbacks/%d/by", basePath, k), fmt.Sprintf("unsupported locator strategy %q", fb.By))
		}
	}
}
