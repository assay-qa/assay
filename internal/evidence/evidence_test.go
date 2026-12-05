package evidence

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/spec"
)

var day3Canaries = []string{
	"assay-test-pass",
	"ok_session",
	"sk_live_assay_9999",
	"tok_secret_123",
}

func assertZeroCanaryLeaks(t *testing.T, payload string) {
	t.Helper()
	for _, canary := range day3Canaries {
		if strings.Contains(payload, canary) {
			t.Fatalf("secret canary %q leaked into scrubbed output:\n%s", canary, payload)
		}
	}
}

func createColoredPNG(t *testing.T, path string, w, h int, c color.RGBA) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(c), image.Point{}, draw.Src)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
}

func TestScrubHARZeroCanaryLeaksAndPreservesPassed(t *testing.T) {
	tmp := t.TempDir()
	rawPath := filepath.Join(tmp, "raw.har")
	outPath := filepath.Join(tmp, "scrubbed.har")

	rawHAR := map[string]any{
		"log": map[string]any{
			"version": "1.2",
			"entries": []any{
				map[string]any{
					"request": map[string]any{
						"method": "POST",
						"url":    "http://127.0.0.1:4123/api/v2/promo/preview?access_token=tok_secret_123&seed=mug-24&pageToken=next_99",
						"headers": []any{
							map[string]any{"name": "Authorization", "value": "Bearer sk_live_assay_9999"},
							map[string]any{"name": "X-Api-Key", "value": "sk_live_assay_9999"},
							map[string]any{"name": "Cookie", "value": "assay_sid=ok_session"},
							map[string]any{"name": "Referer", "value": "http://127.0.0.1:4123/cart?access_token=tok_secret_123"},
						},
						"cookies": []any{
							map[string]any{"name": "assay_sid", "value": "ok_session"},
						},
						"queryString": []any{
							map[string]any{"name": "access_token", "value": "tok_secret_123"},
							map[string]any{"name": "pageToken", "value": "next_99"},
						},
						"postData": map[string]any{
							"text": `{"email":"qa@acme.dev","password":"assay-test-pass","userPass":"assay-test-pass","passed":false}`,
							"params": []any{
								map[string]any{"name": "secretPin", "value": "assay-test-pass"},
							},
						},
					},
					"response": map[string]any{
						"status": 200,
						"headers": []any{
							map[string]any{"name": "Set-Cookie", "value": "assay_sid=ok_session; HttpOnly"},
						},
						"cookies": []any{
							map[string]any{"name": "assay_sid", "value": "ok_session"},
						},
						"content": map[string]any{
							"text": `<script>fetch("/api/v2/session/me?access_token=tok_secret_123", { headers: { "X-Api-Key": "sk_live_assay_9999" } });</script>`,
						},
					},
				},
			},
		},
	}
	encoded, err := json.Marshal(rawHAR)
	if err != nil {
		t.Fatalf("marshal raw HAR: %v", err)
	}
	if err := os.WriteFile(rawPath, encoded, 0o600); err != nil {
		t.Fatalf("write raw HAR: %v", err)
	}

	scrubber := NewScrubber()
	count, err := scrubber.ScrubHAR(context.Background(), rawPath, outPath)
	if err != nil {
		t.Fatalf("ScrubHAR failed: %v", err)
	}
	if count < 10 {
		t.Fatalf("expected >= 10 scrubbed items, got %d", count)
	}

	scrubbedBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read scrubbed HAR: %v", err)
	}
	scrubbedStr := string(scrubbedBytes)
	assertZeroCanaryLeaks(t, scrubbedStr)

	// Verify benign pagination cursor and "passed": false were NOT corrupted.
	if !strings.Contains(scrubbedStr, `\"passed\":false`) {
		t.Fatalf("expected benign field \"passed\":false preserved, got:\n%s", scrubbedStr)
	}
	if !strings.Contains(scrubbedStr, "<redacted>") {
		t.Fatalf("expected clean <redacted> marker in HAR, got:\n%s", scrubbedStr)
	}
	if !strings.Contains(scrubbedStr, "pageToken=next_99") {
		t.Fatalf("expected benign query param pageToken preserved, got:\n%s", scrubbedStr)
	}
}

func TestScrubFailClosedOnInvalidInputs(t *testing.T) {
	tmp := t.TempDir()
	scrubber := NewScrubber()

	badHAR := filepath.Join(tmp, "bad.har")
	_ = os.WriteFile(badHAR, []byte(`{"notALog":true}`), 0o600)
	if _, err := scrubber.ScrubHAR(context.Background(), badHAR, filepath.Join(tmp, "out.har")); err == nil || !strings.Contains(err.Error(), ErrCodeRedaction) {
		t.Fatalf("expected %s on invalid HAR, got %v", ErrCodeRedaction, err)
	}

	badPNG := filepath.Join(tmp, "bad.png")
	_ = os.WriteFile(badPNG, []byte("not-a-png"), 0o600)
	if _, err := scrubber.MaskScreenshot(context.Background(), badPNG, filepath.Join(tmp, "out.png"), []SecretBox{{X: 0, Y: 0, Width: 10, Height: 10}}); err == nil || !strings.Contains(err.Error(), ErrCodeRedaction) {
		t.Fatalf("expected %s on corrupt PNG, got %v", ErrCodeRedaction, err)
	}
}

