package evidence

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/spec"
)

const defaultRetentionRuns = 50

// CaptureDriver defines the driver capture primitives needed by Collector (TSD-MOD-07).
type CaptureDriver interface {
	StartRecording(ctx context.Context, videoPath string, contactSheet bool) error
	StopRecording(ctx context.Context) error
	StartHAR(ctx context.Context) error
	StopHAR(ctx context.Context, harPath string) error
	Screenshot(ctx context.Context, path string, annotate bool) error
	CompactSnapshot(ctx context.Context) (string, error)
	DiffSnapshot(ctx context.Context, baselinePath string) (string, error)
	ElementBox(ctx context.Context, target spec.Target) (driver.Box, bool, error)
	ViewportScale(ctx context.Context) (float64, error)
}

// DesktopCaptureDriver defines ADR-010 desktop video and trace evidence capture primitives.
type DesktopCaptureDriver interface {
	StartDesktopVideo(ctx context.Context, videoPath string) (driver.DesktopVideoMetadata, error)
	CollectDesktopEvidence(ctx context.Context) (driver.DesktopEvidenceSnapshot, error)
	DesktopScreenshot(ctx context.Context, path string) error
}

type desktopVideoMasker interface {
	AddVideoSecretBox(box driver.Box)
}

// CollectorOptions configures Evidence Bundle assembly for a single test run.
type CollectorOptions struct {
	BaseDir       string
	BuildSHA      string
	Driver        CaptureDriver
	DesktopDriver DesktopCaptureDriver
	Probe         driver.WebProbe
	Scrubber      Scrubber
	RecordVideo   bool
	ContactSheet  bool
}

// Collector captures, scrubs, and indexes Evidence Bundles under <BaseDir>/<runId>/<testId>/ (TSD-MOD-07).
type Collector struct {
	opts                CollectorOptions
	scrubber            *DefaultScrubber
	customScrubber      Scrubber
	runDir              string
	stepsDir            string
	manifest            Manifest
	startedAt           time.Time
	videoStarted        bool
	desktopVideoStarted bool
	harStarted          bool
	secretTargets       []spec.Target
	warnings            []string
	harScrubCount       int
	boxesMaskedCount    int
}

// NewCollector constructs an Evidence Bundle collector.
func NewCollector(opts CollectorOptions) *Collector {
	if opts.BaseDir == "" {
		opts.BaseDir = filepath.Join(".assay", "evidence")
	}
	def := NewScrubber()
	custom := opts.Scrubber
	if custom == nil {
		custom = def
	}
	return &Collector{
		opts:           opts,
		scrubber:       def,
		customScrubber: custom,
	}
}

// Warnings returns non-fatal degradation warnings (e.g., missing ffmpeg).
func (c *Collector) Warnings() []string {
	out := make([]string, len(c.warnings))
	copy(out, c.warnings)
	return out
}

// StartRun initializes the evidence directory and begins HAR/video capture.
func (c *Collector) StartRun(ctx context.Context, runID, testID string) error {
	c.startedAt = time.Now()
	c.runDir = filepath.Join(c.opts.BaseDir, runID, testID)
	c.stepsDir = filepath.Join(c.runDir, "steps")
	if err := os.MkdirAll(c.stepsDir, 0o755); err != nil {
		return fmt.Errorf("create evidence dir %s: %w", c.stepsDir, err)
	}

	c.manifest = Manifest{
		SchemaVersion: SchemaVersionV1,
		RunID:         runID,
		TestID:        testID,
		BuildSHA:      c.opts.BuildSHA,
		StepOffsets:   []StepOffset{},
	}

	if c.opts.Driver == nil && c.opts.DesktopDriver == nil {
		return nil
	}

	var webVideoWarn string
	if c.opts.Driver != nil {
		if err := c.opts.Driver.StartHAR(ctx); err != nil {
			c.warnings = append(c.warnings, fmt.Sprintf("network har start skipped: %v", err))
		} else {
			c.harStarted = true
		}

		if c.opts.RecordVideo {
			videoPath := filepath.Join(c.runDir, "video.webm")
			if err := c.opts.Driver.StartRecording(ctx, videoPath, c.opts.ContactSheet); err != nil {
				webVideoWarn = fmt.Sprintf("%s: video recording degraded (%v)", ErrCodeNoFFmpeg, err)
			} else {
				c.videoStarted = true
				c.manifest.VideoPath = "video.webm"
				if c.opts.ContactSheet {
					c.manifest.ContactSheetPath = "contact-sheet.png"
				}
			}
		}
	}

	if c.opts.RecordVideo && !c.videoStarted && c.opts.DesktopDriver != nil {
		videoPath := filepath.Join(c.runDir, "video.webm")
		meta, err := c.opts.DesktopDriver.StartDesktopVideo(ctx, videoPath)
		if err != nil {
			c.warnings = append(c.warnings, fmt.Sprintf("%s: desktop video recording degraded (%v)", ErrCodeNoFFmpeg, err))
		} else if meta.Available {
			c.desktopVideoStarted = true
			if meta.Path != "" {
				c.manifest.VideoPath = filepath.Base(meta.Path)
			} else {
				c.manifest.VideoPath = "video.webm"
			}
		} else if meta.Warning != "" {
			c.warnings = append(c.warnings, meta.Warning)
		}
	} else if webVideoWarn != "" {
		c.warnings = append(c.warnings, webVideoWarn)
	}
	return nil
}

