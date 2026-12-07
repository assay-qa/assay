package driver

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/spec"
)

// HybridElectronBridge coordinates DesktopDriver (`agent-desktop`) and BrowserDriver (`agent-browser connect <port>`)
// for mixed desktop + Electron webview specifications (PRD-007, SRS-008, TSD-MOD-03).
type HybridElectronBridge struct {
	mu           sync.Mutex
	desktop      *DesktopDriver
	web          *BrowserDriver
	sessionID    string
	webSessionID string
	cdpPort      int
	cdpConnected bool
	webOpened    bool
}

// NewHybridElectronBridge constructs a HybridElectronBridge over desktop and browser drivers.
func NewHybridElectronBridge(desktop *DesktopDriver, web *BrowserDriver) *HybridElectronBridge {
	if desktop == nil {
		desktop = NewDesktopDriver()
	}
	if web == nil {
		web = NewBrowserDriver()
	}
	return &HybridElectronBridge{
		desktop: desktop,
		web:     web,
	}
}

// Desktop returns the underlying DesktopDriver adapter.
func (h *HybridElectronBridge) Desktop() *DesktopDriver {
	return h.desktop
}

// Web returns the underlying BrowserDriver adapter.
func (h *HybridElectronBridge) Web() *BrowserDriver {
	return h.web
}

// Target identifies this multiplexed bridge as the hybrid-electron driver.
func (h *HybridElectronBridge) Target() Target {
	return TargetHybrid
}

// SupportsTarget allows both "desktop" and "web" steps inside a hybrid-electron spec.
func (h *HybridElectronBridge) SupportsTarget(target Target) bool {
	return target == TargetDesktop || target == TargetWeb
}

// ConfigureSession forwards session configuration (URL, allowedDomains, appName, headed, timeouts) to both drivers.
func (h *HybridElectronBridge) ConfigureSession(cfg SessionConfig) {
	h.desktop.ConfigureSession(cfg)
	h.web.ConfigureSession(cfg)
}

// OpenSession starts the desktop session and prepares the paired web CDP session identifier.
func (h *HybridElectronBridge) OpenSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("sessionID must be non-empty")
	}
	h.mu.Lock()
	h.sessionID = sessionID
	h.webSessionID = sessionID + "_web"
	h.cdpPort = 0
	h.cdpConnected = false
	h.webOpened = false
	h.mu.Unlock()

	return h.desktop.OpenSession(ctx, sessionID)
}

