package driver

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/assay-qa/assay/internal/spec"
)

// ErrCodeDriverPolicy is the canonical Assay error code for containment and action policy denials (PRD-019).
const ErrCodeDriverPolicy = "ASY-DRV-POLICY"

// PolicyError represents a containment, domain allowlist, or action policy denial.
type PolicyError struct {
	Code    string
	Message string
}

func (e *PolicyError) Error() string {
	code := e.Code
	if code == "" {
		code = ErrCodeDriverPolicy
	}
	return fmt.Sprintf("%s: %s", code, e.Message)
}

// ActionPolicy defines pre-dispatch containment rules for web and desktop targets (PRD-019).
type ActionPolicy struct {
	Name                      string   `json:"name,omitempty"`
	ReadOnly                  bool     `json:"readOnly,omitempty"`
	AllowedActions            []string `json:"allowedActions,omitempty"`
	DeniedActions             []string `json:"deniedActions,omitempty"`
	BlockDestructiveShortcuts bool     `json:"blockDestructiveShortcuts,omitempty"`
	DeniedShortcuts           []string `json:"deniedShortcuts,omitempty"`
	RequireAllowedDomains     bool     `json:"requireAllowedDomains,omitempty"`
	ActionPolicyFile          string   `json:"actionPolicyFile,omitempty"`
}

var (
	productionDeniedActions = []string{
		"eval", "evaluate", "upload", "download", "flow_write",
		"fill", "type", "set_value", "select", "check", "uncheck",
		"click", "dblclick", "press", "hotkey", "shortcut",
	}
	readOnlyWebAllowedActions = map[string]bool{
		"open":       true,
		"navigate":   true,
		"goto":       true,
		"reload":     true,
		"back":       true,
		"forward":    true,
		"snapshot":   true,
		"scroll":     true,
		"wait":       true,
		"get":        true,
		"read":       true,
		"auth_login": true,
	}
	readOnlyDesktopAllowedActions = map[string]bool{
		"launch":         true,
		"launch_cdp":     true,
		"snapshot":       true,
		"switch_surface": true,
		"wait":           true,
		"trace_show":     true,
		"close_app":      true,
	}
	defaultDestructiveShortcuts = map[string]bool{
		"cmd+q":            true,
		"cmd+w":            true,
		"ctrl+w":           true,
		"alt+f4":           true,
		"cmd+delete":       true,
		"cmd+backspace":    true,
		"cmd+shift+delete": true,
		"alt+ctrl+delete":  true,
		"alt+cmd+esc":      true,
		"ctrl+shift+q":     true,
		"cmd+shift+q":      true,
	}
)

// IsProductionEnv returns true when env denotes a production deployment target.
func IsProductionEnv(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "production", "prod":
		return true
	default:
		return false
	}
}

