package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/spec"
)

const (
	defaultDesktopBinary   = "agent-desktop"
	defaultAXPollInterval  = 250 * time.Millisecond
	defaultWaitTreeMS      = 15000
	defaultTraceShowLimit  = 200
)

// DesktopOption customizes DesktopDriver construction.
type DesktopOption func(*DesktopDriver)

// WithDesktopBinary overrides the agent-desktop executable name or path.
func WithDesktopBinary(binary string) DesktopOption {
	return func(d *DesktopDriver) {
		if strings.TrimSpace(binary) != "" {
			d.binary = binary
		}
	}
}

// WithDesktopCommandRunner injects a custom CommandRunner for deterministic unit testing.
func WithDesktopCommandRunner(runner CommandRunner) DesktopOption {
	return func(d *DesktopDriver) {
		if runner != nil {
			d.runner = runner
		}
	}
}

// WithDesktopDefaultTimeout overrides the default per-command timeout.
func WithDesktopDefaultTimeout(dur time.Duration) DesktopOption {
	return func(d *DesktopDriver) {
		if dur > 0 {
			d.cfg.DefaultTimeout = dur
		}
	}
}

// WithDesktopProbeTimeout overrides the fast-fail timeout used for AX tree probes.
func WithDesktopProbeTimeout(dur time.Duration) DesktopOption {
	return func(d *DesktopDriver) {
		if dur > 0 {
			d.cfg.ProbeTimeout = dur
		}
	}
}

// WithDesktopHeaded toggles headed desktop interaction permission.
func WithDesktopHeaded(headed bool) DesktopOption {
	return func(d *DesktopDriver) {
		d.cfg.Headed = headed
	}
}

// WithDesktopAXPollInterval overrides the cold-start AX tree polling interval (default 250ms).
func WithDesktopAXPollInterval(dur time.Duration) DesktopOption {
	return func(d *DesktopDriver) {
		if dur > 0 {
			d.axPollInterval = dur
		}
	}
}

// WithDesktopVideoRecorder attaches an optional ADR-010 external video recorder.
func WithDesktopVideoRecorder(rec *DesktopVideoRecorder) DesktopOption {
	return func(d *DesktopDriver) {
		d.videoRecorder = rec
	}
}

// WithDesktopTransport attaches an optional fast desktop polling transport (e.g. libagent_desktop_ffi ABI v7).
func WithDesktopTransport(t DesktopPollTransport) DesktopOption {
	return func(d *DesktopDriver) {
		d.pollTransport = t
		d.ownsTransport = false
	}
}

// WithDesktopFFI enables optional libagent_desktop_ffi (ABI v7) polling with seamless CLI fallback.
func WithDesktopFFI(libPath string) DesktopOption {
	return func(d *DesktopDriver) {
		d.enableFFI = true
		d.ffiLibPath = strings.TrimSpace(libPath)
	}
}

// DesktopDriver wraps `agent-desktop --json --session <id>` (PRD-007, ADR-005, TSD-MOD-03).
type DesktopDriver struct {
	mu                 sync.RWMutex
	binary             string
	runner             CommandRunner
	sessionID          string
	cfg                SessionConfig
	activeApp          string
	activeSurface      string
	axPollInterval     time.Duration
	videoRecorder      *DesktopVideoRecorder
	videoMeta          DesktopVideoMetadata
	videoStopped       bool
	pendingSecretBoxes []Box
	alignedTrace       []AlignedTraceEvent
	lastTrace          []TraceEvent
	pollTransport      DesktopPollTransport
	enableFFI          bool
	ffiLibPath         string
	ownsTransport      bool
	fastHits           int64
	cliFallbacks       int64
	lastFallbackError  string
}

// NewDesktopDriver constructs a DesktopDriver with safe defaults.
func NewDesktopDriver(opts ...DesktopOption) *DesktopDriver {
	d := &DesktopDriver{
		binary:         defaultDesktopBinary,
		runner:         DefaultCommandRunner,
		axPollInterval: defaultAXPollInterval,
		cfg: SessionConfig{
			DefaultTimeout: defaultActionTimeout,
			ProbeTimeout:   defaultProbeTimeout,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	if d.pollTransport == nil && d.enableFFI {
		if tr, err := OpenDesktopFFITransport(d.ffiLibPath); err == nil {
			d.pollTransport = tr
			d.ownsTransport = true
		} else {
			d.cliFallbacks++
			d.lastFallbackError = err.Error()
		}
	}
	return d
}

// TransportStats returns fast-path FFI hit and CLI fallback telemetry (SRS-008).
func (d *DesktopDriver) TransportStats() TransportStats {
	d.mu.RLock()
	defer d.mu.RUnlock()
	name := "cli"
	if d.pollTransport != nil {
		name = d.pollTransport.Name()
	}
	return TransportStats{
		Transport:         name,
		FastHits:          d.fastHits,
		CLIFallbacks:      d.cliFallbacks,
		LastFallbackError: d.lastFallbackError,
	}
}

func (d *DesktopDriver) tryFFIPoll(ctx context.Context, req DesktopFFIRequest, timeout time.Duration) (DesktopFFIResponse, bool) {
	d.mu.RLock()
	tr := d.pollTransport
	sid := d.sessionID
	d.mu.RUnlock()
	if tr == nil {
		return DesktopFFIResponse{}, false
	}
	if strings.TrimSpace(req.SessionID) == "" {
		req.SessionID = sid
	}
	pollCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		pollCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	resp, err := tr.Poll(pollCtx, req)
	if err != nil {
		d.mu.Lock()
		d.cliFallbacks++
		d.lastFallbackError = err.Error()
		d.mu.Unlock()
		return DesktopFFIResponse{}, false
	}
	d.mu.Lock()
	d.fastHits++
	d.mu.Unlock()
	return resp, true
}

// Target identifies this driver as the desktop OS accessibility adapter.
func (d *DesktopDriver) Target() Target {
	return TargetDesktop
}

// ConfigureSession sets pre-session app metadata, desktop args, headed policy, and timeouts.
func (d *DesktopDriver) ConfigureSession(cfg SessionConfig) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cfg.DefaultTimeout <= 0 {
		if d.cfg.DefaultTimeout > 0 {
			cfg.DefaultTimeout = d.cfg.DefaultTimeout
		} else {
			cfg.DefaultTimeout = defaultActionTimeout
		}
	}
	if cfg.ProbeTimeout <= 0 {
		if d.cfg.ProbeTimeout > 0 {
			cfg.ProbeTimeout = d.cfg.ProbeTimeout
		} else {
			cfg.ProbeTimeout = defaultProbeTimeout
		}
	}
	d.cfg = cfg
	if strings.TrimSpace(cfg.AppName) != "" {
		d.activeApp = strings.TrimSpace(cfg.AppName)
	}
}

// ActiveApp returns the currently active desktop application name tracked by the session.
func (d *DesktopDriver) ActiveApp() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.activeApp
}

// VideoMetadata returns metadata from the attached ADR-010 recorder, if any.
func (d *DesktopDriver) VideoMetadata() DesktopVideoMetadata {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.videoMeta
}

// LastAlignedTrace returns trace events aligned to external desktop video timestamps.
func (d *DesktopDriver) LastAlignedTrace() []AlignedTraceEvent {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]AlignedTraceEvent, len(d.alignedTrace))
	copy(out, d.alignedTrace)
	return out
}