// ExecuteStep multiplexes each step to DesktopDriver or BrowserDriver based on step.DriverTarget,
// automatically attaching BrowserDriver via CDP when desktop `launch_cdp` returns a debug port.
func (h *HybridElectronBridge) ExecuteStep(ctx context.Context, step spec.Step) (ActionResult, error) {
	switch Target(strings.TrimSpace(step.DriverTarget)) {
	case TargetDesktop:
		res, err := h.desktop.ExecuteStep(ctx, step)
		if err != nil || !res.OK {
			return res, err
		}
		if strings.EqualFold(strings.TrimSpace(step.Action), "launch_cdp") {
			if port := intFromData(res.Data, "cdpPort"); port > 0 {
				h.mu.Lock()
				webSess := h.webSessionID
				h.mu.Unlock()
				if cErr := h.web.ConnectCDP(ctx, webSess, port); cErr != nil {
					res.OK = false
					res.ErrorCode = "ASY-DRV-INFRA"
					res.ErrorMsg = cErr.Error()
					res.Disposition = Disposition{Delivery: "delivered", Retry: RetrySafe}
					return res, nil
				}
				h.mu.Lock()
				h.cdpPort = port
				h.cdpConnected = true
				h.mu.Unlock()
				if res.Data == nil {
					res.Data = make(map[string]any)
				}
				res.Data["cdpConnected"] = true
			}
		}
		return res, nil

	case TargetWeb:
		act := strings.ToLower(strings.TrimSpace(step.Action))
		if act == "connect_cdp" {
			port := 0
			if step.Input != nil && strings.TrimSpace(step.Input.Value) != "" {
				parsed, pErr := strconv.Atoi(strings.TrimSpace(step.Input.Value))
				if pErr == nil {
					port = parsed
				}
			}
			h.mu.Lock()
			if port <= 0 {
				port = h.cdpPort
			}
			webSess := h.webSessionID
			h.mu.Unlock()
			if cErr := h.web.ConnectCDP(ctx, webSess, port); cErr != nil {
				return ActionResult{
					OK:          false,
					ErrorCode:   "ASY-DRV-INFRA",
					ErrorMsg:    cErr.Error(),
					Disposition: Disposition{Delivery: "not_delivered", Retry: RetrySafe},
				}, nil
			}
			h.mu.Lock()
			h.cdpPort = port
			h.cdpConnected = true
			h.mu.Unlock()
			return ActionResult{
				OK:          true,
				Disposition: Disposition{Delivery: "delivered", Retry: RetrySafe},
				Data:        map[string]any{"cdpPort": port, "cdpConnected": true},
			}, nil
		}

		h.mu.Lock()
		connected := h.cdpConnected || h.webOpened
		port := h.cdpPort
		webSess := h.webSessionID
		h.mu.Unlock()

		if !connected {
			if port > 0 {
				if err := h.web.ConnectCDP(ctx, webSess, port); err != nil {
					return ActionResult{
						OK:          false,
						ErrorCode:   "ASY-DRV-INFRA",
						ErrorMsg:    err.Error(),
						Disposition: Disposition{Delivery: "not_delivered", Retry: RetrySafe},
					}, nil
				}
				h.mu.Lock()
				h.cdpConnected = true
				h.mu.Unlock()
			} else {
				if err := h.web.OpenSession(ctx, webSess); err != nil {
					return ActionResult{
						OK:          false,
						ErrorCode:   "ASY-DRV-INFRA",
						ErrorMsg:    err.Error(),
						Disposition: Disposition{Delivery: "not_delivered", Retry: RetrySafe},
					}, nil
				}
				h.mu.Lock()
				h.webOpened = true
				h.mu.Unlock()
			}
		}
		return h.web.ExecuteStep(ctx, step)

	default:
		return ActionResult{
			OK:          false,
			ErrorCode:   "ASY-DRV-POLICY",
			ErrorMsg:    fmt.Sprintf("hybrid bridge does not support driverTarget %q", step.DriverTarget),
			Disposition: Disposition{Delivery: "rejected", Retry: RetryUnsafe},
		}, nil
	}
}

// Snapshot prefers webview snapshot when CDP/web session is active, otherwise falls back to desktop AX snapshot.
func (h *HybridElectronBridge) Snapshot(ctx context.Context) (string, error) {
	h.mu.Lock()
	webActive := h.cdpConnected || h.webOpened
	h.mu.Unlock()
	if webActive {
		if snap, err := h.web.Snapshot(ctx); err == nil && strings.TrimSpace(snap) != "" {
			return snap, nil
		}
	}
	return h.desktop.Snapshot(ctx)
}

