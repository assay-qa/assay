package driver

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/spec"
)

// StartRecording starts cursor-annotated video capture (and optional contact sheet) for the active session.
func (b *BrowserDriver) StartRecording(ctx context.Context, videoPath string, contactSheet bool) error {
	b.mu.RLock()
	timeout := b.cfg.DefaultTimeout
	b.mu.RUnlock()

	args := []string{"record", "start", videoPath, "--cursor"}
	if contactSheet {
		args = append(args, "--contact-sheet")
	}
	res, out, err := b.runCLI(ctx, args, timeout, nil)
	if err != nil {
		return err
	}
	if !res.ok(out) {
		return fmt.Errorf("record start failed: %s", res.errorMessage(out))
	}
	return nil
}

// StopRecording finalizes active video capture for the session.
func (b *BrowserDriver) StopRecording(ctx context.Context) error {
	b.mu.RLock()
	timeout := b.cfg.DefaultTimeout
	b.mu.RUnlock()

	res, out, err := b.runCLI(ctx, []string{"record", "stop"}, timeout, nil)
	if err != nil {
		return err
	}
	if !res.ok(out) {
		return fmt.Errorf("record stop failed: %s", res.errorMessage(out))
	}
	return nil
}

// StartHAR begins network HAR recording for the active session.
func (b *BrowserDriver) StartHAR(ctx context.Context) error {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	res, out, err := b.runCLI(ctx, []string{"network", "har", "start"}, timeout, nil)
	if err != nil {
		return err
	}
	if !res.ok(out) {
		return fmt.Errorf("network har start failed: %s", res.errorMessage(out))
	}
	return nil
}

// StopHAR stops HAR recording and writes the raw HAR archive to harPath.
func (b *BrowserDriver) StopHAR(ctx context.Context, harPath string) error {
	b.mu.RLock()
	timeout := b.cfg.DefaultTimeout
	b.mu.RUnlock()

	res, out, err := b.runCLI(ctx, []string{"network", "har", "stop", harPath}, timeout, nil)
	if err != nil {
		return err
	}
	if !res.ok(out) {
		return fmt.Errorf("network har stop failed: %s", res.errorMessage(out))
	}
	return nil
}

// Screenshot captures a PNG screenshot of the current page (optionally annotated with refs).
func (b *BrowserDriver) Screenshot(ctx context.Context, path string, annotate bool) error {
	b.mu.RLock()
	timeout := b.cfg.DefaultTimeout
	b.mu.RUnlock()

	args := []string{"screenshot", path}
	if annotate {
		args = append(args, "--annotate")
	}
	res, out, err := b.runCLI(ctx, args, timeout, nil)
	if err != nil {
		return err
	}
	if !res.ok(out) {
		return fmt.Errorf("screenshot failed: %s", res.errorMessage(out))
	}
	return nil
}

// CompactSnapshot captures a compact accessibility tree (`snapshot -c`) suitable for structural diffs.
func (b *BrowserDriver) CompactSnapshot(ctx context.Context) (string, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	res, out, err := b.runCLI(ctx, []string{"snapshot", "-c"}, timeout, nil)
	if err != nil {
		return "", err
	}
	if !res.ok(out) {
		return "", fmt.Errorf("compact snapshot failed: %s", res.errorMessage(out))
	}
	if snap, ok := res.Data["snapshot"].(string); ok && snap != "" {
		return snap, nil
	}
	return out.Stdout, nil
}

// DiffSnapshot computes a compact structural diff against baselinePath using `diff snapshot -c --baseline`.
// Note: intentionally omits `-i` because agent-browser@0.43.0 `diff snapshot` rejects `-i`.
func (b *BrowserDriver) DiffSnapshot(ctx context.Context, baselinePath string) (string, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	res, out, err := b.runCLI(ctx, []string{"diff", "snapshot", "-c", "--baseline", baselinePath}, timeout, nil)
	if err != nil {
		return "", err
	}
	if !res.ok(out) {
		return "", fmt.Errorf("diff snapshot failed: %s", res.errorMessage(out))
	}
	if diff, ok := res.Data["diff"].(string); ok && diff != "" {
		return diff, nil
	}
	if text, ok := res.Data["text"].(string); ok && text != "" {
		return text, nil
	}
	return out.Stdout, nil
}

// ElementBox resolves target through the ADR-004 chain and returns its bounding box in CSS pixels.
func (b *BrowserDriver) ElementBox(ctx context.Context, target spec.Target) (Box, bool, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	sel, err := b.resolveProbeSelector(ctx, target, timeout)
	if err != nil {
		return Box{}, false, nil
	}
	res, out, err := b.runCLI(ctx, []string{"get", "box", sel}, timeout, nil)
	if err != nil {
		return Box{}, false, err
	}
	if !res.ok(out) {
		return Box{}, false, nil
	}

	rawBox := res.Data
	if nested, ok := res.Data["box"].(map[string]any); ok {
		rawBox = nested
	}
	x, okX := floatFromMap(rawBox, "x")
	y, okY := floatFromMap(rawBox, "y")
	w, okW := floatFromMap(rawBox, "width")
	h, okH := floatFromMap(rawBox, "height")
	if !okX || !okY || !okW || !okH || w <= 0 || h <= 0 {
		return Box{}, false, nil
	}
	return Box{X: x, Y: y, Width: w, Height: h}, true, nil
}

// ViewportScale queries `window.devicePixelRatio` so CSS boxes map cleanly to screenshot pixels.
func (b *BrowserDriver) ViewportScale(ctx context.Context) (float64, error) {
	b.mu.RLock()
	timeout := b.cfg.ProbeTimeout
	b.mu.RUnlock()

	res, out, err := b.runCLI(ctx, []string{"eval", "window.devicePixelRatio || 1"}, timeout, nil)
	if err != nil || !res.ok(out) {
		return 1.0, err
	}
	if dpr, ok := floatFromMap(res.Data, "result"); ok && dpr > 0 {
		return dpr, nil
	}
	if raw, ok := res.Data["result"].(string); ok {
		if parsed, pErr := strconv.ParseFloat(strings.TrimSpace(raw), 64); pErr == nil && parsed > 0 {
			return parsed, nil
		}
	}
	return 1.0, nil
}

func floatFromMap(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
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

// Ensure time import remains referenced when timeout durations are typed explicitly.
var _ = time.Second