// NormalizeAllowedDomains splits comma-separated entries, lowercases, trims, and deduplicates domains.
func NormalizeAllowedDomains(raw []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			d := strings.ToLower(strings.TrimSpace(part))
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// ProductionReadOnlyPolicy returns the built-in strict read-only policy applied under --env production.
func ProductionReadOnlyPolicy() *ActionPolicy {
	denied := append([]string(nil), productionDeniedActions...)
	return &ActionPolicy{
		Name:                      "production-read-only",
		ReadOnly:                  true,
		RequireAllowedDomains:     true,
		BlockDestructiveShortcuts: true,
		DeniedActions:             denied,
	}
}

// ParseActionPolicy resolves an --action-policy preset name, inline JSON object, or JSON file path.
func ParseActionPolicy(specStr string) (*ActionPolicy, error) {
	trimmed := strings.TrimSpace(specStr)
	if trimmed == "" {
		return nil, nil
	}

	switch strings.ToLower(trimmed) {
	case "read-only", "readonly", "production", "prod-read-only":
		return ProductionReadOnlyPolicy(), nil
	}

	var rawBytes []byte
	var sourceFile string
	if strings.HasPrefix(trimmed, "{") {
		rawBytes = []byte(trimmed)
	} else {
		cleaned := filepath.Clean(trimmed)
		b, err := os.ReadFile(cleaned)
		if err != nil {
			return nil, fmt.Errorf("%s: load --action-policy %q: %w", ErrCodeDriverPolicy, trimmed, err)
		}
		rawBytes = b
		sourceFile = cleaned
	}

	var pol ActionPolicy
	if err := json.Unmarshal(rawBytes, &pol); err != nil {
		return nil, fmt.Errorf("%s: parse --action-policy %q: %w", ErrCodeDriverPolicy, trimmed, err)
	}
	if strings.TrimSpace(pol.Name) == "" {
		if sourceFile != "" {
			pol.Name = filepath.Base(sourceFile)
		} else {
			pol.Name = "custom"
		}
	}
	if sourceFile != "" {
		pol.ActionPolicyFile = sourceFile
	}
	return &pol, nil
}

// EffectiveActionPolicy resolves the active ActionPolicy for SessionConfig, defaulting to ProductionReadOnlyPolicy under production.
func EffectiveActionPolicy(cfg SessionConfig) *ActionPolicy {
	if cfg.ActionPolicy != nil {
		return cfg.ActionPolicy
	}
	if IsProductionEnv(cfg.Env) {
		return ProductionReadOnlyPolicy()
	}
	return nil
}

// ValidateSessionContainment checks mandatory pre-session containment invariants such as production --allowed-domains and SRS-005 auth isolation.
func ValidateSessionContainment(cfg SessionConfig) *PolicyError {
	pol := EffectiveActionPolicy(cfg)
	requireDomains := IsProductionEnv(cfg.Env) || (pol != nil && pol.RequireAllowedDomains)
	if requireDomains && len(NormalizeAllowedDomains(cfg.AllowedDomains)) == 0 {
		return &PolicyError{
			Code:    ErrCodeDriverPolicy,
			Message: "--env production requires a non-empty --allowed-domains allowlist",
		}
	}
	if _, authErr := ResolveSessionAuth(cfg); authErr != nil {
		return authErr
	}
	return nil
}

// AuthStrategy identifies the resolved SRS-005 session authentication mechanism.
type AuthStrategy string

const (
	AuthStrategyNone      AuthStrategy = "none"
	AuthStrategyAuthLogin AuthStrategy = "auth_login"
	AuthStrategyState     AuthStrategy = "state"
)

// AuthResolution describes the selected authentication strategy and any policy guidance for SRS-005 parity.
type AuthResolution struct {
	Strategy       AuthStrategy `json:"strategy"`
	Profile        string       `json:"profile,omitempty"`
	StatePath      string       `json:"statePath,omitempty"`
	FellBackToAuth bool         `json:"fellBackToAuth,omitempty"`
	Guidance       string       `json:"guidance,omitempty"`
}

func looksLikeStateFilePath(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	return strings.HasSuffix(lower, ".json") || strings.Contains(trimmed, "/") || strings.Contains(trimmed, "\\")
}

// ResolveSessionAuth enforces SRS-005 auth profile isolation:
// agent-browser prohibits combining --allowed-domains with --state or --profile.
// When --allowed-domains is active, ResolveSessionAuth auto-selects vault `auth login` over `--state`
// when a vault authProfile is available, and returns actionable ASY-DRV-POLICY guidance on conflicts.
func ResolveSessionAuth(cfg SessionConfig) (AuthResolution, *PolicyError) {
	allowed := NormalizeAllowedDomains(cfg.AllowedDomains)
	hasAllowedDomains := len(allowed) > 0
	authProfile := strings.TrimSpace(cfg.AuthProfile)
	authState := strings.TrimSpace(cfg.AuthStatePath)
	browserProfile := strings.TrimSpace(cfg.BrowserProfile)
	mode := strings.ToLower(strings.TrimSpace(cfg.AuthMode))

	switch mode {
	case "", "auto", "auth-login", "auth_login", "vault", "state":
	default:
		return AuthResolution{}, &PolicyError{
			Code:    ErrCodeDriverPolicy,
			Message: fmt.Sprintf("unsupported authMode %q (expected auto, auth-login, vault, or state)", cfg.AuthMode),
		}
	}

	isVaultMode := mode == "auth-login" || mode == "auth_login" || mode == "vault"
	isStateMode := mode == "state"

	if hasAllowedDomains {
		if browserProfile != "" {
			return AuthResolution{}, &PolicyError{
				Code: ErrCodeDriverPolicy,
				Message: fmt.Sprintf(
					"browser profile %q (--profile) cannot be combined with --allowed-domains (%s); use a saved vault profile (`agent-browser auth save <name> --password-stdin`) with `environment.authProfile`, or omit --allowed-domains behind an OS/container egress firewall for SSO/MFA",
					browserProfile, strings.Join(allowed, ", "),
				),
			}
		}

		if authState != "" {
			if isStateMode {
				return AuthResolution{}, &PolicyError{
					Code: ErrCodeDriverPolicy,
					Message: fmt.Sprintf(
						"authMode=state (--state %q) conflicts with --allowed-domains (%s); agent-browser forbids mixing --state with domain allowlists. Switch to --auth-mode=auth-login with a vault `authProfile`, or omit --allowed-domains behind an OS/container egress firewall",
						authState, strings.Join(allowed, ", "),
					),
				}
			}
			if authProfile != "" && !looksLikeStateFilePath(authProfile) {
				return AuthResolution{
					Strategy:       AuthStrategyAuthLogin,
					Profile:        authProfile,
					FellBackToAuth: true,
					Guidance: fmt.Sprintf(
						"SRS-005 auth parity: --allowed-domains (%s) cannot combine with --state (%s); auto-selected fresh vault `auth login %s`. Ensure the login URL origin is included in --allowed-domains (for external IdP/SSO/MFA, run --auth-state inside an OS/container egress firewall without --allowed-domains).",
						strings.Join(allowed, ", "), authState, authProfile,
					),
				}, nil
			}
			return AuthResolution{}, &PolicyError{
				Code: ErrCodeDriverPolicy,
				Message: fmt.Sprintf(
					"authStatePath / --state (%q) cannot be combined with --allowed-domains (%s); configure a named vault `environment.authProfile` (`agent-browser auth save <name> --password-stdin`) for automatic `auth login`, or run --state inside an OS/container egress firewall without --allowed-domains",
					authState, strings.Join(allowed, ", "),
				),
			}
		}

		if authProfile != "" {
			if looksLikeStateFilePath(authProfile) || isStateMode {
				return AuthResolution{}, &PolicyError{
					Code: ErrCodeDriverPolicy,
					Message: fmt.Sprintf(
						"authProfile %q resolves to state restoration and conflicts with --allowed-domains (%s); use a named vault profile (`agent-browser auth save <name> --password-stdin`) for `auth login`, or omit --allowed-domains behind an OS/container egress firewall",
						authProfile, strings.Join(allowed, ", "),
					),
				}
			}
			return AuthResolution{
				Strategy: AuthStrategyAuthLogin,
				Profile:  authProfile,
				Guidance: fmt.Sprintf(
					"SRS-005 auth parity: using fresh vault `auth login %s` under --allowed-domains (%s) instead of --state; ensure the login page origin is in --allowed-domains.",
					authProfile, strings.Join(allowed, ", "),
				),
			}, nil
		}

		return AuthResolution{Strategy: AuthStrategyNone}, nil
	}

	// No --allowed-domains allowlist active.
	if isVaultMode {
		if authProfile == "" || looksLikeStateFilePath(authProfile) {
			return AuthResolution{}, &PolicyError{
				Code:    ErrCodeDriverPolicy,
				Message: "authMode=auth-login requires a named vault `authProfile` (not a .json state path)",
			}
		}
		return AuthResolution{Strategy: AuthStrategyAuthLogin, Profile: authProfile}, nil
	}

	if isStateMode {
		if authState != "" {
			return AuthResolution{Strategy: AuthStrategyState, StatePath: authState}, nil
		}
		if looksLikeStateFilePath(authProfile) {
			return AuthResolution{Strategy: AuthStrategyState, StatePath: authProfile}, nil
		}
		return AuthResolution{}, &PolicyError{
			Code:    ErrCodeDriverPolicy,
			Message: "authMode=state requires --auth-state / environment.authStatePath (or a .json state path)",
		}
	}

	if authState != "" {
		if authProfile != "" && !looksLikeStateFilePath(authProfile) {
			return AuthResolution{
				Strategy:  AuthStrategyState,
				StatePath: authState,
				Guidance:  fmt.Sprintf("SRS-005 auth parity: restoring encrypted --state %q (no --allowed-domains active); vault `authProfile` %q will be used automatically if --allowed-domains is enabled.", authState, authProfile),
			}, nil
		}
		return AuthResolution{Strategy: AuthStrategyState, StatePath: authState}, nil
	}

	if authProfile != "" {
		if looksLikeStateFilePath(authProfile) {
			return AuthResolution{Strategy: AuthStrategyState, StatePath: authProfile}, nil
		}
		return AuthResolution{Strategy: AuthStrategyAuthLogin, Profile: authProfile}, nil
	}

	return AuthResolution{Strategy: AuthStrategyNone}, nil
}

// ValidateURLAllowed checks whether rawURL satisfies an active domain allowlist (including wildcard subdomains).
func ValidateURLAllowed(rawURL string, allowedDomains []string) *PolicyError {
	allowed := NormalizeAllowedDomains(allowedDomains)
	if len(allowed) == 0 {
		return nil
	}
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return &PolicyError{
			Code:    ErrCodeDriverPolicy,
			Message: "empty URL blocked by allowedDomains containment",
		}
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return &PolicyError{
			Code:    ErrCodeDriverPolicy,
			Message: fmt.Sprintf("invalid URL %q blocked by allowedDomains containment: %v", rawURL, err),
		}
	}

	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	switch scheme {
	case "http", "https":
	case "":
		if strings.HasPrefix(trimmed, "/") {
			return nil
		}
		return &PolicyError{
			Code:    ErrCodeDriverPolicy,
			Message: fmt.Sprintf("URL %q without allowed origin blocked by allowedDomains containment", rawURL),
		}
	default:
		return &PolicyError{
			Code:    ErrCodeDriverPolicy,
			Message: fmt.Sprintf("URL scheme %q (%q) is blocked by allowedDomains containment", scheme, rawURL),
		}
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return &PolicyError{
			Code:    ErrCodeDriverPolicy,
			Message: fmt.Sprintf("URL %q has no host under allowedDomains containment", rawURL),
		}
	}

	for _, pat := range allowed {
		if domainPatternMatches(host, pat) {
			return nil
		}
	}
	return &PolicyError{
		Code:    ErrCodeDriverPolicy,
		Message: fmt.Sprintf("domain %q is not in allowedDomains allowlist (%s)", host, strings.Join(allowed, ", ")),
	}
}