// CloseSession tears down the CDP browser session first, then closes the desktop app, trace, video, and desktop session.
func (h *HybridElectronBridge) CloseSession(ctx context.Context, sessionID string) error {
	h.mu.Lock()
	webActive := h.cdpConnected || h.webOpened
	webSess := h.webSessionID
	deskSess := h.sessionID
	h.cdpConnected = false
	h.webOpened = false
	h.mu.Unlock()

	if strings.TrimSpace(sessionID) != "" {
		deskSess = sessionID
	}

	var firstErr error
	if webActive {
		if err := h.web.CloseSession(ctx, webSess); err != nil {
			firstErr = err
		}
	}
	if err := h.desktop.CloseSession(ctx, deskSess); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// WebProbe and ExtendedWebProbe delegations:

func (h *HybridElectronBridge) CurrentURL(ctx context.Context) (string, error) {
	return h.web.CurrentURL(ctx)
}

// WaitForURL delegates URL waiting to the underlying BrowserDriver.
func (h *HybridElectronBridge) WaitForURL(ctx context.Context, pattern string, timeout time.Duration) (string, bool, error) {
	return h.web.WaitForURL(ctx, pattern, timeout)
}

// ElementText delegates DOM text lookup to the underlying BrowserDriver.
func (h *HybridElectronBridge) ElementText(ctx context.Context, target spec.Target) (string, error) {
	return h.web.ElementText(ctx, target)
}

// ElementVisible delegates DOM visibility lookup to the underlying BrowserDriver.
func (h *HybridElectronBridge) ElementVisible(ctx context.Context, target spec.Target) (bool, error) {
	return h.web.ElementVisible(ctx, target)
}

// NetworkRequests delegates captured browser network log retrieval to BrowserDriver.
func (h *HybridElectronBridge) NetworkRequests(ctx context.Context, urlFilter, method string) ([]NetworkRequest, error) {
	return h.web.NetworkRequests(ctx, urlFilter, method)
}

// ConsoleMessages delegates browser console log retrieval to BrowserDriver.
func (h *HybridElectronBridge) ConsoleMessages(ctx context.Context) ([]ConsoleMessage, error) {
	return h.web.ConsoleMessages(ctx)
}

// PageErrors delegates uncaught page error retrieval to BrowserDriver.
func (h *HybridElectronBridge) PageErrors(ctx context.Context) ([]PageError, error) {
	return h.web.PageErrors(ctx)
}

// AbortedMockPatterns delegates aborted mock pattern inspection to BrowserDriver.
func (h *HybridElectronBridge) AbortedMockPatterns() []string {
	return h.web.AbortedMockPatterns()
}

// ElementEnabled delegates enabled-state queries to BrowserDriver.
func (h *HybridElectronBridge) ElementEnabled(ctx context.Context, target spec.Target) (bool, error) {
	return h.web.ElementEnabled(ctx, target)
}

// ElementChecked delegates checked-state queries to BrowserDriver.
func (h *HybridElectronBridge) ElementChecked(ctx context.Context, target spec.Target) (bool, error) {
	return h.web.ElementChecked(ctx, target)
}

// A11yViolations delegates accessibility tree checks to BrowserDriver.
func (h *HybridElectronBridge) A11yViolations(ctx context.Context) ([]A11yViolation, error) {
	return h.web.A11yViolations(ctx)
}

// DiffScreenshot delegates pixel diff assertions to BrowserDriver.
func (h *HybridElectronBridge) DiffScreenshot(ctx context.Context, baselinePath string, threshold float64) (PixelDiffResult, error) {
	return h.web.DiffScreenshot(ctx, baselinePath, threshold)
}

// WebVitals delegates Core Web Vitals measurement to BrowserDriver.
func (h *HybridElectronBridge) WebVitals(ctx context.Context) (WebVitals, error) {
	return h.web.WebVitals(ctx)
}

// WindowExists delegates desktop window existence assertions to DesktopDriver.
func (h *HybridElectronBridge) WindowExists(ctx context.Context, appOrTitle string) (bool, error) {
	return h.desktop.WindowExists(ctx, appOrTitle)
}

// SurfacePresent delegates native OS surface existence assertions to DesktopDriver.
func (h *HybridElectronBridge) SurfacePresent(ctx context.Context, surface string) (bool, error) {
	return h.desktop.SurfacePresent(ctx, surface)
}

// NotificationText delegates desktop notification/status text queries to DesktopDriver.
func (h *HybridElectronBridge) NotificationText(ctx context.Context) (string, error) {
	return h.desktop.NotificationText(ctx)
}

// DesktopProperty delegates desktop AX property queries (`desktop_prop`) to DesktopDriver.
func (h *HybridElectronBridge) DesktopProperty(ctx context.Context, target spec.Target, property string) (string, error) {
	return h.desktop.DesktopProperty(ctx, target, property)
}

// StartDesktopVideo delegates ADR-010 external desktop video recording to DesktopDriver.
func (h *HybridElectronBridge) StartDesktopVideo(ctx context.Context, videoPath string) (DesktopVideoMetadata, error) {
	return h.desktop.StartDesktopVideo(ctx, videoPath)
}

// AddVideoSecretBox registers a secret bounding box for desktop/hybrid video drawbox redaction (UNV-03).
func (h *HybridElectronBridge) AddVideoSecretBox(box Box) {
	h.desktop.AddVideoSecretBox(box)
}

// CollectDesktopEvidence delegates ADR-010 desktop trace & video alignment collection to DesktopDriver.
func (h *HybridElectronBridge) CollectDesktopEvidence(ctx context.Context) (DesktopEvidenceSnapshot, error) {
	return h.desktop.CollectDesktopEvidence(ctx)
}

// DesktopScreenshot delegates desktop PNG screenshot capture to DesktopDriver.
func (h *HybridElectronBridge) DesktopScreenshot(ctx context.Context, path string) error {
	return h.desktop.DesktopScreenshot(ctx, path)
}

// Evidence CaptureDriver delegations (preferring connected webview CDP, falling back to DesktopDriver):

// StartRecording delegates web video recording when CDP/web is active, otherwise fails cleanly so DesktopVideoRecorder takes over.
func (h *HybridElectronBridge) StartRecording(ctx context.Context, videoPath string, contactSheet bool) error {
	h.mu.Lock()
	webActive := h.cdpConnected || h.webOpened
	h.mu.Unlock()
	if !webActive {
		return fmt.Errorf("hybrid web CDP session not yet active; deferring to desktop video capture")
	}
	return h.web.StartRecording(ctx, videoPath, contactSheet)
}

// StopRecording delegates stopping web video recording to BrowserDriver.
func (h *HybridElectronBridge) StopRecording(ctx context.Context) error {
	return h.web.StopRecording(ctx)
}

// StartHAR delegates HAR recording start to BrowserDriver when web CDP is active.
func (h *HybridElectronBridge) StartHAR(ctx context.Context) error {
	h.mu.Lock()
	webActive := h.cdpConnected || h.webOpened
	h.mu.Unlock()
	if !webActive {
		return fmt.Errorf("hybrid web CDP session not yet active")
	}
	return h.web.StartHAR(ctx)
}

// StopHAR delegates HAR recording stop to BrowserDriver.
func (h *HybridElectronBridge) StopHAR(ctx context.Context, harPath string) error {
	return h.web.StopHAR(ctx, harPath)
}

// Screenshot captures from BrowserDriver when web CDP is active, otherwise falls back to DesktopDriver.
func (h *HybridElectronBridge) Screenshot(ctx context.Context, path string, annotate bool) error {
	h.mu.Lock()
	webActive := h.cdpConnected || h.webOpened
	h.mu.Unlock()
	if webActive {
		if err := h.web.Screenshot(ctx, path, annotate); err == nil {
			return nil
		}
	}
	return h.desktop.DesktopScreenshot(ctx, path)
}

// CompactSnapshot captures from BrowserDriver when web CDP is active, otherwise falls back to DesktopDriver.
func (h *HybridElectronBridge) CompactSnapshot(ctx context.Context) (string, error) {
	return h.Snapshot(ctx)
}

// DiffSnapshot delegates structural diffing to BrowserDriver.
func (h *HybridElectronBridge) DiffSnapshot(ctx context.Context, baselinePath string) (string, error) {
	return h.web.DiffSnapshot(ctx, baselinePath)
}

// ElementBox delegates bounding-box lookup for secret masking to BrowserDriver.
func (h *HybridElectronBridge) ElementBox(ctx context.Context, target spec.Target) (Box, bool, error) {
	return h.web.ElementBox(ctx, target)
}

// ViewportScale delegates devicePixelRatio queries to BrowserDriver.
func (h *HybridElectronBridge) ViewportScale(ctx context.Context) (float64, error) {
	return h.web.ViewportScale(ctx)
}

var (
	_ Driver                    = (*DesktopDriver)(nil)
	_ ConfigurableSessionDriver = (*DesktopDriver)(nil)
	_ DesktopProbe              = (*DesktopDriver)(nil)
	_ DesktopPropertyProbe      = (*DesktopDriver)(nil)

	_ Driver                    = (*HybridElectronBridge)(nil)
	_ MultiTargetDriver         = (*HybridElectronBridge)(nil)
	_ ConfigurableSessionDriver = (*HybridElectronBridge)(nil)
	_ WebProbe                  = (*HybridElectronBridge)(nil)
	_ ExtendedWebProbe          = (*HybridElectronBridge)(nil)
	_ VitalsProbe               = (*BrowserDriver)(nil)
	_ VitalsProbe               = (*HybridElectronBridge)(nil)
	_ DesktopProbe              = (*HybridElectronBridge)(nil)
	_ DesktopPropertyProbe      = (*HybridElectronBridge)(nil)
)
