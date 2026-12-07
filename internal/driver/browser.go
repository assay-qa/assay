package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/spec"
)

const (
	defaultBrowserBinary  = "agent-browser"
	defaultActionTimeout  = 25 * time.Second
	defaultProbeTimeout   = 2 * time.Second
	defaultCloseTimeout   = 10 * time.Second
	defaultCommandPadding = 10 * time.Second
)

// CommandOutput captures the raw stdout/stderr/exit status of a driver CLI invocation.
type CommandOutput struct {
	Stdout     string
	Stderr     string
	ExitCode   int
	DurationMS int64
	TimedOut   bool
}

// CommandRunner executes a CLI command so BrowserDriver can be unit-tested deterministically.
type CommandRunner func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error)

// DefaultCommandRunner invokes the host CLI binary via os/exec.
func DefaultCommandRunner(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	t0 := time.Now()
	err := cmd.Run()
	elapsed := time.Since(t0).Milliseconds()

	out := CommandOutput{
		Stdout:     strings.TrimSpace(stdout.String()),
		Stderr:     strings.TrimSpace(stderr.String()),
		DurationMS: elapsed,
		TimedOut:   errors.Is(ctx.Err(), context.DeadlineExceeded),
	}

	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			out.ExitCode = exitErr.ExitCode()
			return out, nil
		}
		if out.TimedOut {
			out.ExitCode = -1
			return out, nil
		}
		out.ExitCode = -1
		return out, err
	}
	return out, nil
}

// BrowserOption customizes BrowserDriver construction.
type BrowserOption func(*BrowserDriver)

// WithBinary overrides the agent-browser executable name or path.
func WithBinary(binary string) BrowserOption {
	return func(b *BrowserDriver) {
		if strings.TrimSpace(binary) != "" {
			b.binary = binary
		}
	}
}

// WithCommandRunner injects a custom CommandRunner (e.g., for deterministic unit tests).
func WithCommandRunner(runner CommandRunner) BrowserOption {
	return func(b *BrowserDriver) {
		if runner != nil {
			b.runner = runner
		}
	}
}

// WithDefaultTimeout overrides the default per-command timeout.
func WithDefaultTimeout(d time.Duration) BrowserOption {
	return func(b *BrowserDriver) {
		if d > 0 {
			b.cfg.DefaultTimeout = d
		}
	}
}

// WithProbeTimeout overrides the fast-fail timeout used for locator probes.
func WithProbeTimeout(d time.Duration) BrowserOption {
	return func(b *BrowserDriver) {
		if d > 0 {
			b.cfg.ProbeTimeout = d
		}
	}
}

// WithHeaded toggles headed browser execution.
func WithHeaded(headed bool) BrowserOption {
	return func(b *BrowserDriver) {
		b.cfg.Headed = headed
	}
}

// WithBrowserTransport attaches an optional fast polling transport (e.g. MCP stdio) with CLI fallback.
func WithBrowserTransport(t BrowserPollTransport) BrowserOption {
	return func(b *BrowserDriver) {
		b.pollTransport = t
		b.ownsTransport = false
	}
}

// WithBrowserMCPStdio enables optional `agent-browser mcp` stdio polling for read-only probes.
func WithBrowserMCPStdio(enabled bool) BrowserOption {
	return func(b *BrowserDriver) {
		b.enableMCP = enabled
	}
}

// BrowserDriver wraps `agent-browser --json --session <id>` (TSD-MOD-03).
type BrowserDriver struct {
	mu                sync.RWMutex
	binary            string
	runner            CommandRunner
	sessionID         string
	cfg               SessionConfig
	abortedPatterns   []string
	authResolution    AuthResolution
	pollTransport     BrowserPollTransport
	enableMCP         bool
	ownsTransport     bool
	fastHits          int64
	cliFallbacks      int64
	lastFallbackError string
}

// NewBrowserDriver constructs a BrowserDriver with safe defaults.
func NewBrowserDriver(opts ...BrowserOption) *BrowserDriver {
	b := &BrowserDriver{
		binary: defaultBrowserBinary,
		runner: DefaultCommandRunner,
		cfg: SessionConfig{
			DefaultTimeout: defaultActionTimeout,
			ProbeTimeout:   defaultProbeTimeout,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	if b.pollTransport == nil && b.enableMCP {
		b.pollTransport = NewMCPStdioTransport(b.binary)
		b.ownsTransport = true
	}
	return b
}

// TransportStats returns fast-path MCP hit and CLI fallback telemetry (SRS-008).
func (b *BrowserDriver) TransportStats() TransportStats {
	b.mu.RLock()
	defer b.mu.RUnlock()
	name := "cli"
	if b.pollTransport != nil {
		name = b.pollTransport.Name()
	}
	return TransportStats{
		Transport:         name,
		FastHits:          b.fastHits,
		CLIFallbacks:      b.cliFallbacks,
		LastFallbackError: b.lastFallbackError,
	}
}

func (b *BrowserDriver) tryMCPPoll(ctx context.Context, tool string, params map[string]any, timeout time.Duration) (map[string]any, bool) {
	b.mu.RLock()
	tr := b.pollTransport
	sid := b.sessionID
	b.mu.RUnlock()
	if tr == nil {
		return nil, false
	}
	pollCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		pollCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	data, err := tr.Call(pollCtx, sid, tool, params)
	if err != nil {
		b.mu.Lock()
		b.cliFallbacks++
		b.lastFallbackError = err.Error()
		b.mu.Unlock()
		return nil, false
	}
	b.mu.Lock()
	b.fastHits++
	b.mu.Unlock()
	return data, true
}

// Target identifies this driver as the web adapter.
func (b *BrowserDriver) Target() Target {
	return TargetWeb
}

// ConfigureSession sets pre-navigation containment, network mocks, and base URL configuration.
func (b *BrowserDriver) ConfigureSession(cfg SessionConfig) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cfg.DefaultTimeout <= 0 {
		if b.cfg.DefaultTimeout > 0 {
			cfg.DefaultTimeout = b.cfg.DefaultTimeout
		} else {
			cfg.DefaultTimeout = defaultActionTimeout
		}
	}
	if cfg.ProbeTimeout <= 0 {
		if b.cfg.ProbeTimeout > 0 {
			cfg.ProbeTimeout = b.cfg.ProbeTimeout
		} else {
			cfg.ProbeTimeout = defaultProbeTimeout
		}
	}
	b.cfg = cfg
}

// AbortedMockPatterns returns the URL patterns registered with mode="abort" in this session.
func (b *BrowserDriver) AbortedMockPatterns() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]string, len(b.abortedPatterns))
	copy(out, b.abortedPatterns)
	return out
}