// OpenSession starts an isolated agent-desktop session and optionally begins ADR-010 video recording.
func (d *DesktopDriver) OpenSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("sessionID must be non-empty")
	}

	d.mu.Lock()
	cfg := d.cfg
	if pErr := ValidateSessionContainment(cfg); pErr != nil {
		d.mu.Unlock()
		return pErr
	}
	d.sessionID = sessionID
	d.activeSurface = ""
	d.videoMeta = DesktopVideoMetadata{}
	d.videoStopped = false
	d.alignedTrace = nil
	d.lastTrace = nil
	timeout := d.cfg.DefaultTimeout
	rec := d.videoRecorder
	d.mu.Unlock()

	if rec != nil {
		meta, err := rec.Start(ctx)
		if err != nil {
			return fmt.Errorf("start desktop video recorder: %w", err)
		}
		d.mu.Lock()
		d.videoMeta = meta
		d.mu.Unlock()
	}

	env, dataMap, out, err := d.runCLI(ctx, []string{"session", "start", "--name", sessionID}, timeout)
	if err != nil {
		return fmt.Errorf("open desktop session %q: %w", sessionID, err)
	}
	if !env.isOK(out) {
		return fmt.Errorf("open desktop session %q failed: %s", sessionID, env.errorMessage(out))
	}
	if returnedID := stringFromData(dataMap, "session_id"); returnedID != "" {
		d.mu.Lock()
		d.sessionID = returnedID
		d.mu.Unlock()
	}
	return nil
}

// CloseSession closes any launched desktop app, collects `trace show` before stopping video, and ends the session.
func (d *DesktopDriver) CloseSession(ctx context.Context, sessionID string) error {
	d.mu.RLock()
	activeSession := d.sessionID
	activeApp := d.activeApp
	cleanupClose := d.cfg.CleanupCloseApp
	rec := d.videoRecorder
	videoMeta := d.videoMeta
	timeout := d.cfg.DefaultTimeout
	d.mu.RUnlock()

	if strings.TrimSpace(sessionID) != "" {
		activeSession = sessionID
	}

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if cleanupClose && activeApp != "" {
		recordErr(d.CloseApp(ctx, activeApp, false))
	}

	if activeSession != "" {
		if events, tErr := d.TraceShow(ctx, defaultTraceShowLimit); tErr == nil {
			d.mu.Lock()
			d.lastTrace = events
			d.mu.Unlock()
		}
	}

	if rec != nil && videoMeta.Available && !d.videoStopped {
		finalMeta, sErr := rec.Stop(ctx)
		if sErr != nil {
			recordErr(fmt.Errorf("stop desktop video recorder: %w", sErr))
		} else {
			d.mu.Lock()
			d.videoMeta = finalMeta
			d.videoStopped = true
			events := append([]TraceEvent(nil), d.lastTrace...)
			d.alignedTrace = AlignTraceEvents(events, finalMeta, defaultTraceAlignToleranceMS)
			d.mu.Unlock()
		}
	} else if d.videoStopped && videoMeta.Available {
		d.mu.Lock()
		events := append([]TraceEvent(nil), d.lastTrace...)
		d.alignedTrace = AlignTraceEvents(events, d.videoMeta, defaultTraceAlignToleranceMS)
		d.mu.Unlock()
	}

	if activeSession != "" {
		closeCtx, cancel := context.WithTimeout(ctx, defaultCloseTimeout)
		defer cancel()
		env, _, out, err := d.runCLI(closeCtx, []string{"session", "end", activeSession}, timeout)
		if err != nil {
			recordErr(fmt.Errorf("end desktop session %q: %w", activeSession, err))
		} else if !env.isOK(out) {
			recordErr(fmt.Errorf("end desktop session %q failed: %s", activeSession, env.errorMessage(out)))
		}
	}

	d.mu.RLock()
	tr := d.pollTransport
	ownsTr := d.ownsTransport
	d.mu.RUnlock()
	if ownsTr && tr != nil {
		_ = tr.Close()
	}

	return firstErr
}

// Snapshot captures the current desktop AX tree (passing --skeleton only when no sub-surface is active).
func (d *DesktopDriver) Snapshot(ctx context.Context) (string, error) {
	d.mu.RLock()
	surface := d.activeSurface
	d.mu.RUnlock()
	snap, _, err := d.SnapshotWithSurface(ctx, surface)
	return snap, err
}

// SnapshotWithSurface captures an AX snapshot, omitting --skeleton whenever surface != "" per Day 5 native sheet rules.
func (d *DesktopDriver) SnapshotWithSurface(ctx context.Context, surface string) (string, []desktopNode, error) {
	return d.SnapshotWithOptions(ctx, surface, "")
}

// SnapshotWithOptions captures a desktop AX tree while strictly preserving --skeleton vs --surface/--root isolation.
func (d *DesktopDriver) SnapshotWithOptions(ctx context.Context, surface, rootRef string) (string, []desktopNode, error) {
	d.mu.RLock()
	activeApp := d.activeApp
	timeout := d.cfg.ProbeTimeout
	d.mu.RUnlock()

	trimmedSurface := strings.TrimSpace(surface)
	trimmedRoot := strings.TrimSpace(rootRef)
	useSkeleton := trimmedSurface == "" && trimmedRoot == ""

	if ffiResp, ok := d.tryFFIPoll(ctx, DesktopFFIRequest{
		ABIVersion:  DesktopFFIABIVersion,
		Command:     "snapshot",
		App:         activeApp,
		Surface:     trimmedSurface,
		RootRef:     trimmedRoot,
		Skeleton:    useSkeleton,
		Compact:     true,
		Interactive: true,
	}, timeout); ok {
		nodes := collectDesktopNodes(ffiResp.Data)
		if snap := stringFromData(ffiResp.Data, "snapshot"); snap != "" {
			return snap, nodes, nil
		}
		if ffiResp.Data != nil {
			if encoded, mErr := json.Marshal(ffiResp.Data); mErr == nil {
				return string(encoded), nodes, nil
			}
		}
		if ffiResp.Raw != "" {
			return ffiResp.Raw, nodes, nil
		}
	}

	args := []string{"snapshot"}
	if activeApp != "" {
		args = append(args, "--app", activeApp)
	}
	if trimmedSurface != "" {
		args = append(args, "--surface", trimmedSurface)
	} else if trimmedRoot != "" {
		args = append(args, "--root", trimmedRoot)
	} else {
		args = append(args, "--skeleton")
	}
	args = append(args, "-i", "--compact")

	env, dataMap, out, err := d.runCLI(ctx, args, timeout)
	if err != nil {
		return "", nil, err
	}
	if !env.isOK(out) {
		return "", nil, fmt.Errorf("desktop snapshot failed: %s", env.errorMessage(out))
	}

	rawData := env.decodeDataAny()
	nodes := collectDesktopNodes(rawData)
	if snap := stringFromData(dataMap, "snapshot"); snap != "" {
		return snap, nodes, nil
	}
	if out.Stdout != "" {
		return out.Stdout, nodes, nil
	}
	b, _ := json.Marshal(rawData)
	return string(b), nodes, nil
}