func domainPatternMatches(host, pattern string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if pattern == "" {
		return false
	}
	if strings.HasPrefix(pattern, "*.") {
		root := strings.TrimPrefix(pattern, "*.")
		return host == root || strings.HasSuffix(host, "."+root)
	}
	if strings.HasPrefix(pattern, ".") {
		root := strings.TrimPrefix(pattern, ".")
		return host == root || strings.HasSuffix(host, "."+root)
	}
	return host == pattern
}

// ValidateStepPolicy enforces domain allowlist, read-only verb containment, denied/allowed actions, and destructive desktop shortcut guards prior to dispatch.
func ValidateStepPolicy(cfg SessionConfig, target Target, step spec.Step) *PolicyError {
	act := strings.ToLower(strings.TrimSpace(step.Action))

	if target == TargetWeb && (act == "open" || act == "navigate" || act == "goto") {
		if step.Input != nil && strings.TrimSpace(step.Input.URL) != "" {
			resolvedURL := substituteBaseURL(step.Input.URL, cfg.BaseURL)
			if pErr := ValidateURLAllowed(resolvedURL, cfg.AllowedDomains); pErr != nil {
				return pErr
			}
		}
	}

	pol := EffectiveActionPolicy(cfg)
	if pol == nil {
		return nil
	}

	policyName := pol.Name
	if policyName == "" {
		policyName = "action-policy"
	}

	if target == TargetDesktop && (pol.BlockDestructiveShortcuts || pol.ReadOnly) {
		if isShortcutAction(act) && step.Input != nil && strings.TrimSpace(step.Input.Value) != "" {
			if IsDestructiveDesktopShortcut(step.Input.Value, pol.DeniedShortcuts) {
				return &PolicyError{
					Code:    ErrCodeDriverPolicy,
					Message: fmt.Sprintf("destructive desktop shortcut %q is blocked by action policy %q", step.Input.Value, policyName),
				}
			}
		}
	}

	for _, denied := range pol.DeniedActions {
		if strings.EqualFold(strings.TrimSpace(denied), act) {
			return &PolicyError{
				Code:    ErrCodeDriverPolicy,
				Message: fmt.Sprintf("action %q on %s target is denied by action policy %q", step.Action, target, policyName),
			}
		}
	}

	if len(pol.AllowedActions) > 0 {
		allowed := false
		for _, a := range pol.AllowedActions {
			if strings.EqualFold(strings.TrimSpace(a), act) {
				allowed = true
				break
			}
		}
		if !allowed {
			return &PolicyError{
				Code:    ErrCodeDriverPolicy,
				Message: fmt.Sprintf("action %q on %s target is not allowed by action policy %q", step.Action, target, policyName),
			}
		}
	}

	if pol.ReadOnly {
		switch target {
		case TargetWeb:
			if !readOnlyWebAllowedActions[act] {
				return &PolicyError{
					Code:    ErrCodeDriverPolicy,
					Message: fmt.Sprintf("mutating or eval web action %q is blocked in read-only mode (%s)", step.Action, policyName),
				}
			}
		case TargetDesktop:
			if !readOnlyDesktopAllowedActions[act] {
				return &PolicyError{
					Code:    ErrCodeDriverPolicy,
					Message: fmt.Sprintf("mutating desktop action %q is blocked in read-only mode (%s)", step.Action, policyName),
				}
			}
		}
	}

	return nil
}