// ConnectCDP attaches agent-browser to an already-launched Chromium/Electron DevTools port.
func (b *BrowserDriver) ConnectCDP(ctx context.Context, sessionID string, port int) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("sessionID must be non-empty")
	}
	if port <= 0 {
		return fmt.Errorf("cdp port must be > 0 (got %d)", port)
	}

	b.mu.Lock()
	cfg := b.cfg
	allowedDomains := NormalizeAllowedDomains(b.cfg.AllowedDomains)
	if pErr := ValidateSessionContainment(cfg); pErr != nil {
		b.mu.Unlock()
		return pErr
	}
	b.sessionID = sessionID
	mocks := append([]spec.NetworkMock(nil), b.cfg.NetworkMocks...)
	timeout := b.cfg.DefaultTimeout
	b.abortedPatterns = nil
	b.mu.Unlock()

	res, out, err := b.runCLI(ctx, []string{"connect", strconv.Itoa(port)}, timeout, allowedDomains)
	if err != nil {
		return fmt.Errorf("connect cdp port %d (session %q): %w", port, sessionID, err)
	}
	if !res.ok(out) {
		return fmt.Errorf("connect cdp port %d (session %q) failed: %s", port, sessionID, res.errorMessage(out))
	}
	return b.registerNetworkMocks(ctx, mocks, timeout)
}

// AuthResolution returns the SRS-005 auth strategy resolved for the current session.
func (b *BrowserDriver) AuthResolution() AuthResolution {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.authResolution
}

// OpenSession launches an isolated agent-browser session on about:blank with allowedDomains, auth isolation, and networkMocks.
func (b *BrowserDriver) OpenSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("sessionID must be non-empty")
	}

	b.mu.Lock()
	cfg := b.cfg
	allowedDomains := NormalizeAllowedDomains(b.cfg.AllowedDomains)
	if pErr := ValidateSessionContainment(cfg); pErr != nil {
		b.mu.Unlock()
		return pErr
	}
	authRes, _ := ResolveSessionAuth(cfg)
	b.authResolution = authRes
	b.sessionID = sessionID
	mocks := append([]spec.NetworkMock(nil), b.cfg.NetworkMocks...)
	timeout := b.cfg.DefaultTimeout
	deferAuthLogin := cfg.DeferAuthLoginToStep
	browserProfile := strings.TrimSpace(cfg.BrowserProfile)
	b.abortedPatterns = nil
	b.mu.Unlock()

	openArgs := []string{"open"}
	if authRes.Strategy == AuthStrategyState && authRes.StatePath != "" {
		openArgs = append([]string{"--state", authRes.StatePath}, openArgs...)
	} else if browserProfile != "" {
		openArgs = append([]string{"--profile", browserProfile}, openArgs...)
	}
	res, out, err := b.runCLI(ctx, openArgs, timeout, allowedDomains)
	if err != nil {
		return fmt.Errorf("open session %q: %w", sessionID, err)
	}
	if !res.ok(out) {
		return fmt.Errorf("open session %q failed: %s", sessionID, res.errorMessage(out))
	}
	if err := b.registerNetworkMocks(ctx, mocks, timeout); err != nil {
		return err
	}
	if authRes.Strategy == AuthStrategyAuthLogin && authRes.Profile != "" && !deferAuthLogin {
		loginRes, loginOut, loginErr := b.runCLI(ctx, []string{"auth", "login", authRes.Profile}, timeout, nil)
		if loginErr != nil {
			return fmt.Errorf("auth login %q (session %q): %w", authRes.Profile, sessionID, loginErr)
		}
		if !loginRes.ok(loginOut) {
			return fmt.Errorf("auth login %q (session %q) failed: %s", authRes.Profile, sessionID, loginRes.errorMessage(loginOut))
		}
	}
	return nil
}

func (b *BrowserDriver) registerNetworkMocks(ctx context.Context, mocks []spec.NetworkMock, timeout time.Duration) error {
	var aborted []string
	for _, m := range mocks {
		routeArgs := []string{"network", "route", m.URLPattern}
		switch m.Mode {
		case "abort":
			routeArgs = append(routeArgs, "--abort")
			aborted = append(aborted, m.URLPattern)
		case "fulfill":
			bodyJSON := "{}"
			if m.Body != nil {
				switch v := m.Body.(type) {
				case string:
					bodyJSON = v
				default:
					raw, mErr := json.Marshal(v)
					if mErr != nil {
						return fmt.Errorf("marshal mock body for %s: %w", m.URLPattern, mErr)
					}
					bodyJSON = string(raw)
				}
			}
			routeArgs = append(routeArgs, "--body", bodyJSON)
			if m.AllowOrigin != "" {
				routeArgs = append(routeArgs, "--allow-origin", m.AllowOrigin)
			}
		default:
			return fmt.Errorf("unsupported networkMock mode %q for %s", m.Mode, m.URLPattern)
		}
		if len(m.ResourceTypes) > 0 {
			routeArgs = append(routeArgs, "--resource-type", strings.Join(m.ResourceTypes, ","))
		}

		rRes, rOut, rErr := b.runCLI(ctx, routeArgs, timeout, nil)
		if rErr != nil {
			return fmt.Errorf("register network mock %q: %w", m.URLPattern, rErr)
		}
		if !rRes.ok(rOut) {
			return fmt.Errorf("register network mock %q failed: %s", m.URLPattern, rRes.errorMessage(rOut))
		}
	}

	b.mu.Lock()
	b.abortedPatterns = aborted
	b.mu.Unlock()
	return nil
}

