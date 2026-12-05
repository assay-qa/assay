package driver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/spec"
)

type recordedDesktopCall struct {
	binary string
	args   []string
	env    []string
}

func TestDesktopDriverCoreCommands(t *testing.T) {
	var mu sync.Mutex
	var calls []recordedDesktopCall
	skeletonAttempts := 0

	fakeRunner := func(_ context.Context, binary string, args []string, env []string) (CommandOutput, error) {
		mu.Lock()
		calls = append(calls, recordedDesktopCall{binary: binary, args: append([]string(nil), args...), env: env})
		mu.Unlock()

		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "session start"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"session_id":"desk_sess_1"}}`}, nil

		case strings.Contains(joined, "launch AcmeNotes --cdp"):
			launchCount := 0
			mu.Lock()
			for _, c := range calls {
				if strings.Contains(strings.Join(c.args, " "), "launch AcmeNotes --cdp") {
					launchCount++
				}
			}
			mu.Unlock()
			if launchCount == 1 {
				return CommandOutput{
					ExitCode: 1,
					Stdout:   `{"ok":false,"error":{"code":"CDP_CONFLICT","message":"already open without debug port","details":{"kind":"cdp_requires_fresh_launch"},"disposition":{"delivery":"not_delivered","retry":"safe"}}}`,
				}, nil
			}
			return CommandOutput{Stdout: `{"ok":true,"data":{"app":"AcmeNotes","cdp":{"port":52090}}}`}, nil

		case strings.Contains(joined, "close-app AcmeNotes"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"closed":true}}`}, nil

		case strings.Contains(joined, "wait --event app-terminated"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"terminated":true}}`}, nil

		case strings.Contains(joined, "snapshot") && strings.Contains(joined, "--skeleton"):
			skeletonAttempts++
			if skeletonAttempts == 1 {
				return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[]}}`}, nil
			}
			return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@w1","role":"window","name":"AcmeNotes"},{"ref":"@n1","role":"statictext","value":"Exported invoice-test.pdf"}]}}`}, nil

		case strings.Contains(joined, "snapshot") && strings.Contains(joined, "--surface sheet"):
			if strings.Contains(joined, "--skeleton") {
				t.Fatalf("native sheet snapshot must omit --skeleton, got args: %v", args)
			}
			return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@f1","role":"textfield","name":"Save As:","native_id":"save-filename-field"},{"ref":"@b1","role":"button","name":"Save"}]}}`}, nil

		case strings.Contains(joined, "snapshot") && strings.Contains(joined, "--surface notification"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@notif1","role":"statictext","name":"Exported invoice-test.pdf"}]}}`}, nil

		case strings.Contains(joined, "set-value @f1 invoice-test.pdf"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"disposition":{"delivery":"delivered","retry":"safe"}}}`}, nil

		case strings.Contains(joined, "click @b1"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"disposition":{"delivery":"delivered","retry":"safe"}}}`}, nil

		case strings.Contains(joined, "list-windows"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"windows":[{"app":"AcmeNotes","title":"AcmeNotes - Invoice"}]}}`}, nil

		case strings.Contains(joined, "list-surfaces"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"surfaces":["window","sheet"]}}`}, nil

		case strings.Contains(joined, "trace show"):
			return CommandOutput{Stdout: `{"ok":true,"data":{"events":[{"event":"click","ts_ms":1700000000100}]}}`}, nil

		case strings.Contains(joined, "session end"):
			return CommandOutput{Stdout: `{"ok":true}`}, nil

		default:
			t.Fatalf("unexpected agent-desktop invocation: %s %v", binary, args)
			return CommandOutput{}, nil
		}
	}

	drv := NewDesktopDriver(
		WithDesktopCommandRunner(fakeRunner),
		WithDesktopAXPollInterval(time.Millisecond),
		WithDesktopProbeTimeout(50*time.Millisecond),
	)
	drv.ConfigureSession(SessionConfig{
		AppName:         "AcmeNotes",
		DesktopArgs:     []string{"--user-data-dir=/tmp/acmenotes"},
		CleanupCloseApp: true,
	})

	ctx := context.Background()
	if err := drv.OpenSession(ctx, "desk_sess_1"); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	launchRes, err := drv.ExecuteStep(ctx, spec.Step{
		ID:           "s1",
		DriverTarget: "desktop",
		Action:       "launch_cdp",
		Input:        &spec.StepInput{App: "AcmeNotes", WaitTreeMS: 500},
	})
	if err != nil || !launchRes.OK {
		t.Fatalf("launch_cdp failed: res=%+v err=%v", launchRes, err)
	}
	if port := intFromData(launchRes.Data, "cdpPort"); port != 52090 {
		t.Fatalf("expected cdpPort 52090, got %v", launchRes.Data)
	}
	if skeletonAttempts != 2 {
		t.Fatalf("expected adaptive polling to retry empty skeleton snapshot once, got %d attempts", skeletonAttempts)
	}

	setRes, err := drv.ExecuteStep(ctx, spec.Step{
		ID:           "s2",
		DriverTarget: "desktop",
		Action:       "set_value",
		Surface:      "sheet",
		Target: &spec.Target{
			Primary: spec.Locator{By: "desktop_role_name", Role: "textfield", Name: "Missing Field"},
			Fallbacks: []spec.Locator{
				{By: "native_id", Value: "save-filename-field"},
			},
		},
		Input: &spec.StepInput{Value: "invoice-test.pdf"},
	})
	if err != nil || !setRes.OK || setRes.MatchedBy != "fallback[0]" {
		t.Fatalf("expected set_value fallback[0] success, got res=%+v err=%v", setRes, err)
	}

	exactTrue := true
	clickRes, err := drv.ExecuteStep(ctx, spec.Step{
		ID:           "s3",
		DriverTarget: "desktop",
		Action:       "click",
		Surface:      "sheet",
		Target: &spec.Target{
			Primary: spec.Locator{By: "desktop_role_name", Role: "button", Name: "Save", Exact: &exactTrue},
		},
	})
	if err != nil || !clickRes.OK || clickRes.MatchedBy != "primary" {
		t.Fatalf("expected Save click success, got res=%+v err=%v", clickRes, err)
	}

	winOK, err := drv.WindowExists(ctx, "AcmeNotes")
	if err != nil || !winOK {
		t.Fatalf("WindowExists failed: ok=%v err=%v", winOK, err)
	}
	surfOK, err := drv.SurfacePresent(ctx, "sheet")
	if err != nil || !surfOK {
		t.Fatalf("SurfacePresent failed: ok=%v err=%v", surfOK, err)
	}
	notif, err := drv.NotificationText(ctx)
	if err != nil || !strings.Contains(notif, "Exported invoice-test.pdf") {
		t.Fatalf("NotificationText mismatch: got %q err=%v", notif, err)
	}

	if err := drv.CloseSession(ctx, "desk_sess_1"); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}

	// Verify session flags and cleanup calls.
	var sawCloseApp, sawTrace, sawSessionEnd bool
	for _, c := range calls {
		if len(c.args) < 3 || c.args[0] != "--json" || c.args[1] != "--session" || c.args[2] != "desk_sess_1" {
			t.Fatalf("every agent-desktop command must include --json --session desk_sess_1, got %v", c.args)
		}
		joined := strings.Join(c.args, " ")
		if strings.Contains(joined, "close-app AcmeNotes") {
			sawCloseApp = true
		}
		if strings.Contains(joined, "trace show --limit 200") {
			sawTrace = true
		}
		if strings.Contains(joined, "session end desk_sess_1") {
			sawSessionEnd = true
		}
	}
	if !sawCloseApp || !sawTrace || !sawSessionEnd {
		t.Fatalf("missing expected CloseSession calls: closeApp=%v trace=%v sessionEnd=%v", sawCloseApp, sawTrace, sawSessionEnd)
	}
}