// ExecuteStep executes one desktop spec step honoring ADR-004 locator fallback, ADR-005 retry safety, and POLICY_DENIED guards.
func (d *DesktopDriver) ExecuteStep(ctx context.Context, step spec.Step) (ActionResult, error) {
	t0 := time.Now()
	d.mu.RLock()
	cfg := d.cfg
	activeSurface := d.activeSurface
	d.mu.RUnlock()

	if step.RequiresHeaded && !cfg.Headed {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-DRV-POLICY",
			ErrorMsg:    "POLICY_DENIED: step requires headed desktop session (--headed)",
			Disposition: Disposition{Delivery: "rejected", Retry: RetryUnsafe},
			Data:        map[string]any{"upstreamCode": "POLICY_DENIED"},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	}

	if pErr := ValidateStepPolicy(cfg, TargetDesktop, step); pErr != nil {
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

	surface := strings.TrimSpace(step.Surface)
	if surface == "" {
		surface = activeSurface
	} else {
		d.mu.Lock()
		d.activeSurface = surface
		d.mu.Unlock()
	}

	act := strings.ToLower(strings.TrimSpace(step.Action))
	switch act {
	case "launch":
		return d.execLaunch(ctx, step, false, stepTimeout, t0)
	case "launch_cdp":
		return d.execLaunch(ctx, step, true, stepTimeout, t0)
	case "snapshot":
		snap, nodes, err := d.SnapshotWithSurface(ctx, surface)
		if err != nil {
			code, disp := ClassifyDriverError(step.Action, 1, err.Error(), false)
			return ActionResult{
				OK:          false,
				ErrorCode:   code,
				ErrorMsg:    err.Error(),
				Disposition: disp,
				DurationMS:  time.Since(t0).Milliseconds(),
			}, nil
		}
		return ActionResult{
			OK:          true,
			Snapshot:    snap,
			Disposition: Disposition{Delivery: "delivered", Retry: RetrySafe},
			Data:        map[string]any{"nodeCount": len(nodes)},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	case "switch_surface":
		targetSurface := strings.TrimSpace(step.Surface)
		if targetSurface == "" && step.Input != nil {
			targetSurface = strings.TrimSpace(step.Input.Value)
		}
		d.mu.Lock()
		d.activeSurface = targetSurface
		d.mu.Unlock()
		snap, nodes, err := d.SnapshotWithSurface(ctx, targetSurface)
		if err != nil {
			code, disp := ClassifyDriverError(step.Action, 1, err.Error(), false)
			return ActionResult{
				OK:          false,
				ErrorCode:   code,
				ErrorMsg:    err.Error(),
				Disposition: disp,
				DurationMS:  time.Since(t0).Milliseconds(),
			}, nil
		}
		return ActionResult{
			OK:          true,
			Snapshot:    snap,
			Disposition: Disposition{Delivery: "delivered", Retry: RetrySafe},
			Data:        map[string]any{"surface": targetSurface, "nodeCount": len(nodes)},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	case "click", "dblclick", "hover":
		return d.execTargetCommand(ctx, act, step, surface, stepTimeout, t0)
	case "set_value", "fill", "type":
		return d.execSetValue(ctx, act, step, surface, stepTimeout, t0)
	case "press", "hotkey", "shortcut":
		return d.execShortcutCommand(ctx, step, surface, stepTimeout, t0)
	case "wait":
		return d.execWait(ctx, step, surface, stepTimeout, t0)
	case "close_app":
		app := d.resolveAppName(step)
		if app == "" {
			return ActionResult{
				OK:          false,
				ErrorCode:   "ASY-SCHEMA-001",
				ErrorMsg:    fmt.Sprintf("step %s action close_app requires app name", step.ID),
				Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
				DurationMS:  time.Since(t0).Milliseconds(),
			}, nil
		}
		if err := d.CloseApp(ctx, app, false); err != nil {
			code, disp := ClassifyDriverError(step.Action, 1, err.Error(), false)
			return ActionResult{
				OK:          false,
				ErrorCode:   code,
				ErrorMsg:    err.Error(),
				Disposition: disp,
				DurationMS:  time.Since(t0).Milliseconds(),
			}, nil
		}
		return ActionResult{
			OK:          true,
			Disposition: Disposition{Delivery: "delivered", Retry: RetrySafe},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	case "trace_show":
		events, err := d.TraceShow(ctx, defaultTraceShowLimit)
		if err != nil {
			code, disp := ClassifyDriverError(step.Action, 1, err.Error(), false)
			return ActionResult{
				OK:          false,
				ErrorCode:   code,
				ErrorMsg:    err.Error(),
				Disposition: disp,
				DurationMS:  time.Since(t0).Milliseconds(),
			}, nil
		}
		d.mu.Lock()
		d.lastTrace = events
		d.mu.Unlock()
		return ActionResult{
			OK:          true,
			Disposition: Disposition{Delivery: "delivered", Retry: RetrySafe},
			Data:        map[string]any{"eventCount": len(events)},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	default:
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-SCHEMA-001",
			ErrorMsg:    fmt.Sprintf("unsupported desktop action %q", step.Action),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(t0).Milliseconds(),
		}, nil
	}
}

// CloseApp sends `close-app` and clears the active app tracking state.
func (d *DesktopDriver) CloseApp(ctx context.Context, app string, force bool) error {
	app = strings.TrimSpace(app)
	if app == "" {
		app = d.ActiveApp()
	}
	if app == "" {
		return fmt.Errorf("close_app requires an app name")
	}

	d.mu.RLock()
	timeout := d.cfg.DefaultTimeout
	d.mu.RUnlock()

	args := []string{"close-app", app}
	if force {
		args = append(args, "--force")
	}
	env, _, out, err := d.runCLI(ctx, args, timeout)
	if err != nil {
		return err
	}
	if !env.isOK(out) {
		return fmt.Errorf("close-app %q failed: %s", app, env.errorMessage(out))
	}

	d.mu.Lock()
	if d.activeApp == app {
		d.activeApp = ""
		d.activeSurface = ""
	}
	d.mu.Unlock()
	return nil
}

// TraceShow fetches timestamped desktop interaction events via `agent-desktop trace show`.
func (d *DesktopDriver) TraceShow(ctx context.Context, limit int) ([]TraceEvent, error) {
	if limit <= 0 {
		limit = defaultTraceShowLimit
	}
	d.mu.RLock()
	timeout := d.cfg.ProbeTimeout
	d.mu.RUnlock()

	env, _, out, err := d.runCLI(ctx, []string{"trace", "show", "--limit", strconv.Itoa(limit)}, timeout)
	if err != nil {
		return nil, err
	}
	if !env.isOK(out) {
		return nil, fmt.Errorf("trace show failed: %s", env.errorMessage(out))
	}

	return extractTraceEvents(env.decodeDataAny()), nil
}

// WindowExists checks whether a window matching appOrTitle exists in `list-windows` or skeleton snapshot.
func (d *DesktopDriver) WindowExists(ctx context.Context, appOrTitle string) (bool, error) {
	needle := strings.ToLower(strings.TrimSpace(appOrTitle))
	if needle == "" {
		return false, fmt.Errorf("desktop_window_exists requires expected app or title")
	}

	d.mu.RLock()
	activeApp := d.activeApp
	timeout := d.cfg.ProbeTimeout
	d.mu.RUnlock()

	if ffiResp, ok := d.tryFFIPoll(ctx, DesktopFFIRequest{
		ABIVersion: DesktopFFIABIVersion,
		Command:    "list-windows",
		App:        activeApp,
	}, timeout); ok {
		if jsonMatchesNeedle(ffiResp.Data, needle) || strings.Contains(strings.ToLower(ffiResp.Raw), needle) {
			return true, nil
		}
	}

	args := []string{"list-windows"}
	if activeApp != "" {
		args = append(args, "--app", activeApp)
	}
	env, _, out, err := d.runCLI(ctx, args, timeout)
	if err == nil && env.isOK(out) {
		if jsonMatchesNeedle(env.decodeDataAny(), needle) || strings.Contains(strings.ToLower(out.Stdout), needle) {
			return true, nil
		}
	}

	snap, _, snapErr := d.SnapshotWithSurface(ctx, "")
	if snapErr != nil {
		if err != nil {
			return false, err
		}
		return false, snapErr
	}
	return strings.Contains(strings.ToLower(snap), needle), nil
}

// SurfacePresent checks whether a native OS surface (e.g., sheet, dialog, menu) is active via `list-surfaces`.
func (d *DesktopDriver) SurfacePresent(ctx context.Context, surface string) (bool, error) {
	needle := strings.ToLower(strings.TrimSpace(surface))
	if needle == "" {
		return false, fmt.Errorf("desktop_surface_present requires expected surface name")
	}

	d.mu.RLock()
	activeApp := d.activeApp
	timeout := d.cfg.ProbeTimeout
	d.mu.RUnlock()

	if ffiResp, ok := d.tryFFIPoll(ctx, DesktopFFIRequest{
		ABIVersion: DesktopFFIABIVersion,
		Command:    "list-surfaces",
		App:        activeApp,
	}, timeout); ok {
		if jsonMatchesNeedle(ffiResp.Data, needle) {
			return true, nil
		}
		return strings.Contains(strings.ToLower(ffiResp.Raw), needle), nil
	}

	args := []string{"list-surfaces"}
	if activeApp != "" {
		args = append(args, "--app", activeApp)
	}
	env, _, out, err := d.runCLI(ctx, args, timeout)
	if err != nil {
		return false, err
	}
	if !env.isOK(out) {
		return false, fmt.Errorf("list-surfaces failed: %s", env.errorMessage(out))
	}
	if jsonMatchesNeedle(env.decodeDataAny(), needle) {
		return true, nil
	}
	return strings.Contains(strings.ToLower(out.Stdout), needle), nil
}

// CompactSnapshot captures the current desktop AX tree for evidence collection.
func (d *DesktopDriver) CompactSnapshot(ctx context.Context) (string, error) {
	return d.Snapshot(ctx)
}

// AddVideoSecretBox registers a secret bounding box for ffmpeg drawbox video redaction (UNV-03).
func (d *DesktopDriver) AddVideoSecretBox(box Box) {
	if box.Width <= 0 || box.Height <= 0 {
		return
	}
	d.mu.Lock()
	rec := d.videoRecorder
	d.pendingSecretBoxes = append(d.pendingSecretBoxes, box)
	d.mu.Unlock()
	if rec != nil {
		rec.AddSecretBox(box)
	}
}

// StartDesktopVideo starts ADR-010 external ffmpeg desktop video capture if not already active.
func (d *DesktopDriver) StartDesktopVideo(ctx context.Context, videoPath string) (DesktopVideoMetadata, error) {
	d.mu.Lock()
	if d.videoMeta.Available && !d.videoStopped {
		meta := d.videoMeta
		d.mu.Unlock()
		return meta, nil
	}
	rec := d.videoRecorder
	pending := append([]Box(nil), d.pendingSecretBoxes...)
	if rec == nil {
		rec = NewDesktopVideoRecorder(DesktopVideoConfig{
			OutputPath:  videoPath,
			SecretBoxes: pending,
		})
		d.videoRecorder = rec
	} else {
		for _, sb := range pending {
			rec.AddSecretBox(sb)
		}
	}
	d.videoStopped = false
	d.mu.Unlock()

	meta, err := rec.Start(ctx)
	if err != nil {
		return DesktopVideoMetadata{}, err
	}
	d.mu.Lock()
	d.videoMeta = meta
	d.mu.Unlock()
	return meta, nil
}

// CollectDesktopEvidence gathers `agent-desktop trace show` events BEFORE stopping external video (ADR-010).
func (d *DesktopDriver) CollectDesktopEvidence(ctx context.Context) (DesktopEvidenceSnapshot, error) {
	d.mu.RLock()
	activeSession := d.sessionID
	rec := d.videoRecorder
	videoMeta := d.videoMeta
	stopped := d.videoStopped
	existingTrace := append([]TraceEvent(nil), d.lastTrace...)
	d.mu.RUnlock()

	events := existingTrace
	var traceErr error
	if activeSession != "" {
		if fetched, err := d.TraceShow(ctx, defaultTraceShowLimit); err == nil {
			events = fetched
			d.mu.Lock()
			d.lastTrace = events
			d.mu.Unlock()
		} else {
			traceErr = err
		}
	}

	if rec != nil && videoMeta.Available && !stopped {
		finalMeta, sErr := rec.Stop(ctx)
		if sErr != nil {
			if traceErr == nil {
				traceErr = sErr
			}
		} else {
			videoMeta = finalMeta
			d.mu.Lock()
			d.videoMeta = finalMeta
			d.videoStopped = true
			d.mu.Unlock()
		}
	}

	var aligned []AlignedTraceEvent
	if videoMeta.Available && len(events) > 0 {
		aligned = AlignTraceEvents(events, videoMeta, defaultTraceAlignToleranceMS)
		d.mu.Lock()
		d.alignedTrace = aligned
		d.mu.Unlock()
	}

	return DesktopEvidenceSnapshot{
		TraceEvents:  events,
		AlignedTrace: aligned,
		Video:        videoMeta,
	}, traceErr
}

// DesktopScreenshot captures a PNG screenshot of the active desktop window or display.
func (d *DesktopDriver) DesktopScreenshot(ctx context.Context, path string) error {
	d.mu.RLock()
	activeApp := d.activeApp
	timeout := d.cfg.DefaultTimeout
	d.mu.RUnlock()

	args := []string{"screenshot", path}
	if activeApp != "" {
		args = append(args, "--app", activeApp)
	}
	env, _, out, err := d.runCLI(ctx, args, timeout)
	if err != nil {
		return err
	}
	if !env.isOK(out) {
		return fmt.Errorf("desktop screenshot failed: %s", env.errorMessage(out))
	}
	return nil
}

// DesktopProperty queries a deterministic element property (`is --property` or `get <prop>`) on the active desktop surface.
func (d *DesktopDriver) DesktopProperty(ctx context.Context, target spec.Target, property string) (string, error) {
	prop := strings.ToLower(strings.TrimSpace(property))
	if prop == "" {
		return "", fmt.Errorf("desktop_prop requires a non-empty property name")
	}

	d.mu.RLock()
	activeApp := d.activeApp
	surface := d.activeSurface
	timeout := d.cfg.ProbeTimeout
	d.mu.RUnlock()

	_, nodes, err := d.SnapshotWithSurface(ctx, surface)
	if err != nil {
		return "", err
	}
	ref, _, _, attempts := resolveDesktopTarget(nodes, target)
	if ref == "" {
		return "", fmt.Errorf("desktop element not found across %d locators", len(attempts))
	}

	switch prop {
	case "visible", "enabled", "checked", "focused", "expanded", "selected":
		if ffiResp, ok := d.tryFFIPoll(ctx, DesktopFFIRequest{
			ABIVersion: DesktopFFIABIVersion,
			Command:    "is",
			App:        activeApp,
			Surface:    strings.TrimSpace(surface),
			Ref:        ref,
			Property:   prop,
		}, timeout); ok {
			if b, okBool := parseDesktopBoolFromData(ffiResp.Data, prop, ffiResp.Raw); okBool {
				return strconv.FormatBool(b), nil
			}
		}

		args := []string{"is", ref, "--property", prop}
		if surface != "" {
			args = append(args, "--surface", surface)
		}
		env, dataMap, out, cliErr := d.runCLI(ctx, args, timeout)
		if cliErr != nil {
			return "", cliErr
		}
		if !env.isOK(out) {
			return "", fmt.Errorf("desktop property %q check failed: %s", prop, env.errorMessage(out))
		}
		if b, ok := parseDesktopBoolFromData(dataMap, prop, out.Stdout); ok {
			return strconv.FormatBool(b), nil
		}
		return "", fmt.Errorf("desktop property %q did not return a boolean value", prop)
	default:
		if ffiResp, ok := d.tryFFIPoll(ctx, DesktopFFIRequest{
			ABIVersion: DesktopFFIABIVersion,
			Command:    "get",
			App:        activeApp,
			Surface:    strings.TrimSpace(surface),
			Ref:        ref,
			Property:   prop,
		}, timeout); ok {
			if val := extractDesktopPropString(ffiResp.Data, prop, ffiResp.Raw); val != "" {
				return val, nil
			}
		}

		args := []string{"get", prop, ref}
		if surface != "" {
			args = append(args, "--surface", surface)
		}
		env, dataMap, out, cliErr := d.runCLI(ctx, args, timeout)
		if cliErr == nil && env.isOK(out) {
			if val := extractDesktopPropString(dataMap, prop, out.Stdout); val != "" {
				return val, nil
			}
		}
		if node, ok := findDesktopNodeByRef(nodes, ref); ok {
			switch prop {
			case "name", "title":
				if node.Name != "" {
					return node.Name, nil
				}
			case "value", "text":
				if node.Value != "" {
					return node.Value, nil
				}
				if node.Name != "" {
					return node.Name, nil
				}
			case "role":
				if node.Role != "" {
					return node.Role, nil
				}
			case "native_id":
				if node.NativeID != "" {
					return node.NativeID, nil
				}
			}
		}
		if cliErr != nil {
			return "", cliErr
		}
		if !env.isOK(out) {
			return "", fmt.Errorf("desktop property %q get failed: %s", prop, env.errorMessage(out))
		}
		return "", nil
	}
}

func parseDesktopBoolFromData(dataMap map[string]any, prop, stdout string) (bool, bool) {
	for _, k := range []string{"value", prop, "result", "is"} {
		if dataMap == nil {
			break
		}
		raw, exists := dataMap[k]
		if !exists || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case bool:
			return v, true
		case string:
			if parsed, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
				return parsed, true
			}
		}
	}
	trimmed := strings.TrimSpace(strings.ToLower(stdout))
	if trimmed == "true" {
		return true, true
	}
	if trimmed == "false" {
		return false, true
	}
	return false, false
}

func extractDesktopPropString(dataMap map[string]any, prop, stdout string) string {
	for _, k := range []string{prop, "value", "text", "result", "name"} {
		if val := stringFromData(dataMap, k); val != "" {
			return val
		}
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed != "" && !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return trimmed
	}
	return ""
}

func findDesktopNodeByRef(nodes []desktopNode, ref string) (desktopNode, bool) {
	for _, n := range nodes {
		if n.Ref == ref {
			return n, true
		}
	}
	return desktopNode{}, false
}

// NotificationText inspects OS/app notification text from the notification surface or current skeleton snapshot.
func (d *DesktopDriver) NotificationText(ctx context.Context) (string, error) {
	snap, nodes, err := d.SnapshotWithSurface(ctx, "notification")
	if err == nil {
		if txt := flattenDesktopNodesText(nodes); txt != "" {
			return txt, nil
		}
		if strings.TrimSpace(snap) != "" && snap != "{}" && snap != "[]" && snap != "null" {
			return snap, nil
		}
	}

	snapAll, nodesAll, errAll := d.SnapshotWithSurface(ctx, "")
	if errAll != nil {
		if err != nil {
			return "", err
		}
		return "", errAll
	}
	if txt := flattenDesktopNodesText(nodesAll); txt != "" {
		return txt, nil
	}
	return snapAll, nil
}

func (d *DesktopDriver) resolveAppName(step spec.Step) string {
	if step.Input != nil && strings.TrimSpace(step.Input.App) != "" {
		return strings.TrimSpace(step.Input.App)
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if strings.TrimSpace(d.cfg.AppName) != "" {
		return strings.TrimSpace(d.cfg.AppName)
	}
	return d.activeApp
}

func (d *DesktopDriver) execLaunch(ctx context.Context, step spec.Step, withCDP bool, timeout time.Duration, started time.Time) (ActionResult, error) {
	app := d.resolveAppName(step)
	if app == "" {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-SCHEMA-001",
			ErrorMsg:    fmt.Sprintf("step %s action %q requires input.app or environment.appName", step.ID, step.Action),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	d.mu.RLock()
	desktopArgs := append([]string(nil), d.cfg.DesktopArgs...)
	d.mu.RUnlock()

	args := []string{"launch", app}
	if withCDP {
		args = append(args, "--cdp")
	}
	args = append(args, "--activate", "--no-attach")
	for _, da := range desktopArgs {
		if strings.TrimSpace(da) != "" {
			args = append(args, "--arg", da)
		}
	}

	env, dataMap, out, err := d.runCLI(ctx, args, timeout)
	if err != nil {
		code, disp := ClassifyDriverError(step.Action, out.ExitCode, err.Error(), out.TimedOut)
		return ActionResult{
			OK:          false,
			ErrorCode:   code,
			ErrorMsg:    err.Error(),
			Disposition: disp,
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	// Recover once when Electron/Chromium was already running without a debug port.
	if withCDP && !env.isOK(out) && isCDPRequiresFreshLaunch(env) {
		_ = d.CloseApp(ctx, app, true)
		_, _, _, _ = d.runCLI(ctx, []string{"wait", "--event", "app-terminated", "--app", app, "--timeout", "10000"}, 12*time.Second)
		env, dataMap, out, err = d.runCLI(ctx, args, timeout)
		if err != nil {
			code, disp := ClassifyDriverError(step.Action, out.ExitCode, err.Error(), out.TimedOut)
			return ActionResult{
				OK:          false,
				ErrorCode:   code,
				ErrorMsg:    err.Error(),
				Disposition: disp,
				DurationMS:  time.Since(started).Milliseconds(),
			}, nil
		}
	}

	if !env.isOK(out) {
		return d.failureActionResult(step.Action, env, out, started), nil
	}

	appName := stringFromData(dataMap, "app")
	if appName == "" {
		appName = app
	}
	d.mu.Lock()
	d.activeApp = appName
	d.mu.Unlock()

	dataOut := map[string]any{"app": appName}
	if withCDP {
		cdpPort := extractCDPPort(dataMap)
		if cdpPort <= 0 {
			return ActionResult{
				OK:          false,
				ErrorCode:   "ASY-DRV-ERR",
				ErrorMsg:    fmt.Sprintf("launch_cdp did not return a valid cdp.port for %q", appName),
				Disposition: Disposition{Delivery: "delivered", Retry: RetryUnsafe},
				DurationMS:  time.Since(started).Milliseconds(),
			}, nil
		}
		dataOut["cdpPort"] = cdpPort
	}

	waitTreeMS := defaultWaitTreeMS
	if step.Input != nil && step.Input.WaitTreeMS > 0 {
		waitTreeMS = step.Input.WaitTreeMS
	}
	snap, nodes, pollErr := d.pollAXSkeletonReady(ctx, appName, time.Duration(waitTreeMS)*time.Millisecond)
	if pollErr != nil {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-DRV-TIMEOUT",
			ErrorMsg:    pollErr.Error(),
			Disposition: Disposition{Delivery: "unknown", Retry: RetryUnknown, OutcomeUnknown: true},
			Data:        dataOut,
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}
	dataOut["axNodes"] = len(nodes)

	return ActionResult{
		OK:          true,
		Snapshot:    snap,
		Disposition: Disposition{Delivery: "delivered", Retry: RetrySafe},
		Data:        dataOut,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

func (d *DesktopDriver) pollAXSkeletonReady(ctx context.Context, appName string, maxWait time.Duration) (string, []desktopNode, error) {
	if maxWait <= 0 {
		maxWait = defaultWaitTreeMS * time.Millisecond
	}
	d.mu.RLock()
	interval := d.axPollInterval
	d.mu.RUnlock()
	if interval <= 0 {
		interval = defaultAXPollInterval
	}

	deadline := time.Now().Add(maxWait)
	var lastErr error
	for {
		snap, nodes, err := d.SnapshotWithSurface(ctx, "")
		if err == nil && len(nodes) > 0 {
			return snap, nodes, nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("AX skeleton tree for %q remained empty", appName)
		}
		if time.Now().After(deadline) {
			return "", nil, fmt.Errorf("wait for cold AX skeleton (%s): %w", appName, lastErr)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (d *DesktopDriver) execTargetCommand(ctx context.Context, cliVerb string, step spec.Step, surface string, timeout time.Duration, started time.Time) (ActionResult, error) {
	if step.Target == nil {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-SCHEMA-001",
			ErrorMsg:    fmt.Sprintf("step %s action %q requires target", step.ID, step.Action),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	snap, nodes, err := d.SnapshotWithSurface(ctx, surface)
	if err != nil {
		code, disp := ClassifyDriverError(step.Action, 1, err.Error(), false)
		return ActionResult{
			OK:          false,
			ErrorCode:   code,
			ErrorMsg:    err.Error(),
			Disposition: disp,
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	ref, matchedBy, matchedLoc, attempts := resolveDesktopTarget(nodes, *step.Target)
	if ref == "" {
		return ActionResult{
			OK:          false,
			Snapshot:    snap,
			ErrorCode:   "ASY-RUN-LOCATOR",
			ErrorMsg:    fmt.Sprintf("desktop element not found for step %s across %d locators", step.ID, len(attempts)),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetrySafe},
			Attempts:    attempts,
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	args := []string{cliVerb, ref}
	if surface != "" {
		args = append(args, "--surface", surface)
	}
	env, dataMap, out, cliErr := d.runCLI(ctx, args, timeout)
	if cliErr != nil {
		code, disp := ClassifyDriverError(step.Action, out.ExitCode, cliErr.Error(), out.TimedOut)
		return ActionResult{
			OK:             false,
			Snapshot:       snap,
			ErrorCode:      code,
			ErrorMsg:       cliErr.Error(),
			Disposition:    disp,
			MatchedBy:      matchedBy,
			MatchedLocator: matchedLoc,
			Attempts:       attempts,
			DurationMS:     time.Since(started).Milliseconds(),
		}, nil
	}
	if !env.isOK(out) {
		res := d.failureActionResult(step.Action, env, out, started)
		res.Snapshot = snap
		res.MatchedBy = matchedBy
		res.MatchedLocator = matchedLoc
		res.Attempts = attempts
		return res, nil
	}

	return ActionResult{
		OK:             true,
		Snapshot:       snap,
		Disposition:    parseDesktopDisposition(env, dataMap, step.Action, out, true),
		MatchedBy:      matchedBy,
		MatchedLocator: matchedLoc,
		Attempts:       attempts,
		DurationMS:     time.Since(started).Milliseconds(),
		Data:           dataMap,
	}, nil
}

func (d *DesktopDriver) execSetValue(ctx context.Context, act string, step spec.Step, surface string, timeout time.Duration, started time.Time) (ActionResult, error) {
	if step.Target == nil {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-SCHEMA-001",
			ErrorMsg:    fmt.Sprintf("step %s action %q requires target", step.ID, step.Action),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	valPtr, valErr := resolveStepInputValue(step.Input)
	if valErr != nil {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-DRV-ERR",
			ErrorMsg:    valErr.Error(),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}
	if valPtr == nil {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-SCHEMA-001",
			ErrorMsg:    fmt.Sprintf("step %s action %q requires input.value or input.secretRef", step.ID, step.Action),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}
	val := *valPtr

	snap, nodes, err := d.SnapshotWithSurface(ctx, surface)
	if err != nil {
		code, disp := ClassifyDriverError(step.Action, 1, err.Error(), false)
		return ActionResult{
			OK:          false,
			ErrorCode:   code,
			ErrorMsg:    err.Error(),
			Disposition: disp,
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	ref, matchedBy, matchedLoc, attempts := resolveDesktopTarget(nodes, *step.Target)
	if ref == "" {
		return ActionResult{
			OK:          false,
			Snapshot:    snap,
			ErrorCode:   "ASY-RUN-LOCATOR",
			ErrorMsg:    fmt.Sprintf("desktop element not found for step %s across %d locators", step.ID, len(attempts)),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetrySafe},
			Attempts:    attempts,
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	verb := "set-value"
	if act == "type" {
		verb = "type"
	}
	args := []string{verb, ref, val}
	if surface != "" {
		args = append(args, "--surface", surface)
	}

	env, dataMap, out, cliErr := d.runCLI(ctx, args, timeout)
	if cliErr != nil {
		code, disp := ClassifyDriverError(step.Action, out.ExitCode, cliErr.Error(), out.TimedOut)
		return ActionResult{
			OK:             false,
			Snapshot:       snap,
			ErrorCode:      code,
			ErrorMsg:       cliErr.Error(),
			Disposition:    disp,
			MatchedBy:      matchedBy,
			MatchedLocator: matchedLoc,
			Attempts:       attempts,
			DurationMS:     time.Since(started).Milliseconds(),
		}, nil
	}

	if env.isOK(out) {
		return ActionResult{
			OK:             true,
			Snapshot:       snap,
			Disposition:    parseDesktopDisposition(env, dataMap, step.Action, out, true),
			MatchedBy:      matchedBy,
			MatchedLocator: matchedLoc,
			Attempts:       attempts,
			DurationMS:     time.Since(started).Milliseconds(),
			Data:           dataMap,
		}, nil
	}

	failRes := d.failureActionResult(step.Action, env, out, started)
	failRes.Snapshot = snap
	failRes.MatchedBy = matchedBy
	failRes.MatchedLocator = matchedLoc
	failRes.Attempts = attempts

	// ADR-005: only fall back to clear+type if upstream explicitly declared disposition.retry == safe.
	if verb == "set-value" && IsSafeToAutoRetry(failRes.Disposition) {
		clearArgs := []string{"clear", ref}
		if surface != "" {
			clearArgs = append(clearArgs, "--surface", surface)
		}
		cEnv, _, cOut, cErr := d.runCLI(ctx, clearArgs, timeout)
		if cErr != nil || !cEnv.isOK(cOut) {
			if cErr != nil {
				failRes.ErrorMsg = cErr.Error()
			} else {
				failRes = d.failureActionResult(step.Action, cEnv, cOut, started)
			}
			return failRes, nil
		}

		typeArgs := []string{"type", ref, val}
		if surface != "" {
			typeArgs = append(typeArgs, "--surface", surface)
		}
		tEnv, tData, tOut, tErr := d.runCLI(ctx, typeArgs, timeout)
		if tErr != nil {
			code, disp := ClassifyDriverError("type", tOut.ExitCode, tErr.Error(), tOut.TimedOut)
			return ActionResult{
				OK:             false,
				Snapshot:       snap,
				ErrorCode:      code,
				ErrorMsg:       tErr.Error(),
				Disposition:    disp,
				MatchedBy:      matchedBy,
				MatchedLocator: matchedLoc,
				Attempts:       attempts,
				DurationMS:     time.Since(started).Milliseconds(),
			}, nil
		}
		if !tEnv.isOK(tOut) {
			res := d.failureActionResult("type", tEnv, tOut, started)
			res.Snapshot = snap
			res.MatchedBy = matchedBy
			res.MatchedLocator = matchedLoc
			res.Attempts = attempts
			return res, nil
		}
		return ActionResult{
			OK:             true,
			Snapshot:       snap,
			Disposition:    parseDesktopDisposition(tEnv, tData, "type", tOut, true),
			MatchedBy:      matchedBy,
			MatchedLocator: matchedLoc,
			Attempts:       attempts,
			DurationMS:     time.Since(started).Milliseconds(),
			Data:           tData,
		}, nil
	}

	return failRes, nil
}

func (d *DesktopDriver) execShortcutCommand(ctx context.Context, step spec.Step, surface string, timeout time.Duration, started time.Time) (ActionResult, error) {
	if step.Input == nil || strings.TrimSpace(step.Input.Value) == "" {
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-SCHEMA-001",
			ErrorMsg:    fmt.Sprintf("step %s action %q requires input.value shortcut keys", step.ID, step.Action),
			Disposition: Disposition{Delivery: "not_delivered", Retry: RetryUnsafe},
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	keys := strings.TrimSpace(step.Input.Value)
	args := []string{"press", keys}
	if surface != "" {
		args = append(args, "--surface", surface)
	}
	env, dataMap, out, cliErr := d.runCLI(ctx, args, timeout)
	if cliErr != nil {
		code, disp := ClassifyDriverError(step.Action, out.ExitCode, cliErr.Error(), out.TimedOut)
		return ActionResult{
			OK:          false,
			ErrorCode:   code,
			ErrorMsg:    cliErr.Error(),
			Disposition: disp,
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}
	if !env.isOK(out) {
		return d.failureActionResult(step.Action, env, out, started), nil
	}
	return ActionResult{
		OK:          true,
		Disposition: parseDesktopDisposition(env, dataMap, step.Action, out, true),
		Data:        dataMap,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

func (d *DesktopDriver) execWait(ctx context.Context, step spec.Step, surface string, timeout time.Duration, started time.Time) (ActionResult, error) {
	if surface != "" {
		deadline := time.Now().Add(timeout)
		for {
			present, err := d.SurfacePresent(ctx, surface)
			if err == nil && present {
				return ActionResult{
					OK:          true,
					Disposition: Disposition{Delivery: "delivered", Retry: RetrySafe},
					DurationMS:  time.Since(started).Milliseconds(),
				}, nil
			}
			if time.Now().After(deadline) {
				return ActionResult{
					OK:          false,
					ErrorCode:   "ASY-DRV-TIMEOUT",
					ErrorMsg:    fmt.Sprintf("timed out waiting for desktop surface %q", surface),
					Disposition: Disposition{Delivery: "not_delivered", Retry: RetrySafe},
					DurationMS:  time.Since(started).Milliseconds(),
				}, nil
			}
			timer := time.NewTimer(d.axPollInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ActionResult{
					OK:          false,
					ErrorCode:   "ASY-DRV-TIMEOUT",
					ErrorMsg:    ctx.Err().Error(),
					Disposition: Disposition{Delivery: "not_delivered", Retry: RetrySafe},
					DurationMS:  time.Since(started).Milliseconds(),
				}, nil
			case <-timer.C:
			}
		}
	}

	args := []string{"wait"}
	if app := d.resolveAppName(step); app != "" {
		args = append(args, "--app", app)
	}
	args = append(args, "--timeout", strconv.FormatInt(timeout.Milliseconds(), 10))
	env, dataMap, out, err := d.runCLI(ctx, args, timeout)
	if err != nil {
		code, disp := ClassifyDriverError(step.Action, out.ExitCode, err.Error(), out.TimedOut)
		return ActionResult{
			OK:          false,
			ErrorCode:   code,
			ErrorMsg:    err.Error(),
			Disposition: disp,
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}
	if !env.isOK(out) {
		return d.failureActionResult(step.Action, env, out, started), nil
	}
	return ActionResult{
		OK:          true,
		Disposition: parseDesktopDisposition(env, dataMap, step.Action, out, true),
		Data:        dataMap,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

func (d *DesktopDriver) failureActionResult(action string, env desktopCLIEnvelope, out CommandOutput, started time.Time) ActionResult {
	dataMap := env.decodeDataMap()
	msg := env.errorMessage(out)
	disp := parseDesktopDisposition(env, dataMap, action, out, false)

	code := ""
	var outData map[string]any
	if env.Error != nil && strings.TrimSpace(env.Error.Code) != "" {
		upCode := strings.TrimSpace(strings.ToUpper(env.Error.Code))
		outData = map[string]any{"upstreamCode": upCode}
		switch upCode {
		case "POLICY_DENIED", "PERM_DENIED":
			code = "ASY-DRV-POLICY"
			// Enforce ADR-005 + policy containment: never silently auto-retry POLICY_DENIED.
			disp.Retry = RetryUnsafe
			if disp.Delivery == "" {
				disp.Delivery = "rejected"
			}
		default:
			code, _ = ClassifyDriverError(action, out.ExitCode, upCode+" "+msg, out.TimedOut)
		}
	} else {
		code, _ = ClassifyDriverError(action, out.ExitCode, msg, out.TimedOut)
	}

	return ActionResult{
		OK:          false,
		ErrorCode:   code,
		ErrorMsg:    msg,
		Disposition: disp,
		Data:        outData,
		DurationMS:  time.Since(started).Milliseconds(),
	}
}

func (d *DesktopDriver) runCLI(
	ctx context.Context,
	cmdArgs []string,
	timeout time.Duration,
) (desktopCLIEnvelope, map[string]any, CommandOutput, error) {
	d.mu.RLock()
	sessionID := d.sessionID
	headed := d.cfg.Headed
	binary := d.binary
	runner := d.runner
	if timeout <= 0 {
		timeout = d.cfg.DefaultTimeout
	}
	if timeout <= 0 {
		timeout = defaultActionTimeout
	}
	d.mu.RUnlock()

	args := []string{"--json"}
	if sessionID != "" {
		args = append(args, "--session", sessionID)
	}
	if headed {
		args = append(args, "--headed")
	}
	args = append(args, cmdArgs...)

	envVars := append([]string(nil), os.Environ()...)
	if sessionID != "" {
		envVars = append(envVars, "AGENT_DESKTOP_SESSION="+sessionID)
	}

	cmdCtx, cancel := context.WithTimeout(ctx, timeout+defaultCommandPadding)
	defer cancel()

	out, err := runner(cmdCtx, binary, args, envVars)
	if err != nil {
		return desktopCLIEnvelope{}, nil, out, err
	}

	var parsed desktopCLIEnvelope
	if out.Stdout != "" {
		if jErr := json.Unmarshal([]byte(out.Stdout), &parsed); jErr != nil {
			parsed = desktopCLIEnvelope{}
		}
	}
	return parsed, parsed.decodeDataMap(), out, nil
}

type desktopCLIDisposition struct {
	Delivery string `json:"delivery,omitempty"`
	Retry    string `json:"retry,omitempty"`
}

type desktopCLIError struct {
	Code        string                 `json:"code,omitempty"`
	Message     string                 `json:"message,omitempty"`
	Details     map[string]any         `json:"details,omitempty"`
	Disposition *desktopCLIDisposition `json:"disposition,omitempty"`
}

type desktopCLIEnvelope struct {
	OK      *bool            `json:"ok,omitempty"`
	DataRaw json.RawMessage  `json:"data,omitempty"`
	Error   *desktopCLIError `json:"error,omitempty"`
}

func (e desktopCLIEnvelope) isOK(out CommandOutput) bool {
	if out.ExitCode != 0 || out.TimedOut {
		return false
	}
	if e.OK != nil {
		return *e.OK
	}
	return e.Error == nil
}

func (e desktopCLIEnvelope) errorMessage(out CommandOutput) string {
	if e.Error != nil && strings.TrimSpace(e.Error.Message) != "" {
		return strings.TrimSpace(e.Error.Message)
	}
	if e.Error != nil && strings.TrimSpace(e.Error.Code) != "" {
		return strings.TrimSpace(e.Error.Code)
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
	return fmt.Sprintf("agent-desktop exited with code %d", out.ExitCode)
}

func (e desktopCLIEnvelope) decodeDataMap() map[string]any {
	if len(e.DataRaw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(e.DataRaw, &m); err != nil {
		return nil
	}
	return m
}

func (e desktopCLIEnvelope) decodeDataAny() any {
	if len(e.DataRaw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(e.DataRaw, &v); err != nil {
		return nil
	}
	return v
}

func parseDesktopDisposition(env desktopCLIEnvelope, dataMap map[string]any, action string, out CommandOutput, ok bool) Disposition {
	var rawDelivery, rawRetry string
	if env.Error != nil && env.Error.Disposition != nil {
		rawDelivery = env.Error.Disposition.Delivery
		rawRetry = env.Error.Disposition.Retry
	}
	if rawRetry == "" && dataMap != nil {
		if dMap, exists := dataMap["disposition"].(map[string]any); exists {
			rawDelivery = stringFromData(dMap, "delivery")
			rawRetry = stringFromData(dMap, "retry")
		}
	}

	if rawRetry != "" || rawDelivery != "" {
		retry := RetryUnknown
		switch strings.ToLower(strings.TrimSpace(rawRetry)) {
		case "safe":
			retry = RetrySafe
		case "unsafe":
			retry = RetryUnsafe
		case "unknown":
			retry = RetryUnknown
		}
		del := strings.ToLower(strings.TrimSpace(rawDelivery))
		if del == "" {
			if ok {
				del = "delivered"
			} else {
				del = "unknown"
			}
		}
		return Disposition{
			Delivery:       del,
			Retry:          retry,
			OutcomeUnknown: del == "unknown" || del == "uncertain" || retry == RetryUnknown,
		}
	}

	if ok {
		return Disposition{Delivery: "delivered", Retry: RetrySafe}
	}
	_, fallback := ClassifyDriverError(action, out.ExitCode, env.errorMessage(out), out.TimedOut)
	return fallback
}

func isCDPRequiresFreshLaunch(env desktopCLIEnvelope) bool {
	if env.Error == nil || env.Error.Details == nil {
		return false
	}
	kind, _ := env.Error.Details["kind"].(string)
	return strings.EqualFold(strings.TrimSpace(kind), "cdp_requires_fresh_launch")
}

func extractCDPPort(data map[string]any) int {
	if p := intFromData(data, "cdpPort"); p > 0 {
		return p
	}
	if cdpMap, ok := data["cdp"].(map[string]any); ok {
		return intFromData(cdpMap, "port")
	}
	return 0
}

type desktopNode struct {
	Ref      string
	Role     string
	Name     string
	NativeID string
	Value    string
}

func collectDesktopNodes(v any) []desktopNode {
	var out []desktopNode
	var walk func(any)
	walk = func(cur any) {
		switch x := cur.(type) {
		case map[string]any:
			ref := firstNonEmptyString(
				stringFromAny(x["ref"]),
				stringFromAny(x["ref_id"]),
				stringFromAny(x["id"]),
			)
			role := stringFromAny(x["role"])
			name := firstNonEmptyString(
				stringFromAny(x["name"]),
				stringFromAny(x["title"]),
				stringFromAny(x["label"]),
				stringFromAny(x["description"]),
			)
			nativeID := firstNonEmptyString(
				stringFromAny(x["native_id"]),
				stringFromAny(x["nativeId"]),
				stringFromAny(x["identifier"]),
			)
			val := firstNonEmptyString(
				stringFromAny(x["value"]),
				stringFromAny(x["text"]),
			)
			if strings.HasPrefix(ref, "@") || role != "" || nativeID != "" {
				out = append(out, desktopNode{
					Ref:      ref,
					Role:     role,
					Name:     name,
					NativeID: nativeID,
					Value:    val,
				})
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, item := range x {
				walk(item)
			}
		}
	}
	walk(v)
	return out
}

func resolveDesktopTarget(nodes []desktopNode, target spec.Target) (string, string, *spec.Locator, []LocatorAttempt) {
	chain := append([]spec.Locator{target.Primary}, target.Fallbacks...)
	attempts := make([]LocatorAttempt, 0, len(chain))

	for i := range chain {
		loc := chain[i]
		label := fmt.Sprintf("fallback[%d]", i-1)
		if i == 0 {
			label = "primary"
		}
		ref := matchDesktopLocator(nodes, loc)
		if ref != "" {
			attempts = append(attempts, LocatorAttempt{
				Label:  label,
				By:     loc.By,
				Status: "matched",
			})
			matched := loc
			return ref, label, &matched, attempts
		}
		attempts = append(attempts, LocatorAttempt{
			Label:  label,
			By:     loc.By,
			Status: "miss",
			Error:  "no desktop node matched locator",
		})
	}
	return "", "", nil, attempts
}

func matchDesktopLocator(nodes []desktopNode, loc spec.Locator) string {
	exact := loc.Exact != nil && *loc.Exact
	by := strings.ToLower(strings.TrimSpace(loc.By))
	roleWant := strings.ToLower(strings.TrimSpace(loc.Role))
	nameWant := strings.TrimSpace(loc.Name)
	valWant := strings.TrimSpace(loc.Value)

	for _, n := range nodes {
		if !strings.HasPrefix(n.Ref, "@") {
			continue
		}
		switch by {
		case "desktop_role_name", "role":
			if roleWant != "" && !strings.Contains(strings.ToLower(n.Role), roleWant) {
				continue
			}
			if nameWant == "" || matchLabel(n.Name, nameWant, exact) {
				return n.Ref
			}
		case "native_id":
			if valWant != "" && strings.EqualFold(n.NativeID, valWant) {
				return n.Ref
			}
		case "label", "hint":
			want := valWant
			if want == "" {
				want = nameWant
			}
			if want != "" && matchLabel(n.Name, want, exact) {
				return n.Ref
			}
		case "text":
			want := valWant
			if want == "" {
				want = nameWant
			}
			if want != "" && (matchLabel(n.Name, want, exact) || matchLabel(n.Value, want, exact)) {
				return n.Ref
			}
		}
	}
	return ""
}

func matchLabel(actual, want string, exact bool) bool {
	if exact {
		return actual == want
	}
	return strings.Contains(strings.ToLower(actual), strings.ToLower(want))
}

func flattenDesktopNodesText(nodes []desktopNode) string {
	var parts []string
	seen := make(map[string]bool)
	for _, n := range nodes {
		for _, candidate := range []string{n.Name, n.Value} {
			c := strings.TrimSpace(candidate)
			if c != "" && !seen[c] {
				seen[c] = true
				parts = append(parts, c)
			}
		}
	}
	return strings.Join(parts, " | ")
}

func jsonMatchesNeedle(v any, needle string) bool {
	if v == nil || needle == "" {
		return false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(b)), needle)
}

func stringFromAny(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