// CloseSession closes the active agent-browser session with a bounded timeout.
func (b *BrowserDriver) CloseSession(ctx context.Context, sessionID string) error {
	b.mu.RLock()
	activeSession := b.sessionID
	b.mu.RUnlock()

	if sessionID == "" {
		sessionID = activeSession
	}
	if sessionID == "" {
		return nil
	}

	b.mu.Lock()
	b.sessionID = sessionID
	b.mu.Unlock()

	b.mu.RLock()
	tr := b.pollTransport
	ownsTr := b.ownsTransport
	b.mu.RUnlock()
	if ownsTr && tr != nil {
		_ = tr.Close()
	}

	closeCtx, cancel := context.WithTimeout(ctx, defaultCloseTimeout)
	defer cancel()

	res, out, err := b.runCLI(closeCtx, []string{"close"}, defaultCloseTimeout, nil)
	if err != nil {
		return fmt.Errorf("close session %q: %w", sessionID, err)
	}
	if !res.ok(out) {
		return fmt.Errorf("close session %q failed: %s", sessionID, res.errorMessage(out))
	}
	return nil
}

// Snapshot captures the current interactive accessibility tree from agent-browser.
func (b *BrowserDriver) Snapshot(ctx context.Context) (string, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	if data, ok := b.tryMCPPoll(ctx, "browser_snapshot", map[string]any{"interactive": true}, timeout); ok {
		if snap, okStr := data["snapshot"].(string); okStr && snap != "" {
			return snap, nil
		}
		if len(data) > 0 {
			if encoded, mErr := json.Marshal(data); mErr == nil {
				return string(encoded), nil
			}
		}
	}

	res, out, err := b.runCLI(ctx, []string{"snapshot", "-i"}, timeout, nil)
	if err != nil {
		return "", err
	}
	if !res.ok(out) {
		return "", fmt.Errorf("snapshot failed: %s", res.errorMessage(out))
	}
	if snap, ok := res.Data["snapshot"].(string); ok && snap != "" {
		return snap, nil
	}
	return out.Stdout, nil
}