// BeforeStep captures pre-step compact snapshot and tracks secret input targets for screenshot masking.
func (c *Collector) BeforeStep(ctx context.Context, step spec.Step) {
	if c.runDir == "" {
		return
	}
	if step.Target != nil && step.Input != nil && (step.Input.IsSecret || step.Input.SecretRef != "") {
		c.secretTargets = append(c.secretTargets, *step.Target)
	}
	if c.opts.Driver == nil && c.opts.DesktopDriver == nil {
		return
	}
	stepDir := filepath.Join(c.stepsDir, safeStepDirName(step.ID))
	_ = os.MkdirAll(stepDir, 0o755)
	if c.opts.Driver != nil {
		if snap, err := c.opts.Driver.CompactSnapshot(ctx); err == nil && snap != "" {
			_ = writeFileAtomic(filepath.Join(stepDir, "snapshot-before.txt"), []byte(snap+"\n"), 0o600)
		}
	}
	if stepHasVisualSoftAssertion(step) {
		_ = c.captureMaskedScreenshot(ctx, filepath.Join(stepDir, "before.png"), false)
	}
}

// AfterStep records snapshot diffs, masks failure screenshots (if !passed), and appends a StepOffset entry.
func (c *Collector) AfterStep(ctx context.Context, step spec.Step, passed bool) {
	if c.runDir == "" {
		return
	}
	offsetMS := float64(time.Since(c.startedAt).Milliseconds())
	if offsetMS < 0 {
		offsetMS = 0
	}

	offset := StepOffset{
		StepID:        step.ID,
		VideoOffsetMS: offsetMS,
	}

	stepDirName := safeStepDirName(step.ID)
	stepDir := filepath.Join(c.stepsDir, stepDirName)
	_ = os.MkdirAll(stepDir, 0o755)

	if c.opts.Driver != nil {
		beforePath := filepath.Join(stepDir, "snapshot-before.txt")
		afterPath := filepath.Join(stepDir, "snapshot-after.txt")
		diffPath := filepath.Join(stepDir, "snapshot-diff.txt")

		if snapAfter, err := c.opts.Driver.CompactSnapshot(ctx); err == nil && snapAfter != "" {
			_ = writeFileAtomic(afterPath, []byte(snapAfter+"\n"), 0o600)
		}

		if _, statErr := os.Stat(beforePath); statErr == nil {
			if diffOut, err := c.opts.Driver.DiffSnapshot(ctx, beforePath); err == nil && diffOut != "" {
				_ = writeFileAtomic(diffPath, []byte(diffOut+"\n"), 0o600)
				offset.SnapshotDiffPath = filepath.ToSlash(filepath.Join("steps", stepDirName, "snapshot-diff.txt"))
			}
		}

		if !passed {
			maskedShot := filepath.Join(stepDir, "screenshot-fail.png")
			if err := c.captureMaskedScreenshot(ctx, maskedShot, true); err == nil {
				offset.ScreenshotPath = filepath.ToSlash(filepath.Join("steps", stepDirName, "screenshot-fail.png"))
			}
		}
	} else if !passed && c.opts.DesktopDriver != nil {
		maskedShot := filepath.Join(stepDir, "screenshot-fail.png")
		if err := c.captureMaskedScreenshot(ctx, maskedShot, false); err == nil {
			offset.ScreenshotPath = filepath.ToSlash(filepath.Join("steps", stepDirName, "screenshot-fail.png"))
		}
	}

	c.manifest.StepOffsets = append(c.manifest.StepOffsets, offset)
}