func TestDesktopDriverADR005DispositionAndPolicyDenied(t *testing.T) {
	ctx := context.Background()

	t.Run("requiresHeaded_without_headed_flag_returns_POLICY_DENIED_without_CLI", func(t *testing.T) {
		cliCalled := false
		drv := NewDesktopDriver(WithDesktopCommandRunner(func(context.Context, string, []string, []string) (CommandOutput, error) {
			cliCalled = true
			return CommandOutput{}, nil
		}))
		res, err := drv.ExecuteStep(ctx, spec.Step{
			ID:             "s_hover",
			DriverTarget:   "desktop",
			Action:         "hover",
			RequiresHeaded: true,
			Target:         &spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "button", Name: "Pay"}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cliCalled {
			t.Fatalf("CLI must not be invoked when requiresHeaded preflight rejects")
		}
		if res.OK || res.ErrorCode != "ASY-DRV-POLICY" || IsSafeToAutoRetry(res.Disposition) {
			t.Fatalf("expected POLICY_DENIED unsafe result, got %+v", res)
		}
		if res.Data["upstreamCode"] != "POLICY_DENIED" {
			t.Fatalf("expected upstreamCode POLICY_DENIED, got %+v", res.Data)
		}
	})

	t.Run("upstream_POLICY_DENIED_maps_to_ASY_DRV_POLICY_and_blocks_retry", func(t *testing.T) {
		drv := NewDesktopDriver(WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "snapshot") {
				return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@b1","role":"button","name":"Pay"}]}}`}, nil
			}
			return CommandOutput{
				ExitCode: 1,
				Stdout:   `{"ok":false,"error":{"code":"POLICY_DENIED","message":"hover requires --headed","disposition":{"delivery":"rejected","retry":"safe"}}}`,
			}, nil
		}))
		res, err := drv.ExecuteStep(ctx, spec.Step{
			ID:           "s_hover",
			DriverTarget: "desktop",
			Action:       "hover",
			Target:       &spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "button", Name: "Pay"}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OK || res.ErrorCode != "ASY-DRV-POLICY" || IsSafeToAutoRetry(res.Disposition) {
			t.Fatalf("expected non-retryable ASY-DRV-POLICY, got %+v", res)
		}
	})

	for _, retryPolicy := range []string{"unsafe", "unknown"} {
		t.Run("set_value_blocks_fallback_when_disposition_retry_"+retryPolicy, func(t *testing.T) {
			var verbs []string
			drv := NewDesktopDriver(WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "snapshot") {
					return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@f1","role":"textfield","name":"Save As:"}]}}`}, nil
				}
				verbs = append(verbs, joined)
				return CommandOutput{
					ExitCode: 1,
					Stdout:   `{"ok":false,"error":{"code":"APP_UNRESPONSIVE","message":"timed out after dispatch","disposition":{"delivery":"uncertain","retry":"` + retryPolicy + `"}}}`,
				}, nil
			}))

			res, err := drv.ExecuteStep(ctx, spec.Step{
				ID:           "s_fill",
				DriverTarget: "desktop",
				Action:       "set_value",
				Target:       &spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "textfield", Name: "Save As:"}},
				Input:        &spec.StepInput{Value: "out.pdf"},
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.OK || len(verbs) != 1 || !IsRetryBlockedError(res.Disposition) {
				t.Fatalf("expected single attempt blocked under ADR-005, got res=%+v verbs=%v", res, verbs)
			}
		})
	}

	t.Run("set_value_falls_back_to_clear_and_type_when_disposition_retry_safe", func(t *testing.T) {
		var verbs []string
		drv := NewDesktopDriver(WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "snapshot") {
				return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@f1","role":"textfield","name":"Save As:"}]}}`}, nil
			}
			verbs = append(verbs, joined)
			if strings.Contains(joined, "set-value") {
				return CommandOutput{
					ExitCode: 1,
					Stdout:   `{"ok":false,"error":{"code":"NOT_EDITABLE","message":"use type fallback","disposition":{"delivery":"not_delivered","retry":"safe"}}}`,
				}, nil
			}
			return CommandOutput{Stdout: `{"ok":true,"data":{"disposition":{"delivery":"delivered","retry":"safe"}}}`}, nil
		}))

		res, err := drv.ExecuteStep(ctx, spec.Step{
			ID:           "s_fill_safe",
			DriverTarget: "desktop",
			Action:       "set_value",
			Target:       &spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "textfield", Name: "Save As:"}},
			Input:        &spec.StepInput{Value: "out.pdf"},
		})
		if err != nil || !res.OK {
			t.Fatalf("expected safe clear+type fallback to succeed, got res=%+v err=%v", res, err)
		}
		if len(verbs) != 3 || !strings.Contains(verbs[1], "clear @f1") || !strings.Contains(verbs[2], "type @f1 out.pdf") {
			t.Fatalf("expected [set-value, clear, type] sequence, got %v", verbs)
		}
	})
}