// ExecuteStep executes one spec.Step deterministically using multi-locator fallback (ADR-004) and safe-retry guards (ADR-005).
func (b *BrowserDriver) ExecuteStep(ctx context.Context, step spec.Step) (ActionResult, error) {
	t0 := time.Now()
	b.mu.RLock()
	cfg := b.cfg
	b.mu.RUnlock()

	if pErr := ValidateStepPolicy(cfg, TargetWeb, step); pErr != nil {
		return ActionResult{
			OK:          false,
			ErrorCode:   ErrCodeDriverPolicy,
			ErrorMsg:    pErr.Message,
			Disposition: Disposition{Delivery: "rejected", Retry: RetryUnsafe},
			Data:        map[string]any{"upstreamCode": "POLICY_DENIED"},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	}

	stepTimeout := cfg.DefaultTimeout
	if step.TimeoutMS > 0 {
		stepTimeout = time.Duration(step.TimeoutMS) * time.Millisecond
	}

	act := strings.ToLower(strings.TrimSpace(step.Action))
	switch act {
	case "open", "navigate", "goto":
		if step.Input == nil || strings.TrimSpace(step.Input.URL) == "" {
			return ActionResult{
				OK:          false,
				ErrorCode:   "ASY-SCHEMA-001",
				ErrorMsg:    fmt.Sprintf("step %s action %q requires input.url", step.ID, step.Action),
				Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
				DurationMS:  time.Since(t0).Milliseconds(),
			}, nil
		}
		targetURL := substituteBaseURL(step.Input.URL, cfg.BaseURL)
		return b.execSimpleCommand(ctx, step.Action, []string{"open", targetURL}, stepTimeout, t0)

	case "auth_login":
		profile := cfg.AuthProfile
		if step.Input != nil {
			if strings.TrimSpace(step.Input.Profile) != "" {
				profile = strings.TrimSpace(step.Input.Profile)
			} else if strings.TrimSpace(step.Input.Value) != "" {
				profile = strings.TrimSpace(step.Input.Value)
			}
		}
		if profile == "" {
			return ActionResult{
				OK:          false,
				ErrorCode:   "ASY-SCHEMA-001",
				ErrorMsg:    fmt.Sprintf("step %s action auth_login requires input.profile or environment.authProfile", step.ID),
				Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
				DurationMS:  time.Since(t0).Milliseconds(),
			}, nil
		}
		return b.execSimpleCommand(ctx, step.Action, []string{"auth", "login", profile}, stepTimeout, t0)

	case "reload", "back", "forward":
		return b.execSimpleCommand(ctx, step.Action, []string{act}, stepTimeout, t0)

	case "press":
		if step.Target == nil {
			if step.Input == nil || strings.TrimSpace(step.Input.Value) == "" {
				return ActionResult{
					OK:          false,
					ErrorCode:   "ASY-SCHEMA-001",
					ErrorMsg:    fmt.Sprintf("step %s action press requires input.value", step.ID),
					Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
					DurationMS:  time.Since(t0).Milliseconds(),
				}, nil
			}
			return b.execSimpleCommand(ctx, step.Action, []string{"press", step.Input.Value}, stepTimeout, t0)
		}

	case "wait":
		if step.Target == nil {
			waitMS := step.TimeoutMS
			if waitMS <= 0 && step.Input != nil {
				waitMS = step.Input.WaitTreeMS
			}
			if waitMS <= 0 && step.Input != nil && strings.TrimSpace(step.Input.Value) != "" {
				if parsed, err := strconv.Atoi(strings.TrimSpace(step.Input.Value)); err == nil {
					waitMS = parsed
				}
			}
			if waitMS <= 0 {
				waitMS = 500
			}
			return b.execSimpleCommand(ctx, step.Action, []string{"wait", strconv.Itoa(waitMS)}, stepTimeout, t0)
		}
	}

	if step.Target == nil {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-SCHEMA-001",
			ErrorMsg:    fmt.Sprintf("step %s action %q requires target", step.ID, step.Action),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	}

	inputVal, err := resolveStepInputValue(step.Input)
	if err != nil {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-SCHEMA-001",
			ErrorMsg:    err.Error(),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	}

	return b.resolveAndAct(ctx, step.Action, *step.Target, inputVal, stepTimeout, cfg.ProbeTimeout, t0)
}

func (b *BrowserDriver) execSimpleCommand(
	ctx context.Context,
	action string,
	args []string,
	timeout time.Duration,
	started time.Time,
) (ActionResult, error) {
	res, out, err := b.runCLI(ctx, args, timeout, nil)
	if err != nil {
		return ActionResult{}, err
	}
	if res.ok(out) {
		return ActionResult{
			OK:          true,
			Disposition: Disposition{Delivery: "delivered", Retry: RetrySafe},
			DurationMS:  time.Since(started).Milliseconds(),
			Data:        res.Data,
		}, nil
	}
	errMsg := res.errorMessage(out)
	code, disp := ClassifyDriverError(action, out.ExitCode, errMsg, out.TimedOut)
	return ActionResult{
		OK:          false,
		ErrorCode:   code,
		ErrorMsg:    errMsg,
		Disposition: disp,
		DurationMS:  time.Since(started).Milliseconds(),
		Data:        res.Data,
	}, nil
}

func (b *BrowserDriver) resolveAndAct(
	ctx context.Context,
	action string,
	target spec.Target,
	inputVal *string,
	stepTimeout time.Duration,
	probeTimeout time.Duration,
	started time.Time,
) (ActionResult, error) {
	chain := LocatorChain(target)
	attempts := make([]LocatorAttempt, 0, len(chain))

	var snapRefs []SnapshotRef
	snapLoaded := false
	ensureSnapshot := func() {
		if snapLoaded {
			return
		}
		snapLoaded = true
		if data, okMCP := b.tryMCPPoll(ctx, "browser_snapshot", map[string]any{"interactive": true}, probeTimeout); okMCP {
			snapRefs = parseSnapshotRefs(data)
			return
		}
		snapRes, snapOut, snapErr := b.runCLI(ctx, []string{"snapshot", "-i"}, probeTimeout, nil)
		if snapErr == nil && snapRes.ok(snapOut) {
			snapRefs = parseSnapshotRefs(snapRes.Data)
		}
	}

	for _, item := range chain {
		loc := item.Locator

		if cssSel, isCSS := LocatorToCSS(loc); isCSS {
			if len(chain) > 1 {
				cntRes, cntOut, cntErr := b.runCLI(ctx, []string{"get", "count", cssSel}, probeTimeout, nil)
				if cntErr != nil {
					return ActionResult{}, cntErr
				}
				if cntOut.TimedOut {
					code, disp := ClassifyDriverError("get", cntOut.ExitCode, cntRes.errorMessage(cntOut), true)
					attempts = append(attempts, LocatorAttempt{Label: item.Label, By: loc.By, Status: "probe_timeout", Error: cntRes.errorMessage(cntOut)})
					return ActionResult{
						OK:          false,
						ErrorCode:   code,
						ErrorMsg:    cntRes.errorMessage(cntOut),
						Disposition: disp,
						Attempts:    attempts,
						DurationMS:  time.Since(started).Milliseconds(),
					}, nil
				}
				count := intFromData(cntRes.Data, "count")
				if !cntRes.ok(cntOut) || count == 0 {
					attempts = append(attempts, LocatorAttempt{
						Label:  item.Label,
						By:     loc.By,
						Status: "not_found_count_0",
						Error:  cntRes.errorMessage(cntOut),
					})
					continue
				}
			}

			args, buildErr := buildSelectorActionArgs(action, cssSel, inputVal)
			if buildErr != nil {
				return ActionResult{
					OK:          false,
					ErrorCode:   "ASY-SCHEMA-001",
					ErrorMsg:    buildErr.Error(),
					Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
					Attempts:    attempts,
					DurationMS:  time.Since(started).Milliseconds(),
				}, nil
			}
			actRes, actOut, actErr := b.runCLI(ctx, args, stepTimeout, nil)
			if actErr != nil {
				return ActionResult{}, actErr
			}
			if actRes.ok(actOut) {
				matched := loc
				return ActionResult{
					OK:             true,
					Disposition:    Disposition{Delivery: "delivered", Retry: RetrySafe},
					MatchedBy:      item.Label,
					MatchedLocator: &matched,
					Attempts:       attempts,
					DurationMS:     time.Since(started).Milliseconds(),
					Data:           actRes.Data,
				}, nil
			}
			errMsg := actRes.errorMessage(actOut)
			code, disp := ClassifyDriverError(action, actOut.ExitCode, errMsg, actOut.TimedOut)
			attempts = append(attempts, LocatorAttempt{Label: item.Label, By: loc.By, Status: "action_failed", Error: errMsg})
			if disp.OutcomeUnknown || disp.Retry == RetryUnknown || code == "ASY-DRV-POLICY" {
				return ActionResult{
					OK:          false,
					ErrorCode:   code,
					ErrorMsg:    errMsg,
					Disposition: disp,
					Attempts:    attempts,
					DurationMS:  time.Since(started).Milliseconds(),
				}, nil
			}
			continue
		}

		if loc.By == "role" {
			ensureSnapshot()
			if ref, ok := matchRoleRef(snapRefs, loc); ok {
				args, buildErr := buildSelectorActionArgs(action, ref, inputVal)
				if buildErr == nil {
					actRes, actOut, actErr := b.runCLI(ctx, args, stepTimeout, nil)
					if actErr != nil {
						return ActionResult{}, actErr
					}
					if actRes.ok(actOut) {
						matched := loc
						return ActionResult{
							OK:             true,
							Disposition:    Disposition{Delivery: "delivered", Retry: RetrySafe},
							MatchedBy:      item.Label,
							MatchedLocator: &matched,
							Attempts:       attempts,
							DurationMS:     time.Since(started).Milliseconds(),
							Data:           actRes.Data,
						}, nil
					}
					errMsg := actRes.errorMessage(actOut)
					code, disp := ClassifyDriverError(action, actOut.ExitCode, errMsg, actOut.TimedOut)
					attempts = append(attempts, LocatorAttempt{Label: item.Label, By: loc.By, Status: "ref_action_failed", Error: errMsg})
					if disp.OutcomeUnknown || disp.Retry == RetryUnknown || code == "ASY-DRV-POLICY" {
						return ActionResult{
							OK:          false,
							ErrorCode:   code,
							ErrorMsg:    errMsg,
							Disposition: disp,
							Attempts:    attempts,
							DurationMS:  time.Since(started).Milliseconds(),
						}, nil
					}
					continue
				}
			}
		}

		findArgs, supported := buildFindArgs(loc, action, inputVal)
		if !supported {
			attempts = append(attempts, LocatorAttempt{Label: item.Label, By: loc.By, Status: "unsupported_locator"})
			continue
		}

		findRes, findOut, findErr := b.runCLI(ctx, findArgs, probeTimeout, nil)
		if findErr != nil {
			return ActionResult{}, findErr
		}
		if findRes.ok(findOut) {
			matched := loc
			return ActionResult{
				OK:             true,
				Disposition:    Disposition{Delivery: "delivered", Retry: RetrySafe},
				MatchedBy:      item.Label,
				MatchedLocator: &matched,
				Attempts:       attempts,
				DurationMS:     time.Since(started).Milliseconds(),
				Data:           findRes.Data,
			}, nil
		}

		errMsg := findRes.errorMessage(findOut)
		code, disp := ClassifyDriverError(action, findOut.ExitCode, errMsg, findOut.TimedOut)
		attempts = append(attempts, LocatorAttempt{Label: item.Label, By: loc.By, Status: "find_failed", Error: errMsg})
		if disp.OutcomeUnknown || disp.Retry == RetryUnknown || code == "ASY-DRV-POLICY" {
			return ActionResult{
				OK:          false,
				ErrorCode:   code,
				ErrorMsg:    errMsg,
				Disposition: disp,
				Attempts:    attempts,
				DurationMS:  time.Since(started).Milliseconds(),
			}, nil
		}
	}

	return ActionResult{
		OK:          false,
		ErrorCode:   "ASY-RUN-LOCATOR",
		ErrorMsg:    fmt.Sprintf("all %d locator(s) failed for action %q", len(chain), action),
		Disposition: Disposition{Delivery: "not_delivered", Retry: RetrySafe},
		Attempts:    attempts,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

// CurrentURL returns the active tab URL.
func (b *BrowserDriver) CurrentURL(ctx context.Context) (string, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	if data, ok := b.tryMCPPoll(ctx, "browser_get_url", nil, timeout); ok {
		if u, okStr := data["url"].(string); okStr && strings.TrimSpace(u) != "" {
			return u, nil
		}
	}

	res, out, err := b.runCLI(ctx, []string{"get", "url"}, timeout, nil)
	if err != nil {
		return "", err
	}
	if !res.ok(out) {
		return "", fmt.Errorf("get url failed: %s", res.errorMessage(out))
	}
	u, _ := res.Data["url"].(string)
	return u, nil
}

// WaitForURL waits up to timeout for the browser URL to match pattern and returns the current URL and whether wait succeeded.
func (b *BrowserDriver) WaitForURL(ctx context.Context, pattern string, timeout time.Duration) (string, bool, error) {
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	wRes, wOut, wErr := b.runCLI(ctx, []string{"wait", "--url", pattern}, timeout, nil)
	matched := wErr == nil && wRes.ok(wOut)
	current, curErr := b.CurrentURL(ctx)
	if curErr != nil && wErr != nil {
		return "", false, curErr
	}
	return current, matched, nil
}

// ElementText resolves target through the ADR-004 locator chain and returns its visible text.
func (b *BrowserDriver) ElementText(ctx context.Context, target spec.Target) (string, error) {
	b.mu.RLock()
	probeTimeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	var sel string
	chain := LocatorChain(target)
	if len(chain) == 1 {
		if cssSel, isCSS := LocatorToCSS(chain[0].Locator); isCSS {
			sel = cssSel
		}
	}
	if sel == "" {
		resolved, err := b.resolveProbeSelector(ctx, target, probeTimeout)
		if err != nil {
			return "", err
		}
		sel = resolved
	}
	if data, ok := b.tryMCPPoll(ctx, "browser_get_text", map[string]any{"selector": sel}, probeTimeout); ok {
		if txt, okStr := data["text"].(string); okStr {
			return txt, nil
		}
	}
	res, out, err := b.runCLI(ctx, []string{"get", "text", sel}, probeTimeout, nil)
	if err != nil {
		return "", err
	}
	if !res.ok(out) {
		return "", fmt.Errorf("get text %s failed: %s", sel, res.errorMessage(out))
	}
	txt, _ := res.Data["text"].(string)
	return txt, nil
}

// ElementVisible resolves target through the ADR-004 locator chain and checks visibility.
func (b *BrowserDriver) ElementVisible(ctx context.Context, target spec.Target) (bool, error) {
	b.mu.RLock()
	probeTimeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	sel, err := b.resolveProbeSelector(ctx, target, probeTimeout)
	if err != nil {
		return false, err
	}
	if data, ok := b.tryMCPPoll(ctx, "browser_is_visible", map[string]any{"selector": sel}, probeTimeout); ok {
		if vis, okBool := data["visible"].(bool); okBool {
			return vis, nil
		}
	}
	res, out, err := b.runCLI(ctx, []string{"is", "visible", sel}, probeTimeout, nil)
	if err != nil {
		return false, err
	}
	if !res.ok(out) {
		return false, fmt.Errorf("is visible %s failed: %s", sel, res.errorMessage(out))
	}
	vis, _ := res.Data["visible"].(bool)
	return vis, nil
}

// ElementEnabled resolves target through the ADR-004 locator chain and checks enabled state.
func (b *BrowserDriver) ElementEnabled(ctx context.Context, target spec.Target) (bool, error) {
	b.mu.RLock()
	probeTimeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	sel, err := b.resolveProbeSelector(ctx, target, probeTimeout)
	if err != nil {
		return false, err
	}
	if data, ok := b.tryMCPPoll(ctx, "browser_is_enabled", map[string]any{"selector": sel}, probeTimeout); ok {
		if enabled, okBool := data["enabled"].(bool); okBool {
			return enabled, nil
		}
	}
	res, out, err := b.runCLI(ctx, []string{"is", "enabled", sel}, probeTimeout, nil)
	if err != nil {
		return false, err
	}
	if !res.ok(out) {
		return false, fmt.Errorf("is enabled %s failed: %s", sel, res.errorMessage(out))
	}
	enabled, _ := res.Data["enabled"].(bool)
	return enabled, nil
}

// ElementChecked resolves target through the ADR-004 locator chain and checks checkbox/radio checked state.
func (b *BrowserDriver) ElementChecked(ctx context.Context, target spec.Target) (bool, error) {
	b.mu.RLock()
	probeTimeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	sel, err := b.resolveProbeSelector(ctx, target, probeTimeout)
	if err != nil {
		return false, err
	}
	if data, ok := b.tryMCPPoll(ctx, "browser_is_checked", map[string]any{"selector": sel}, probeTimeout); ok {
		if checked, okBool := data["checked"].(bool); okBool {
			return checked, nil
		}
	}
	res, out, err := b.runCLI(ctx, []string{"is", "checked", sel}, probeTimeout, nil)
	if err != nil {
		return false, err
	}
	if !res.ok(out) {
		return false, fmt.Errorf("is checked %s failed: %s", sel, res.errorMessage(out))
	}
	checked, _ := res.Data["checked"].(bool)
	return checked, nil
}

// A11yViolations runs `agent-browser a11y` on the current page and normalizes violations.
func (b *BrowserDriver) A11yViolations(ctx context.Context) ([]A11yViolation, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	res, out, err := b.runCLI(ctx, []string{"a11y"}, timeout, nil)
	if err != nil {
		return nil, err
	}
	if !res.ok(out) {
		return nil, fmt.Errorf("a11y check failed: %s", res.errorMessage(out))
	}

	rawViolations, ok := res.Data["violations"].([]any)
	if ok {
		violations := make([]A11yViolation, 0, len(rawViolations))
		for _, item := range rawViolations {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			v := A11yViolation{
				ID:          stringFromData(m, "id"),
				Impact:      stringFromData(m, "impact"),
				Description: stringFromData(m, "description"),
				Help:        stringFromData(m, "help"),
			}
			if nodesArr, ok := m["nodes"].([]any); ok {
				v.Nodes = len(nodesArr)
			} else {
				v.Nodes = intFromData(m, "nodes")
			}
			violations = append(violations, v)
		}
		return violations, nil
	}

	if count := intFromData(res.Data, "count"); count > 0 {
		violations := make([]A11yViolation, count)
		for i := range violations {
			violations[i] = A11yViolation{ID: fmt.Sprintf("a11y_%d", i+1)}
		}
		return violations, nil
	}
	return nil, nil
}

// DiffScreenshot runs `agent-browser diff screenshot --baseline` and returns normalized pixel mismatch metrics.
func (b *BrowserDriver) DiffScreenshot(ctx context.Context, baselinePath string, threshold float64) (PixelDiffResult, error) {
	cleanBase := strings.TrimSpace(baselinePath)
	if cleanBase == "" {
		return PixelDiffResult{}, fmt.Errorf("baselinePath is required for pixel_diff_max")
	}

	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	args := []string{"diff", "screenshot", "--baseline", cleanBase}
	if threshold > 0 {
		args = append(args, "--threshold", strconv.FormatFloat(threshold, 'f', -1, 64))
	}

	res, out, err := b.runCLI(ctx, args, timeout, nil)
	if err != nil {
		return PixelDiffResult{}, err
	}
	if !res.ok(out) {
		return PixelDiffResult{}, fmt.Errorf("diff screenshot failed: %s", res.errorMessage(out))
	}

	ratio, ok := floatFromData(res.Data, "mismatchRatio")
	if !ok {
		ratio, ok = floatFromData(res.Data, "diffRatio")
	}
	if !ok {
		if pct, pctOK := floatFromData(res.Data, "mismatchPercentage"); pctOK {
			ratio = pct / 100.0
		}
	}

	pixels := intFromData(res.Data, "mismatchedPixels")
	if pixels == 0 {
		pixels = intFromData(res.Data, "diffPixels")
	}

	diffPath := stringFromData(res.Data, "diffPath")
	if diffPath == "" {
		diffPath = stringFromData(res.Data, "path")
	}

	return PixelDiffResult{
		MismatchRatio:    ratio,
		MismatchedPixels: pixels,
		DiffPath:         diffPath,
		BaselinePath:     cleanBase,
		CurrentPath:      stringFromData(res.Data, "currentPath"),
	}, nil
}

// WebVitals runs `agent-browser vitals --json` and normalizes LCP, CLS, TTFB, FCP, and INP metrics.
func (b *BrowserDriver) WebVitals(ctx context.Context) (WebVitals, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	res, out, err := b.runCLI(ctx, []string{"vitals"}, timeout, nil)
	if err != nil {
		return WebVitals{}, err
	}
	if !res.ok(out) {
		return WebVitals{}, fmt.Errorf("vitals check failed: %s", res.errorMessage(out))
	}
	return parseWebVitalsMap(res.Data), nil
}

func parseWebVitalsMap(data map[string]any) WebVitals {
	var vitals WebVitals
	sources := []map[string]any{data}
	for _, nestedKey := range []string{"vitals", "metrics"} {
		if sub, ok := data[nestedKey].(map[string]any); ok {
			sources = append(sources, sub)
		}
	}
	for _, src := range sources {
		if vitals.LCP == nil {
			vitals.LCP = extractVitalMetric(src, "lcp", "lcpMs")
		}
		if vitals.CLS == nil {
			vitals.CLS = extractVitalMetric(src, "cls")
		}
		if vitals.TTFB == nil {
			vitals.TTFB = extractVitalMetric(src, "ttfb", "ttfbMs")
		}
		if vitals.FCP == nil {
			vitals.FCP = extractVitalMetric(src, "fcp", "fcpMs")
		}
		if vitals.INP == nil {
			vitals.INP = extractVitalMetric(src, "inp", "inpMs")
		}
	}
	return vitals
}

func extractVitalMetric(m map[string]any, names ...string) *float64 {
	if m == nil {
		return nil
	}
	for k, raw := range m {
		matched := false
		for _, want := range names {
			if strings.EqualFold(strings.TrimSpace(k), want) {
				matched = true
				break
			}
		}
		if !matched || raw == nil {
			continue
		}
		if v, ok := floatFromAnyVital(raw); ok {
			return &v
		}
		if obj, ok := raw.(map[string]any); ok {
			for _, vk := range []string{"value", "ms", "score"} {
				if v, ok := floatFromAnyVital(obj[vk]); ok {
					return &v
				}
			}
		}
	}
	return nil
}

func floatFromAnyVital(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func (b *BrowserDriver) resolveProbeSelector(ctx context.Context, target spec.Target, probeTimeout time.Duration) (string, error) {
	chain := LocatorChain(target)
	var snapRefs []SnapshotRef
	snapLoaded := false

	for _, item := range chain {
		loc := item.Locator
		if cssSel, ok := LocatorToCSS(loc); ok {
			if data, okMCP := b.tryMCPPoll(ctx, "browser_get_count", map[string]any{"selector": cssSel}, probeTimeout); okMCP {
				if intFromData(data, "count") > 0 {
					return cssSel, nil
				}
				continue
			}
			cntRes, cntOut, cntErr := b.runCLI(ctx, []string{"get", "count", cssSel}, probeTimeout, nil)
			if cntErr == nil && cntRes.ok(cntOut) && intFromData(cntRes.Data, "count") > 0 {
				return cssSel, nil
			}
			continue
		}
		if loc.By == "role" {
			if !snapLoaded {
				snapLoaded = true
				if data, okMCP := b.tryMCPPoll(ctx, "browser_snapshot", map[string]any{"interactive": true}, probeTimeout); okMCP {
					snapRefs = parseSnapshotRefs(data)
				} else {
					sRes, sOut, sErr := b.runCLI(ctx, []string{"snapshot", "-i"}, probeTimeout, nil)
					if sErr == nil && sRes.ok(sOut) {
						snapRefs = parseSnapshotRefs(sRes.Data)
					}
				}
			}
			if ref, ok := matchRoleRef(snapRefs, loc); ok {
				return ref, nil
			}
		}
	}
	return "", fmt.Errorf("no locator in chain resolved element for probe")
}

// NetworkRequests retrieves captured network entries filtered by optional URL substring and HTTP method.
func (b *BrowserDriver) NetworkRequests(ctx context.Context, urlFilter, method string) ([]NetworkRequest, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	args := []string{"network", "requests"}
	if urlFilter != "" {
		args = append(args, "--filter", urlFilter)
	}
	if method != "" {
		args = append(args, "--method", strings.ToUpper(method))
	}

	res, out, err := b.runCLI(ctx, args, timeout, nil)
	if err != nil {
		return nil, err
	}
	if !res.ok(out) {
		return nil, fmt.Errorf("network requests failed: %s", res.errorMessage(out))
	}
	rawReqs, ok := res.Data["requests"]
	if !ok || rawReqs == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(rawReqs)
	if err != nil {
		return nil, err
	}
	var reqs []NetworkRequest
	if err := json.Unmarshal(encoded, &reqs); err != nil {
		return nil, err
	}
	return reqs, nil
}

// ConsoleMessages retrieves captured browser console entries.
func (b *BrowserDriver) ConsoleMessages(ctx context.Context) ([]ConsoleMessage, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	if data, ok := b.tryMCPPoll(ctx, "browser_console", nil, timeout); ok {
		rawMsgs, has := data["messages"]
		if !has || rawMsgs == nil {
			return nil, nil
		}
		if encoded, mErr := json.Marshal(rawMsgs); mErr == nil {
			var msgs []ConsoleMessage
			if jErr := json.Unmarshal(encoded, &msgs); jErr == nil {
				return msgs, nil
			}
		}
	}

	res, out, err := b.runCLI(ctx, []string{"console"}, timeout, nil)
	if err != nil {
		return nil, err
	}
	if !res.ok(out) {
		return nil, fmt.Errorf("console failed: %s", res.errorMessage(out))
	}
	rawMsgs, ok := res.Data["messages"]
	if !ok || rawMsgs == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(rawMsgs)
	if err != nil {
		return nil, err
	}
	var msgs []ConsoleMessage
	if err := json.Unmarshal(encoded, &msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// PageErrors retrieves uncaught browser page errors.
func (b *BrowserDriver) PageErrors(ctx context.Context) ([]PageError, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	if data, ok := b.tryMCPPoll(ctx, "browser_errors", nil, timeout); ok {
		rawErrs, has := data["errors"]
		if !has || rawErrs == nil {
			return nil, nil
		}
		if encoded, mErr := json.Marshal(rawErrs); mErr == nil {
			var errs []PageError
			if jErr := json.Unmarshal(encoded, &errs); jErr == nil {
				return errs, nil
			}
		}
	}

	res, out, err := b.runCLI(ctx, []string{"errors"}, timeout, nil)
	if err != nil {
		return nil, err
	}
	if !res.ok(out) {
		return nil, fmt.Errorf("errors failed: %s", res.errorMessage(out))
	}
	rawErrs, ok := res.Data["errors"]
	if !ok || rawErrs == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(rawErrs)
	if err != nil {
		return nil, err
	}
	var errs []PageError
	if err := json.Unmarshal(encoded, &errs); err != nil {
		return nil, err
	}
	return errs, nil
}

type cliEnvelope struct {
	Success *bool          `json:"success"`
	Data    map[string]any `json:"data"`
	Error   string         `json:"error"`
}

func (e cliEnvelope) ok(out CommandOutput) bool {
	if out.ExitCode != 0 || out.TimedOut {
		return false
	}
	if e.Success != nil {
		return *e.Success
	}
	return e.Error == ""
}

func (e cliEnvelope) errorMessage(out CommandOutput) string {
	if e.Error != "" {
		return e.Error
	}
	if out.Stderr != "" {
		return out.Stderr
	}
	if out.Stdout != "" {
		return out.Stdout
	}
	if out.TimedOut {
		return "command timed out"
	}
	return fmt.Sprintf("agent-browser exited with code %d", out.ExitCode)
}

func (b *BrowserDriver) runCLI(
	ctx context.Context,
	cmdArgs []string,
	timeout time.Duration,
	allowedDomains []string,
) (cliEnvelope, CommandOutput, error) {
	b.mu.RLock()
	sessionID := b.sessionID
	headed := b.cfg.Headed
	binary := b.binary
	runner := b.runner
	actionPolicyFile := ""
	if b.cfg.ActionPolicy != nil {
		actionPolicyFile = strings.TrimSpace(b.cfg.ActionPolicy.ActionPolicyFile)
	}
	if timeout <= 0 {
		timeout = b.cfg.DefaultTimeout
	}
	if timeout <= 0 {
		timeout = defaultActionTimeout
	}
	b.mu.RUnlock()

	args := make([]string, 0, len(cmdArgs)+10)
	if sessionID != "" {
		args = append(args, "--session", sessionID)
	}
	if headed {
		args = append(args, "--headed")
	}
	if len(allowedDomains) > 0 {
		args = append(args, "--allowed-domains", strings.Join(allowedDomains, ","))
	}
	if actionPolicyFile != "" {
		args = append(args, "--action-policy", actionPolicyFile)
	}
	hasJSON := false
	for _, a := range cmdArgs {
		if a == "--json" {
			hasJSON = true
			break
		}
	}
	if !hasJSON {
		args = append(args, "--json")
	}
	args = append(args, cmdArgs...)

	env := append(os.Environ(),
		fmt.Sprintf("AGENT_BROWSER_DEFAULT_TIMEOUT=%d", timeout.Milliseconds()),
		"AGENT_BROWSER_NO_VERSION_CHECK=1",
	)

	cmdCtx, cancel := context.WithTimeout(ctx, timeout+defaultCommandPadding)
	defer cancel()

	out, err := runner(cmdCtx, binary, args, env)
	if err != nil {
		return cliEnvelope{}, out, err
	}

	var envResp cliEnvelope
	if out.Stdout != "" {
		if jErr := json.Unmarshal([]byte(out.Stdout), &envResp); jErr != nil {
			envResp = cliEnvelope{}
		}
	}
	return envResp, out, nil
}

func substituteBaseURL(rawURL, baseURL string) string {
	if baseURL == "" {
		return rawURL
	}
	trimmedBase := strings.TrimRight(baseURL, "/")
	out := strings.ReplaceAll(rawURL, "{{BASE_URL}}", trimmedBase)
	return out
}

func resolveStepInputValue(in *spec.StepInput) (*string, error) {
	if in == nil {
		return nil, nil
	}
	if in.Value != "" {
		v := in.Value
		return &v, nil
	}
	if in.SecretRef != "" {
		v, ok := os.LookupEnv(in.SecretRef)
		if !ok {
			return nil, fmt.Errorf("secretRef env var %q is not set", in.SecretRef)
		}
		return &v, nil
	}
	return nil, nil
}

func intFromData(data map[string]any, key string) int {
	if data == nil {
		return 0
	}
	v, ok := data[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

func stringFromData(data map[string]any, key string) string {
	if data == nil {
		return ""
	}
	s, _ := data[key].(string)
	return strings.TrimSpace(s)
}

func floatFromData(data map[string]any, key string) (float64, bool) {
	if data == nil {
		return 0, false
	}
	v, ok := data[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}