// CaptureVisualSoftArtifacts captures a masked post-action screenshot (after.png) and returns
// verified before/after screenshot paths for ROLE-03 visual soft assertions.
func (c *Collector) CaptureVisualSoftArtifacts(ctx context.Context, step spec.Step) (beforePath, afterPath string, redactionVerified bool) {
	if c.runDir == "" || !stepHasVisualSoftAssertion(step) {
		return "", "", false
	}
	stepDir := filepath.Join(c.stepsDir, safeStepDirName(step.ID))
	if err := os.MkdirAll(stepDir, 0o755); err != nil {
		return "", "", false
	}

	beforeCandidate := filepath.Join(stepDir, "before.png")
	if info, err := os.Stat(beforeCandidate); err == nil && !info.IsDir() && info.Size() > 0 {
		beforePath = beforeCandidate
	}

	afterCandidate := filepath.Join(stepDir, "after.png")
	if err := c.captureMaskedScreenshot(ctx, afterCandidate, false); err == nil {
		if info, sErr := os.Stat(afterCandidate); sErr == nil && !info.IsDir() && info.Size() > 0 {
			afterPath = afterCandidate
		}
	}

	if beforePath == "" && afterPath == "" {
		return "", "", false
	}
	return beforePath, afterPath, true
}

func (c *Collector) captureMaskedScreenshot(ctx context.Context, destPath string, annotate bool) error {
	rawShot := destPath + ".raw.png"
	defer func() {
		_ = os.Remove(rawShot)
	}()

	var boxes []SecretBox
	switch {
	case c.opts.Driver != nil:
		if err := c.opts.Driver.Screenshot(ctx, rawShot, annotate); err != nil {
			return err
		}
		boxes = c.collectSecretBoxes(ctx)
	case c.opts.DesktopDriver != nil:
		if err := c.opts.DesktopDriver.DesktopScreenshot(ctx, rawShot); err != nil {
			return err
		}
	default:
		return fmt.Errorf("no screenshot driver available")
	}

	masked, err := c.customScrubber.MaskScreenshot(ctx, rawShot, destPath, boxes)
	if err != nil {
		c.warnings = append(c.warnings, err.Error())
		return err
	}
	c.boxesMaskedCount += masked
	return nil
}

func stepHasVisualSoftAssertion(step spec.Step) bool {
	for _, a := range step.Assertions {
		if a.Mode != "soft" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(a.Kind)) {
		case "visual_judge", "visual_diff", "soft_visual", "layout_check", "composite_soft", "visual_and_semantic", "soft_composite":
			return true
		}
	}
	return false
}

func (c *Collector) collectSecretBoxes(ctx context.Context) []SecretBox {
	if c.opts.Driver == nil {
		return nil
	}
	scale, err := c.opts.Driver.ViewportScale(ctx)
	if err != nil || scale <= 0 {
		scale = 1.0
	}

	targets := make([]spec.Target, 0, len(c.secretTargets)+1)
	targets = append(targets, c.secretTargets...)
	targets = append(targets, spec.Target{
		Primary: spec.Locator{By: "css", Value: `input[type="password"]`},
	})

	boxes := make([]SecretBox, 0, len(targets))
	for _, tgt := range targets {
		box, ok, err := c.opts.Driver.ElementBox(ctx, tgt)
		if err != nil || !ok {
			continue
		}
		sb := SecretBox{
			X:      int(math.Max(0, math.Round(box.X*scale))),
			Y:      int(math.Max(0, math.Round(box.Y*scale))),
			Width:  int(math.Max(1, math.Round(box.Width*scale))),
			Height: int(math.Max(1, math.Round(box.Height*scale))),
		}
		boxes = append(boxes, sb)
		if masker, ok := c.opts.DesktopDriver.(desktopVideoMasker); ok {
			masker.AddVideoSecretBox(driver.Box{
				X:      float64(sb.X),
				Y:      float64(sb.Y),
				Width:  float64(sb.Width),
				Height: float64(sb.Height),
			})
		}
	}
	return boxes
}