func TestHybridElectronBridgeStepsAndCleanup(t *testing.T) {
	var order []string
	deskDrv := NewDesktopDriver(
		WithDesktopAXPollInterval(time.Millisecond),
		WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			joined := strings.Join(args, " ")
			order = append(order, "desktop:"+joined)
			switch {
			case strings.Contains(joined, "session start"):
				return CommandOutput{Stdout: `{"ok":true,"data":{"session_id":"hyb_1"}}`}, nil
			case strings.Contains(joined, "launch AcmeNotes --cdp"):
				return CommandOutput{Stdout: `{"ok":true,"data":{"app":"AcmeNotes","cdp":{"port":49152}}}`}, nil
			case strings.Contains(joined, "snapshot"):
				return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@btn1","role":"button","name":"Save"}]}}`}, nil
			case strings.Contains(joined, "click @btn1"):
				return CommandOutput{Stdout: `{"ok":true}`}, nil
			default:
				return CommandOutput{Stdout: `{"ok":true,"data":{"events":[]}}`}, nil
			}
		}),
	)

	webDrv := NewBrowserDriver(
		WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			joined := strings.Join(args, " ")
			order = append(order, "web:"+joined)
			if strings.Contains(joined, "snapshot -i") {
				return CommandOutput{Stdout: `{"success":true,"data":{"snapshot":"- button \"Export PDF\" [ref=e2]"}}`}, nil
			}
			return CommandOutput{Stdout: `{"success":true,"data":{"clicked":true}}`}, nil
		}),
	)

	bridge := NewHybridElectronBridge(deskDrv, webDrv)
	bridge.ConfigureSession(SessionConfig{
		AppName:         "AcmeNotes",
		CleanupCloseApp: true,
	})

	ctx := context.Background()
	if err := bridge.OpenSession(ctx, "hyb_1"); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	// Step 1: desktop launch_cdp auto-connects agent-browser to CDP port 49152.
	r1, err := bridge.ExecuteStep(ctx, spec.Step{
		ID:           "s1",
		DriverTarget: "desktop",
		Action:       "launch_cdp",
		Input:        &spec.StepInput{App: "AcmeNotes", WaitTreeMS: 200},
	})
	if err != nil || !r1.OK || r1.Data["cdpConnected"] != true {
		t.Fatalf("expected launch_cdp + auto CDP connect, got res=%+v err=%v", r1, err)
	}

	// Step 2: web click inside connected Electron webview.
	r2, err := bridge.ExecuteStep(ctx, spec.Step{
		ID:           "s2",
		DriverTarget: "web",
		Action:       "click",
		Target:       &spec.Target{Primary: spec.Locator{By: "role", Role: "button", Name: "Export PDF"}},
	})
	if err != nil || !r2.OK {
		t.Fatalf("expected web click success, got res=%+v err=%v", r2, err)
	}

	// Step 3: desktop click on Save sheet.
	r3, err := bridge.ExecuteStep(ctx, spec.Step{
		ID:           "s3",
		DriverTarget: "desktop",
		Action:       "click",
		Surface:      "sheet",
		Target:       &spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "button", Name: "Save"}},
	})
	if err != nil || !r3.OK {
		t.Fatalf("expected desktop sheet click success, got res=%+v err=%v", r3, err)
	}

	if err := bridge.CloseSession(ctx, "hyb_1"); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}

	// Verify cleanup sequence: web close precedes desktop close-app, trace show, and session end.
	idxWebClose, idxDeskCloseApp, idxTrace, idxSessEnd := -1, -1, -1, -1
	for i, item := range order {
		switch {
		case strings.HasPrefix(item, "web:") && strings.Contains(item, "close"):
			idxWebClose = i
		case strings.HasPrefix(item, "desktop:") && strings.Contains(item, "close-app AcmeNotes"):
			idxDeskCloseApp = i
		case strings.HasPrefix(item, "desktop:") && strings.Contains(item, "trace show"):
			idxTrace = i
		case strings.HasPrefix(item, "desktop:") && strings.Contains(item, "session end hyb_1"):
			idxSessEnd = i
		}
	}
	if idxWebClose < 0 || idxDeskCloseApp < 0 || idxTrace < 0 || idxSessEnd < 0 {
		t.Fatalf("missing teardown events in %v", order)
	}
	if !(idxWebClose < idxDeskCloseApp && idxDeskCloseApp < idxTrace && idxTrace < idxSessEnd) {
		t.Fatalf("unexpected teardown ordering: webClose=%d closeApp=%d trace=%d sessionEnd=%d",
			idxWebClose, idxDeskCloseApp, idxTrace, idxSessEnd)
	}
}