func TestMaskScreenshotPixels(t *testing.T) {
	tmp := t.TempDir()
	inPNG := filepath.Join(tmp, "raw.png")
	outPNG := filepath.Join(tmp, "masked.png")
	createColoredPNG(t, inPNG, 100, 80, color.RGBA{R: 220, G: 230, B: 240, A: 255})

	boxes := []SecretBox{
		{X: 10, Y: 15, Width: 30, Height: 12},
		{X: 60, Y: 50, Width: 25, Height: 10},
	}

	scrubber := NewScrubber()
	masked, err := scrubber.MaskScreenshot(context.Background(), inPNG, outPNG, boxes)
	if err != nil {
		t.Fatalf("MaskScreenshot failed: %v", err)
	}
	if masked != 2 {
		t.Fatalf("expected 2 boxes masked, got %d", masked)
	}

	f, err := os.Open(outPNG)
	if err != nil {
		t.Fatalf("open masked png: %v", err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("decode masked png: %v", err)
	}

	// Inside box 1 must be pure black.
	r, g, b, a := img.At(15, 20).RGBA()
	if r != 0 || g != 0 || b != 0 || a != 0xffff {
		t.Fatalf("expected masked pixel (15,20) pure black, got (%d,%d,%d,%d)", r, g, b, a)
	}
	// Outside boxes must remain original color.
	r2, g2, b2, _ := img.At(2, 2).RGBA()
	if r2 == 0 && g2 == 0 && b2 == 0 {
		t.Fatalf("expected outside pixel (2,2) untouched, got black")
	}
}

type mockCaptureDriver struct {
	failRecording bool
	secretPNGSrc  func(path string)
}

func (m *mockCaptureDriver) StartRecording(context.Context, string, bool) error {
	if m.failRecording {
		return errors.New("ffmpeg not found")
	}
	return nil
}
func (m *mockCaptureDriver) StopRecording(context.Context) error { return nil }
func (m *mockCaptureDriver) StartHAR(context.Context) error      { return nil }
func (m *mockCaptureDriver) StopHAR(_ context.Context, harPath string) error {
	har := `{"log":{"entries":[{"request":{"url":"http://127.0.0.1/cart?access_token=tok_secret_123","headers":[{"name":"X-Api-Key","value":"sk_live_assay_9999"}]}}]}}`
	return os.WriteFile(harPath, []byte(har), 0o600)
}
func (m *mockCaptureDriver) Screenshot(_ context.Context, path string, _ bool) error {
	m.secretPNGSrc(path)
	return nil
}
func (m *mockCaptureDriver) CompactSnapshot(context.Context) (string, error) {
	return "- button \"Apply\"", nil
}
func (m *mockCaptureDriver) DiffSnapshot(context.Context, string) (string, error) {
	return "- - button \"Apply\"\n+ + button \"Apply Discount\"", nil
}
func (m *mockCaptureDriver) ElementBox(_ context.Context, target spec.Target) (driver.Box, bool, error) {
	if target.Primary.By == "testid" && target.Primary.Value == "secret-pin" {
		return driver.Box{X: 10, Y: 10, Width: 20, Height: 10}, true, nil
	}
	return driver.Box{}, false, nil
}
func (m *mockCaptureDriver) ViewportScale(context.Context) (float64, error) { return 2.0, nil }

type mockProbe struct{}

func (mockProbe) CurrentURL(context.Context) (string, error) { return "", nil }
func (mockProbe) WaitForURL(context.Context, string, time.Duration) (string, bool, error) {
	return "", false, nil
}
func (mockProbe) ElementText(context.Context, spec.Target) (string, error) { return "", nil }
func (mockProbe) ElementVisible(context.Context, spec.Target) (bool, error) {
	return false, nil
}
func (mockProbe) NetworkRequests(context.Context, string, string) ([]driver.NetworkRequest, error) {
	return nil, nil
}
func (mockProbe) ConsoleMessages(context.Context) ([]driver.ConsoleMessage, error) {
	return []driver.ConsoleMessage{{Level: "error", Text: `Request failed with X-Api-Key: "sk_live_assay_9999"`}}, nil
}
func (mockProbe) PageErrors(context.Context) ([]driver.PageError, error) {
	return []driver.PageError{{Message: "Error loading ?access_token=tok_secret_123"}}, nil
}
func (mockProbe) AbortedMockPatterns() []string { return nil }

func TestCollectorEndToEndAndFFmpegDegradation(t *testing.T) {
	baseDir := t.TempDir()
	capDrv := &mockCaptureDriver{
		failRecording: true,
		secretPNGSrc: func(path string) {
			createColoredPNG(t, path, 100, 80, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		},
	}

	c := NewCollector(CollectorOptions{
		BaseDir:     baseDir,
		BuildSHA:    "abc123",
		Driver:      capDrv,
		Probe:       mockProbe{},
		RecordVideo: true,
	})

	ctx := context.Background()
	if err := c.StartRun(ctx, "run_1", "tst_checkout"); err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	if len(c.Warnings()) == 0 || !strings.Contains(c.Warnings()[0], ErrCodeNoFFmpeg) {
		t.Fatalf("expected %s degradation warning, got %v", ErrCodeNoFFmpeg, c.Warnings())
	}

	step := spec.Step{
		ID:     "step_pin",
		Order:  1,
		Intent: "Fill secret PIN",
		Target: &spec.Target{Primary: spec.Locator{By: "testid", Value: "secret-pin"}},
		Input:  &spec.StepInput{SecretRef: "PIN_SECRET", IsSecret: true},
	}
	c.BeforeStep(ctx, step)
	c.AfterStep(ctx, step, false)

	manifest, manifestPath, err := c.Finalize(ctx, false)
	if err != nil {
		t.Fatalf("Finalize failed: %v", err)
	}
	if !manifest.RedactionSummary.RedactionVerified || manifest.RedactionSummary.ScreenshotBoxesMaskedCount != 1 || manifest.RedactionSummary.HARHeadersScrubbedCount < 4 {
		t.Fatalf("unexpected redaction summary: %+v", manifest.RedactionSummary)
	}

	loaded, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	if len(loaded.StepOffsets) != 1 || loaded.StepOffsets[0].ScreenshotPath == "" || loaded.StepOffsets[0].SnapshotDiffPath == "" {
		t.Fatalf("unexpected stepOffsets: %+v", loaded.StepOffsets)
	}

	runDir := filepath.Dir(manifestPath)
	// Raw HAR and raw screenshot must have been deleted.
	if _, err := os.Stat(filepath.Join(runDir, "network.raw.har")); !os.IsNotExist(err) {
		t.Fatalf("expected network.raw.har deleted")
	}
	if _, err := os.Stat(filepath.Join(runDir, "steps", "step_pin", "screenshot-raw.png")); !os.IsNotExist(err) {
		t.Fatalf("expected screenshot-raw.png deleted")
	}

	// Verify 0 canary leaks across all JSON artifacts.
	for _, rel := range []string{"network.scrubbed.har", "console.json", "page-errors.json", "evidence.manifest.json"} {
		data, rErr := os.ReadFile(filepath.Join(runDir, rel))
		if rErr != nil {
			t.Fatalf("read %s: %v", rel, rErr)
		}
		assertZeroCanaryLeaks(t, string(data))
	}
}

func TestPruneRuns(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	for i := 1; i <= 5; i++ {
		dir := filepath.Join(base, filepath.Base(t.TempDir()))
		_ = os.MkdirAll(dir, 0o755)
		ts := now.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(dir, ts, ts)
	}
	removed, err := PruneRuns(base, 2)
	if err != nil {
		t.Fatalf("PruneRuns failed: %v", err)
	}
	if removed != 3 {
		t.Fatalf("expected 3 removed runs, got %d", removed)
	}
	entries, _ := os.ReadDir(base)
	if len(entries) != 2 {
		t.Fatalf("expected 2 remaining runs, got %d", len(entries))
	}
}

type mockDesktopCaptureDriver struct {
	videoMeta driver.DesktopVideoMetadata
	snapshot  driver.DesktopEvidenceSnapshot
}

func (m *mockDesktopCaptureDriver) StartDesktopVideo(_ context.Context, videoPath string) (driver.DesktopVideoMetadata, error) {
	meta := m.videoMeta
	if meta.Available && meta.Path == "" {
		meta.Path = videoPath
	}
	return meta, nil
}

func (m *mockDesktopCaptureDriver) CollectDesktopEvidence(context.Context) (driver.DesktopEvidenceSnapshot, error) {
	return m.snapshot, nil
}

func (m *mockDesktopCaptureDriver) DesktopScreenshot(_ context.Context, path string) error {
	img := image.NewRGBA(image.Rect(0, 0, 40, 30))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{R: 240, G: 240, B: 240, A: 255}), image.Point{}, draw.Src)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

func TestCollectorDesktopTraceAndVideoMetadata(t *testing.T) {
	t.Run("persists_scrubbed_desktop_trace_and_aligned_video_metadata", func(t *testing.T) {
		baseDir := t.TempDir()
		deskDrv := &mockDesktopCaptureDriver{
			videoMeta: driver.DesktopVideoMetadata{
				Available:    true,
				Codec:        "vp8",
				Framerate:    15,
				SpawnEpochMS: 1000,
				PTS0EpochMS:  1000,
			},
			snapshot: driver.DesktopEvidenceSnapshot{
				TraceEvents: []driver.TraceEvent{
					{
						Event:   "click",
						Command: "click @s1:e2",
						EpochMS: 1450,
						StepID:  "step_1",
						Raw: map[string]any{
							"authorization": "Bearer sk_live_assay_9999",
							"surface":       "sheet",
						},
					},
				},
				AlignedTrace: []driver.AlignedTraceEvent{
					{
						Event:         "click",
						EpochMS:       1450,
						VideoOffsetMS: 450,
						InBounds:      true,
					},
				},
				Video: driver.DesktopVideoMetadata{
					Available:    true,
					Path:         "video.webm",
					Codec:        "vp8",
					Framerate:    15,
					SpawnEpochMS: 1000,
					PTS0EpochMS:  1000,
					StopEpochMS:  2200,
					DurationMS:   1200,
				},
			},
		}

		c := NewCollector(CollectorOptions{
			BaseDir:       baseDir,
			DesktopDriver: deskDrv,
			RecordVideo:   true,
		})
		ctx := context.Background()
		if err := c.StartRun(ctx, "run_desk_1", "tst_desk"); err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		step := spec.Step{ID: "step_1", Order: 1, Intent: "Click Save", DriverTarget: "desktop", Action: "click"}
		c.BeforeStep(ctx, step)
		c.AfterStep(ctx, step, false)

		manifest, manifestPath, err := c.Finalize(ctx, false)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if manifest.DesktopTracePath != "desktop-trace.jsonl" || manifest.VideoPath != "video.webm" {
			t.Fatalf("expected desktopTracePath & videoPath, got %+v", manifest)
		}
		if manifest.DesktopVideo == nil || !manifest.DesktopVideo.Available || manifest.DesktopVideo.AlignedEventsCount != 1 || manifest.DesktopVideo.InBoundsEventsCount != 1 {
			t.Fatalf("unexpected desktopVideo summary: %+v", manifest.DesktopVideo)
		}
		if len(manifest.StepOffsets) != 1 || manifest.StepOffsets[0].ScreenshotPath == "" {
			t.Fatalf("expected desktop failure screenshot path, got %+v", manifest.StepOffsets)
		}

		loaded, err := LoadManifest(manifestPath)
		if err != nil {
			t.Fatalf("LoadManifest: %v", err)
		}
		if loaded.DesktopVideo == nil || loaded.DesktopVideo.DurationMS != 1200 {
			t.Fatalf("unexpected loaded desktopVideo: %+v", loaded.DesktopVideo)
		}

		traceBytes, err := os.ReadFile(filepath.Join(filepath.Dir(manifestPath), "desktop-trace.jsonl"))
		if err != nil {
			t.Fatalf("read desktop-trace.jsonl: %v", err)
		}
		traceStr := string(traceBytes)
		assertZeroCanaryLeaks(t, traceStr)
		if !strings.Contains(traceStr, `"videoOffsetMs":450`) || !strings.Contains(traceStr, `"inBounds":true`) {
			t.Fatalf("expected aligned trace offsets in desktop-trace.jsonl, got %s", traceStr)
		}
	})

	t.Run("missing_ffmpeg_records_degraded_warning_in_manifest", func(t *testing.T) {
		deskDrv := &mockDesktopCaptureDriver{
			videoMeta: driver.DesktopVideoMetadata{
				Available: false,
				Warning:   "optional ffmpeg binary \"ffmpeg\" not found; desktop video recording skipped",
			},
			snapshot: driver.DesktopEvidenceSnapshot{
				Video: driver.DesktopVideoMetadata{
					Available: false,
					Warning:   "optional ffmpeg binary \"ffmpeg\" not found; desktop video recording skipped",
				},
			},
		}
		c := NewCollector(CollectorOptions{
			BaseDir:       t.TempDir(),
			DesktopDriver: deskDrv,
			RecordVideo:   true,
		})
		ctx := context.Background()
		if err := c.StartRun(ctx, "run_desk_noff", "tst_desk"); err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		if len(c.Warnings()) == 0 || !strings.Contains(c.Warnings()[0], "ffmpeg") {
			t.Fatalf("expected ffmpeg warning, got %v", c.Warnings())
		}
		manifest, _, err := c.Finalize(ctx, true)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if manifest.DesktopVideo == nil || manifest.DesktopVideo.Available || manifest.VideoPath != "" {
			t.Fatalf("expected Available=false desktopVideo summary without videoPath, got %+v", manifest)
		}
	})
}