// Finalize stops video/HAR capture, scrubs all network/console/error logs, and persists evidence.manifest.json.
func (c *Collector) Finalize(ctx context.Context, _ bool) (*Manifest, string, error) {
	if c.runDir == "" {
		return nil, "", fmt.Errorf("collector StartRun was not called")
	}

	if c.opts.Driver != nil {
		if c.videoStarted {
			if err := c.opts.Driver.StopRecording(ctx); err != nil {
				c.warnings = append(c.warnings, fmt.Sprintf("record stop warning: %v", err))
			}
		}
		if c.harStarted {
			rawHAR := filepath.Join(c.runDir, "network.raw.har")
			scrubbedHAR := filepath.Join(c.runDir, "network.scrubbed.har")
			if err := c.opts.Driver.StopHAR(ctx, rawHAR); err == nil {
				scrubbedCount, sErr := c.customScrubber.ScrubHAR(ctx, rawHAR, scrubbedHAR)
				_ = os.Remove(rawHAR)
				if sErr != nil {
					return nil, "", sErr
				}
				c.harScrubCount += scrubbedCount
				c.manifest.ScrubbedHARPath = "network.scrubbed.har"
			} else {
				_ = os.Remove(rawHAR)
				c.warnings = append(c.warnings, fmt.Sprintf("network har stop warning: %v", err))
			}
		}
	}

	if c.opts.Probe != nil {
		if msgs, err := c.opts.Probe.ConsoleMessages(ctx); err == nil {
			scrubbedMsgs, cnt := c.scrubber.ScrubConsoleMessages(msgs)
			c.harScrubCount += cnt
			if data, mErr := json.MarshalIndent(scrubbedMsgs, "", "  "); mErr == nil {
				data = append(data, '\n')
				if wErr := writeFileAtomic(filepath.Join(c.runDir, "console.json"), data, 0o600); wErr == nil {
					c.manifest.ConsolePath = "console.json"
				}
			}
		}
		if errs, err := c.opts.Probe.PageErrors(ctx); err == nil {
			scrubbedErrs, cnt := c.scrubber.ScrubPageErrors(errs)
			c.harScrubCount += cnt
			if data, mErr := json.MarshalIndent(scrubbedErrs, "", "  "); mErr == nil {
				data = append(data, '\n')
				if wErr := writeFileAtomic(filepath.Join(c.runDir, "page-errors.json"), data, 0o600); wErr == nil {
					c.manifest.PageErrorsPath = "page-errors.json"
				}
			}
		}
	}

	if c.opts.DesktopDriver != nil {
		snap, dErr := c.opts.DesktopDriver.CollectDesktopEvidence(ctx)
		if dErr != nil {
			c.warnings = append(c.warnings, fmt.Sprintf("desktop trace warning: %v", dErr))
		}
		if len(snap.TraceEvents) > 0 || len(snap.AlignedTrace) > 0 {
			traceContent, scrubCount, tErr := buildScrubbedDesktopTraceJSONL(c.scrubber, snap)
			if tErr != nil {
				return nil, "", fmt.Errorf("%s: marshal scrubbed desktop trace: %w", ErrCodeRedaction, tErr)
			}
			c.harScrubCount += scrubCount
			if wErr := writeFileAtomic(filepath.Join(c.runDir, "desktop-trace.jsonl"), traceContent, 0o600); wErr != nil {
				return nil, "", fmt.Errorf("write desktop-trace.jsonl: %w", wErr)
			}
			c.manifest.DesktopTracePath = "desktop-trace.jsonl"
		}
		if snap.Video.Available || strings.TrimSpace(snap.Video.Warning) != "" {
			inBoundsCount := 0
			for _, ae := range snap.AlignedTrace {
				if ae.InBounds {
					inBoundsCount++
				}
			}
			c.manifest.DesktopVideo = &DesktopVideoSummary{
				Available:           snap.Video.Available,
				Warning:             snap.Video.Warning,
				Codec:               snap.Video.Codec,
				Framerate:           snap.Video.Framerate,
				MaskedBoxesCount:    snap.Video.MaskedBoxesCount,
				SpawnEpochMS:        snap.Video.SpawnEpochMS,
				PTS0EpochMS:         snap.Video.PTS0EpochMS,
				StopEpochMS:         snap.Video.StopEpochMS,
				DurationMS:          snap.Video.DurationMS,
				AlignedEventsCount:  len(snap.AlignedTrace),
				InBoundsEventsCount: inBoundsCount,
			}
			if snap.Video.Available && c.manifest.VideoPath == "" {
				if snap.Video.Path != "" {
					c.manifest.VideoPath = filepath.Base(snap.Video.Path)
				} else {
					c.manifest.VideoPath = "video.webm"
				}
			}
		}
	}

	c.manifest.RedactionSummary = RedactionSummary{
		HARHeadersScrubbedCount:    c.harScrubCount,
		ScreenshotBoxesMaskedCount: c.boxesMaskedCount,
		RedactionVerified:          true,
	}

	manifestPath := filepath.Join(c.runDir, "evidence.manifest.json")
	if err := SaveManifest(manifestPath, &c.manifest); err != nil {
		return nil, "", err
	}
	copyM := c.manifest
	return &copyM, manifestPath, nil
}