type fakeVideoProcess struct {
	stdout      io.ReadCloser
	pw          *io.PipeWriter
	interrupted atomic.Bool
	waitCh      chan struct{}
	closeOnce   sync.Once
}

func newFakeVideoProcess() *fakeVideoProcess {
	pr, pw := io.Pipe()
	return &fakeVideoProcess{
		stdout: pr,
		pw:     pw,
		waitCh: make(chan struct{}),
	}
}

func (f *fakeVideoProcess) closePipes() {
	f.closeOnce.Do(func() {
		_ = f.pw.Close()
		close(f.waitCh)
	})
}

func (f *fakeVideoProcess) SignalInterrupt() error {
	f.interrupted.Store(true)
	f.closePipes()
	return nil
}

func (f *fakeVideoProcess) Terminate() error {
	f.closePipes()
	return nil
}

func (f *fakeVideoProcess) Wait() error {
	<-f.waitCh
	return nil
}

func (f *fakeVideoProcess) StdoutPipe() io.ReadCloser {
	return f.stdout
}

func TestDesktopVideoRecorderOptionalFFmpegAndTraceSync(t *testing.T) {
	t.Run("missing_ffmpeg_degrades_gracefully", func(t *testing.T) {
		rec := NewDesktopVideoRecorder(DesktopVideoConfig{
			OutputPath: filepath.Join(t.TempDir(), "desktop.webm"),
			LookPath:   func(string) (string, error) { return "", errors.New("not found") },
		})
		meta, err := rec.Start(context.Background())
		if err != nil {
			t.Fatalf("expected nil error when ffmpeg missing, got %v", err)
		}
		if meta.Available || meta.Warning == "" {
			t.Fatalf("expected Available=false with warning, got %+v", meta)
		}
	})

	t.Run("os_specific_ffmpeg_args", func(t *testing.T) {
		dar := BuildFFmpegArgs(DesktopVideoConfig{GOOS: "darwin", ScreenIndex: 1, Framerate: 15, OutputPath: "out.webm"})
		if !containsSlicePair(dar, "-f", "avfoundation") || !containsSlicePair(dar, "-i", "1:none") {
			t.Fatalf("unexpected darwin ffmpeg args: %v", dar)
		}
		lin := BuildFFmpegArgs(DesktopVideoConfig{GOOS: "linux", Display: ":42.0", Framerate: 15, OutputPath: "out.webm"})
		if !containsSlicePair(lin, "-f", "x11grab") || !containsSlicePair(lin, "-i", ":42.0") {
			t.Fatalf("unexpected linux ffmpeg args: %v", lin)
		}
		win := BuildFFmpegArgs(DesktopVideoConfig{GOOS: "windows", Framerate: 15, OutputPath: "out.webm"})
		if !containsSlicePair(win, "-f", "gdigrab") || !containsSlicePair(win, "-i", "desktop") {
			t.Fatalf("unexpected windows ffmpeg args: %v", win)
		}
	})

	t.Run("trace_collected_before_stop_aligns_inside_video_bounds", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
		curTime := baseTime
		var tMu sync.Mutex
		nowFn := func() time.Time {
			tMu.Lock()
			defer tMu.Unlock()
			return curTime
		}
		advance := func(d time.Duration) {
			tMu.Lock()
			curTime = curTime.Add(d)
			tMu.Unlock()
		}

		fakeProc := newFakeVideoProcess()
		rec := NewDesktopVideoRecorder(DesktopVideoConfig{
			OutputPath: filepath.Join(t.TempDir(), "desktop.webm"),
			GOOS:       "darwin",
			LookPath:   func(string) (string, error) { return "/usr/local/bin/ffmpeg", nil },
			Now:        nowFn,
			StartProcess: func(context.Context, string, []string) (VideoProcess, error) {
				return fakeProc, nil
			},
		})

		traceEpoch1 := float64(baseTime.Add(500*time.Millisecond).UnixNano()) / 1e6
		traceEpoch2 := float64(baseTime.Add(1200*time.Millisecond).UnixNano()) / 1e6

		var traceBeforeStop bool
		drv := NewDesktopDriver(
			WithDesktopVideoRecorder(rec),
			WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "session start"):
					advance(200 * time.Millisecond)
					_, _ = io.WriteString(fakeProc.pw, "out_time_us=200000\nprogress=continue\n")
					return CommandOutput{Stdout: `{"ok":true,"data":{"session_id":"vid_sess"}}`}, nil
				case strings.Contains(joined, "trace show"):
					traceBeforeStop = !fakeProc.interrupted.Load()
					payload, _ := json.Marshal(map[string]any{
						"ok": true,
						"data": map[string]any{
							"events": []map[string]any{
								{"event": "launch_cdp", "ts_ms": traceEpoch1},
								{"event": "click_save", "ts_ms": traceEpoch2},
							},
						},
					})
					advance(1500 * time.Millisecond)
					_, _ = io.WriteString(fakeProc.pw, "out_time_us=1700000\nprogress=continue\n")
					return CommandOutput{Stdout: string(payload)}, nil
				default:
					return CommandOutput{Stdout: `{"ok":true}`}, nil
				}
			}),
		)

		ctx := context.Background()
		if err := drv.OpenSession(ctx, "vid_sess"); err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		if err := drv.CloseSession(ctx, "vid_sess"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}

		if !traceBeforeStop || !fakeProc.interrupted.Load() {
			t.Fatalf("expected trace show to run BEFORE interrupting ffmpeg: traceBeforeStop=%v interrupted=%v", traceBeforeStop, fakeProc.interrupted.Load())
		}

		vMeta := drv.VideoMetadata()
		if !vMeta.Available || vMeta.DurationMS <= 0 {
			t.Fatalf("expected active video metadata, got %+v", vMeta)
		}
		aligned := drv.LastAlignedTrace()
		if len(aligned) != 2 || !aligned[0].InBounds || !aligned[1].InBounds {
			t.Fatalf("expected 2 in-bounds aligned trace events, got %+v (meta=%+v)", aligned, vMeta)
		}

		// Out-of-bounds event check.
		oob := AlignTraceEvents([]TraceEvent{{Event: "late", EpochMS: vMeta.PTS0EpochMS + vMeta.DurationMS + 5000}}, vMeta, 250)
		if len(oob) != 1 || oob[0].InBounds {
			t.Fatalf("expected late event to be out of bounds, got %+v", oob)
		}
	})

	// Ensure unused imports in stdlib test check stay quiet via explicit usage.
	_ = reflect.TypeOf(exec.ErrNotFound)
}