func isShortcutAction(act string) bool {
	switch act {
	case "press", "hotkey", "shortcut", "key":
		return true
	default:
		return false
	}
}

// NormalizeShortcut canonicalizes modifier aliases and ordering so shortcut comparisons are deterministic.
func NormalizeShortcut(raw string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(raw)), "+")
	var mods []string
	var key string
	modSeen := make(map[string]bool)

	for _, p := range parts {
		tok := strings.TrimSpace(p)
		if tok == "" {
			continue
		}
		switch tok {
		case "command", "meta", "super", "cmd":
			if !modSeen["cmd"] {
				modSeen["cmd"] = true
				mods = append(mods, "cmd")
			}
		case "control", "ctrl":
			if !modSeen["ctrl"] {
				modSeen["ctrl"] = true
				mods = append(mods, "ctrl")
			}
		case "option", "opt", "alt":
			if !modSeen["alt"] {
				modSeen["alt"] = true
				mods = append(mods, "alt")
			}
		case "shift":
			if !modSeen["shift"] {
				modSeen["shift"] = true
				mods = append(mods, "shift")
			}
		case "del":
			key = "delete"
		case "bs":
			key = "backspace"
		case "escape":
			key = "esc"
		default:
			key = tok
		}
	}

	sort.Strings(mods)
	if key != "" {
		mods = append(mods, key)
	}
	return strings.Join(mods, "+")
}

// IsDestructiveDesktopShortcut reports whether raw matches a built-in destructive OS shortcut or extraDenied rule.
func IsDestructiveDesktopShortcut(raw string, extraDenied []string) bool {
	norm := NormalizeShortcut(raw)
	if norm == "" {
		return false
	}
	if defaultDestructiveShortcuts[norm] {
		return true
	}
	for _, extra := range extraDenied {
		if n := NormalizeShortcut(extra); n != "" && n == norm {
			return true
		}
	}
	return false
}