// PruneRuns removes the oldest run directories under baseDir beyond the newest `keep` runs (default 50).
func PruneRuns(baseDir string, keep int) (int, error) {
	if keep <= 0 {
		keep = defaultRetentionRuns
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("read evidence dir %s: %w", baseDir, err)
	}

	type dirEntry struct {
		path    string
		modTime time.Time
	}
	var runs []dirEntry
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, infoErr := e.Info()
		if infoErr != nil {
			continue
		}
		runs = append(runs, dirEntry{
			path:    filepath.Join(baseDir, e.Name()),
			modTime: info.ModTime(),
		})
	}
	if len(runs) <= keep {
		return 0, nil
	}

	// Sort newest first so runs[keep:] are oldest and deleted.
	sort.Slice(runs, func(i, j int) bool {
		if runs[i].modTime.Equal(runs[j].modTime) {
			return runs[i].path > runs[j].path
		}
		return runs[i].modTime.After(runs[j].modTime)
	})

	removed := 0
	for _, old := range runs[keep:] {
		if err := os.RemoveAll(old.path); err != nil {
			return removed, fmt.Errorf("remove old run %s: %w", old.path, err)
		}
		removed++
	}
	return removed, nil
}

func safeStepDirName(stepID string) string {
	clean := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, stepID)
	if clean == "" {
		return "step"
	}
	return clean
}

func buildScrubbedDesktopTraceJSONL(scrubber *DefaultScrubber, snap driver.DesktopEvidenceSnapshot) ([]byte, int, error) {
	var buf bytes.Buffer
	scrubTotal := 0

	writeEntry := func(entry map[string]any) error {
		scrubbed, c := scrubber.ScrubJSONValue(entry)
		scrubTotal += c
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		return enc.Encode(scrubbed)
	}

	if len(snap.TraceEvents) > 0 {
		for i, ev := range snap.TraceEvents {
			entry := map[string]any{
				"event":   ev.Event,
				"epochMs": ev.EpochMS,
			}
			if ev.Command != "" {
				entry["command"] = ev.Command
			}
			if ev.StepID != "" {
				entry["stepId"] = ev.StepID
			}
			if i < len(snap.AlignedTrace) {
				entry["videoOffsetMs"] = snap.AlignedTrace[i].VideoOffsetMS
				entry["inBounds"] = snap.AlignedTrace[i].InBounds
			}
			if len(ev.Raw) > 0 {
				entry["raw"] = ev.Raw
			}
			if err := writeEntry(entry); err != nil {
				return nil, scrubTotal, err
			}
		}
		return buf.Bytes(), scrubTotal, nil
	}

	for _, ae := range snap.AlignedTrace {
		entry := map[string]any{
			"event":         ae.Event,
			"epochMs":       ae.EpochMS,
			"videoOffsetMs": ae.VideoOffsetMS,
			"inBounds":      ae.InBounds,
		}
		if err := writeEntry(entry); err != nil {
			return nil, scrubTotal, err
		}
	}
	return buf.Bytes(), scrubTotal, nil
}