func TestDesktopPropertyAndEvidenceHooks(t *testing.T) {
	t.Run("desktop_property_boolean_get_and_node_fallback", func(t *testing.T) {
		drv := NewDesktopDriver(WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "snapshot"):
				return CommandOutput{Stdout: `{"ok":true,"data":{"nodes":[{"ref":"@s1:e2","role":"checkbox","name":"Auto Save","value":"on"}]}}`}, nil
			case strings.Contains(joined, "is @s1:e2 --property checked"):
				return CommandOutput{Stdout: `{"ok":true,"data":{"value":true}}`}, nil
			case strings.Contains(joined, "get text @s1:e2"):
				return CommandOutput{Stdout: `{"ok":true,"data":{"text":"Auto Save Enabled"}}`}, nil
			case strings.Contains(joined, "get title @s1:e2"):
				return CommandOutput{ExitCode: 1, Stdout: `{"ok":false,"error":{"code":"UNSUPPORTED","message":"no title"}}`}, nil
			default:
				return CommandOutput{Stdout: `{"ok":true}`}, nil
			}
		}))

		target := spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "checkbox", Name: "Auto Save"}}
		ctx := context.Background()

		checked, err := drv.DesktopProperty(ctx, target, "checked")
		if err != nil || checked != "true" {
			t.Fatalf("expected checked=true, got %q err=%v", checked, err)
		}
		txt, err := drv.DesktopProperty(ctx, target, "text")
		if err != nil || txt != "Auto Save Enabled" {
			t.Fatalf("expected text='Auto Save Enabled', got %q err=%v", txt, err)
		}
		title, err := drv.DesktopProperty(ctx, target, "title")
		if err != nil || title != "Auto Save" {
			t.Fatalf("expected node fallback title='Auto Save', got %q err=%v", title, err)
		}

		// HybridElectronBridge delegates DesktopProperty to DesktopDriver.
		bridge := NewHybridElectronBridge(drv, NewBrowserDriver())
		val, err := bridge.DesktopProperty(ctx, target, "checked")
		if err != nil || val != "true" {
			t.Fatalf("expected HybridElectronBridge.DesktopProperty checked=true, got %q err=%v", val, err)
		}
	})

	t.Run("collect_desktop_evidence_and_idempotent_close", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)
		curTime := baseTime
		var tMu sync.Mutex
		nowFn := func() time.Time {
			tMu.Lock()
			defer tMu.Unlock()
			return curTime
		}
		advance := func(d time.Duration) {
			tMu.Lock()
			curTime = curTime.Add(d)
			tMu.Unlock()
		}

		fakeProc := newFakeVideoProcess()
		rec := NewDesktopVideoRecorder(DesktopVideoConfig{
			OutputPath: filepath.Join(t.TempDir(), "desktop.webm"),
			GOOS:       "darwin",
			LookPath:   func(string) (string, error) { return "/usr/local/bin/ffmpeg", nil },
			Now:        nowFn,
			StartProcess: func(context.Context, string, []string) (VideoProcess, error) {
				return fakeProc, nil
			},
		})
		traceEpoch := float64(baseTime.Add(400*time.Millisecond).UnixNano()) / 1e6

		drv := NewDesktopDriver(
			WithDesktopVideoRecorder(rec),
			WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "session start"):
					advance(100 * time.Millisecond)
					_, _ = io.WriteString(fakeProc.pw, "out_time_us=100000\n")
					return CommandOutput{Stdout: `{"ok":true,"data":{"session_id":"desk_ev"}}`}, nil
				case strings.Contains(joined, "trace show"):
					advance(900 * time.Millisecond)
					_, _ = io.WriteString(fakeProc.pw, "out_time_us=1000000\n")
					return CommandOutput{Stdout: `{"ok":true,"data":{"events":[{"event":"click_export","ts_ms":` + strconvFormatFloat(traceEpoch) + `}]}}`}, nil
				default:
					return CommandOutput{Stdout: `{"ok":true}`}, nil
				}
			}),
		)

		ctx := context.Background()
		if err := drv.OpenSession(ctx, "desk_ev"); err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		snap, err := drv.CollectDesktopEvidence(ctx)
		if err != nil {
			t.Fatalf("CollectDesktopEvidence: %v", err)
		}
		if !snap.Video.Available || len(snap.TraceEvents) != 1 || len(snap.AlignedTrace) != 1 || !snap.AlignedTrace[0].InBounds {
			t.Fatalf("expected available video with 1 in-bounds trace event, got %+v", snap)
		}
		// Deferred CloseSession after Collector.Finalize must preserve aligned trace and video metadata.
		if err := drv.CloseSession(ctx, "desk_ev"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		if len(drv.LastAlignedTrace()) != 1 || !drv.VideoMetadata().Available {
			t.Fatalf("expected CloseSession to preserve aligned trace & video metadata, got trace=%+v meta=%+v", drv.LastAlignedTrace(), drv.VideoMetadata())
		}
	})
}

func strconvFormatFloat(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func containsSlicePair(slice []string, a, b string) bool {
	for i := 0; i+1 < len(slice); i++ {
		if slice[i] == a && slice[i+1] == b {
			return true
		}
	}
	return false
}
