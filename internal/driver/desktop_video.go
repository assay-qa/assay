package driver

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultVideoFramerate        = 15
	defaultFFmpegBinary          = "ffmpeg"
	defaultTraceAlignToleranceMS = 250.0
	defaultX11VideoSize          = "1280x720"
	defaultMaskColor             = "black"
)

// VideoProcess abstracts an active external video recorder process for unit testing and OS portability.
type VideoProcess interface {
	SignalInterrupt() error
	Terminate() error
	Wait() error
	StdoutPipe() io.ReadCloser
}

// StartVideoProcessFunc spawns an external ffmpeg recording process.
type StartVideoProcessFunc func(ctx context.Context, binary string, args []string) (VideoProcess, error)

// DesktopVideoConfig configures ADR-010 external synchronized desktop screen capture.
type DesktopVideoConfig struct {
	OutputPath   string
	ScreenIndex  int
	Framerate    int
	Display      string
	VideoSize    string
	SecretBoxes  []Box
	MaskColor    string
	FFmpegBinary string
	GOOS         string
	LookPath     func(file string) (string, error)
	StartProcess StartVideoProcessFunc
	Now          func() time.Time
}

// DesktopVideoMetadata describes the recorded desktop video stream and its PTS0 clock anchor.
type DesktopVideoMetadata struct {
	Available        bool    `json:"available"`
	Warning          string  `json:"warning,omitempty"`
	Path             string  `json:"path,omitempty"`
	Codec            string  `json:"codec,omitempty"`
	Framerate        int     `json:"framerate,omitempty"`
	MaskedBoxesCount int     `json:"maskedBoxesCount,omitempty"`
	SpawnEpochMS     float64 `json:"spawnEpochMs,omitempty"`
	PTS0EpochMS      float64 `json:"pts0EpochMs,omitempty"`
	StopEpochMS      float64 `json:"stopEpochMs,omitempty"`
	DurationMS       float64 `json:"durationMs,omitempty"`
}

// DesktopEvidenceSnapshot bundles ADR-010 desktop trace events, video-aligned offsets, and video metadata.
type DesktopEvidenceSnapshot struct {
	TraceEvents  []TraceEvent         `json:"traceEvents,omitempty"`
	AlignedTrace []AlignedTraceEvent  `json:"alignedTrace,omitempty"`
	Video        DesktopVideoMetadata `json:"video"`
}

// DesktopVideoRecorder manages optional ADR-010 ffmpeg screen capture synchronized with `agent-desktop trace show`.
type DesktopVideoRecorder struct {
	mu           sync.Mutex
	cfg          DesktopVideoConfig
	proc         VideoProcess
	pipe         io.ReadCloser
	spawnEpochMS float64
	pts0EpochMS  float64
	lastOutUS    int64
	drainDone    chan struct{}
	active       bool
	secretBoxes  []Box
}

// NewDesktopVideoRecorder constructs a DesktopVideoRecorder with OS defaults and graceful optional ffmpeg handling.
func NewDesktopVideoRecorder(cfg DesktopVideoConfig) *DesktopVideoRecorder {
	if cfg.Framerate <= 0 {
		cfg.Framerate = defaultVideoFramerate
	}
	if strings.TrimSpace(cfg.FFmpegBinary) == "" {
		cfg.FFmpegBinary = defaultFFmpegBinary
	}
	if strings.TrimSpace(cfg.GOOS) == "" {
		cfg.GOOS = runtime.GOOS
	}
	if cfg.LookPath == nil {
		cfg.LookPath = exec.LookPath
	}
	if cfg.StartProcess == nil {
		cfg.StartProcess = defaultStartVideoProcess
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &DesktopVideoRecorder{
		cfg:         cfg,
		secretBoxes: append([]Box(nil), cfg.SecretBoxes...),
	}
}

// AddSecretBox registers a secret bounding box to redact via ffmpeg drawbox filters (UNV-03).
func (r *DesktopVideoRecorder) AddSecretBox(box Box) {
	if box.Width <= 0 || box.Height <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.secretBoxes {
		if existing == box {
			return
		}
	}
	r.secretBoxes = append(r.secretBoxes, box)
}

// BuildDrawboxFilter builds a chained ffmpeg drawbox filter string obscuring every secret box.
func BuildDrawboxFilter(boxes []Box, color string) string {
	c := strings.TrimSpace(color)
	if c == "" {
		c = defaultMaskColor
	}
	parts := make([]string, 0, len(boxes))
	for _, b := range boxes {
		if b.Width <= 0 || b.Height <= 0 {
			continue
		}
		x := int(math.Max(0, math.Round(b.X)))
		y := int(math.Max(0, math.Round(b.Y)))
		w := int(math.Max(1, math.Round(b.Width)))
		h := int(math.Max(1, math.Round(b.Height)))
		parts = append(parts, fmt.Sprintf("drawbox=x=%d:y=%d:w=%d:h=%d:color=%s@1.0:t=fill", x, y, w, h, c))
	}
	return strings.Join(parts, ",")
}

func videoCodecForPath(outPath string) string {
	if strings.EqualFold(filepath.Ext(strings.TrimSpace(outPath)), ".mp4") {
		return "h264"
	}
	return "vp8"
}

func appendEncoderArgs(args []string, outPath string) []string {
	if strings.EqualFold(filepath.Ext(strings.TrimSpace(outPath)), ".mp4") {
		return append(args,
			"-c:v", "libx264",
			"-preset", "ultrafast",
			"-pix_fmt", "yuv420p",
			"-movflags", "+faststart",
			outPath,
		)
	}
	return append(args,
		"-c:v", "libvpx",
		"-lag-in-frames", "0",
		"-auto-alt-ref", "0",
		"-b:v", "1M",
		"-deadline", "realtime",
		"-cpu-used", "8",
		outPath,
	)
}

// MaskVideoSecretBoxes re-encodes inputPath into outputPath with opaque drawbox masking over boxes.
func MaskVideoSecretBoxes(ctx context.Context, ffmpegBin, inputPath, outputPath string, boxes []Box, color string) error {
	vf := BuildDrawboxFilter(boxes, color)
	if vf == "" {
		return nil
	}
	bin := strings.TrimSpace(ffmpegBin)
	if bin == "" {
		bin = defaultFFmpegBinary
	}

	dest := outputPath
	inPlace := filepath.Clean(inputPath) == filepath.Clean(outputPath)
	if inPlace {
		ext := filepath.Ext(outputPath)
		base := strings.TrimSuffix(outputPath, ext)
		dest = base + ".masked" + ext
	}

	args := []string{
		"-y",
		"-loglevel", "error",
		"-i", inputPath,
		"-vf", vf,
	}
	args = appendEncoderArgs(args, dest)

	cmd := exec.CommandContext(ctx, bin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(dest)
		return fmt.Errorf("ffmpeg drawbox mask: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if inPlace {
		if err := os.Rename(dest, outputPath); err != nil {
			_ = os.Remove(dest)
			return fmt.Errorf("replace video after drawbox masking: %w", err)
		}
	}
	return nil
}

// BuildFFmpegArgs constructs platform-appropriate ffmpeg arguments for external desktop recording (ADR-010, UNV-03).
func BuildFFmpegArgs(cfg DesktopVideoConfig) []string {
	fps := cfg.Framerate
	if fps <= 0 {
		fps = defaultVideoFramerate
	}
	goos := cfg.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}

	args := []string{
		"-y",
		"-loglevel", "error",
		"-nostats",
		"-progress", "pipe:1",
	}

	switch goos {
	case "darwin":
		args = append(args,
			"-f", "avfoundation",
			"-framerate", strconv.Itoa(fps),
			"-capture_cursor", "1",
			"-i", fmt.Sprintf("%d:none", cfg.ScreenIndex),
		)
	case "windows":
		args = append(args,
			"-f", "gdigrab",
			"-framerate", strconv.Itoa(fps),
			"-i", "desktop",
		)
	default:
		disp := strings.TrimSpace(cfg.Display)
		if disp == "" {
			disp = strings.TrimSpace(os.Getenv("DISPLAY"))
		}
		if disp == "" {
			disp = ":99.0"
		}
		vsize := strings.TrimSpace(cfg.VideoSize)
		if vsize == "" {
			vsize = strings.TrimSpace(os.Getenv("ASSAY_XVFB_SIZE"))
		}
		if vsize == "" {
			vsize = defaultX11VideoSize
		}
		args = append(args,
			"-f", "x11grab",
			"-video_size", vsize,
			"-framerate", strconv.Itoa(fps),
			"-i", disp,
		)
	}

	outPath := strings.TrimSpace(cfg.OutputPath)
	if outPath == "" {
		outPath = "desktop-video.webm"
	}

	vfParts := []string{fmt.Sprintf("fps=%d", fps)}
	if db := BuildDrawboxFilter(cfg.SecretBoxes, cfg.MaskColor); db != "" {
		vfParts = append(vfParts, db)
	}
	vfParts = append(vfParts, "scale=1280:-2")

	args = append(args, "-vf", strings.Join(vfParts, ","))
	return appendEncoderArgs(args, outPath)
}

// Start begins optional ffmpeg desktop video capture, returning Available=false and nil error if ffmpeg is absent.
func (r *DesktopVideoRecorder) Start(ctx context.Context) (DesktopVideoMetadata, error) {
	r.mu.Lock()
	cfg := r.cfg
	r.mu.Unlock()

	resolved, lookErr := cfg.LookPath(cfg.FFmpegBinary)
	if lookErr != nil || strings.TrimSpace(resolved) == "" {
		return DesktopVideoMetadata{
			Available: false,
			Warning:   fmt.Sprintf("optional ffmpeg binary %q not found; desktop video recording skipped", cfg.FFmpegBinary),
		}, nil
	}

	if strings.TrimSpace(cfg.OutputPath) != "" {
		if mkErr := os.MkdirAll(filepath.Dir(cfg.OutputPath), 0o755); mkErr != nil {
			return DesktopVideoMetadata{}, fmt.Errorf("create video output directory: %w", mkErr)
		}
	}

	args := BuildFFmpegArgs(cfg)
	spawnMS := float64(cfg.Now().UnixNano()) / 1e6
	proc, err := cfg.StartProcess(ctx, resolved, args)
	if err != nil {
		return DesktopVideoMetadata{}, fmt.Errorf("spawn ffmpeg desktop recorder: %w", err)
	}

	pipe := proc.StdoutPipe()
	var drainDone chan struct{}
	if pipe != nil {
		drainDone = make(chan struct{})
	}
	r.mu.Lock()
	r.proc = proc
	r.pipe = pipe
	r.spawnEpochMS = spawnMS
	r.pts0EpochMS = spawnMS
	r.lastOutUS = 0
	r.drainDone = drainDone
	r.active = true
	r.mu.Unlock()

	if pipe != nil {
		go r.consumeProgress(pipe, drainDone)
	}

	return DesktopVideoMetadata{
		Available:        true,
		Path:             cfg.OutputPath,
		Codec:            videoCodecForPath(cfg.OutputPath),
		Framerate:        cfg.Framerate,
		MaskedBoxesCount: len(cfg.SecretBoxes),
		SpawnEpochMS:     round2(spawnMS),
		PTS0EpochMS:      round2(spawnMS),
	}, nil
}

// Stop finalizes video capture and computes PTS0 / duration bounds for ADR-010 trace alignment.
func (r *DesktopVideoRecorder) Stop(ctx context.Context) (DesktopVideoMetadata, error) {
	r.mu.Lock()
	if !r.active || r.proc == nil {
		r.mu.Unlock()
		return DesktopVideoMetadata{Available: false}, nil
	}
	proc := r.proc
	pipe := r.pipe
	cfg := r.cfg
	spawnMS := r.spawnEpochMS
	drainDone := r.drainDone
	boxes := append([]Box(nil), r.secretBoxes...)
	r.active = false
	r.proc = nil
	r.pipe = nil
	r.mu.Unlock()

	_ = proc.SignalInterrupt()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- proc.Wait()
	}()

	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		_ = proc.Terminate()
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
		}
	case <-ctx.Done():
		_ = proc.Terminate()
	}

	if drainDone != nil {
		select {
		case <-drainDone:
		case <-time.After(1 * time.Second):
			if pipe != nil {
				_ = pipe.Close()
			}
			select {
			case <-drainDone:
			case <-time.After(250 * time.Millisecond):
			}
		}
	}

	stopMS := float64(cfg.Now().UnixNano()) / 1e6
	r.mu.Lock()
	outUS := r.lastOutUS
	progPTS0 := r.pts0EpochMS
	r.mu.Unlock()

	durationMS := stopMS - spawnMS
	if outUS > 0 {
		durationMS = float64(outUS) / 1000.0
	}
	if durationMS < 0 {
		durationMS = 0
	}
	pts0 := stopMS - durationMS
	if outUS > 0 && progPTS0 > 0 {
		pts0 = progPTS0
	}

	maskedCount := len(cfg.SecretBoxes)
	if len(boxes) > len(cfg.SecretBoxes) && strings.TrimSpace(cfg.OutputPath) != "" {
		if info, err := os.Stat(cfg.OutputPath); err == nil && !info.IsDir() && info.Size() > 0 {
			if resolved, lErr := cfg.LookPath(cfg.FFmpegBinary); lErr == nil && strings.TrimSpace(resolved) != "" {
				if mErr := MaskVideoSecretBoxes(ctx, resolved, cfg.OutputPath, cfg.OutputPath, boxes, cfg.MaskColor); mErr == nil {
					maskedCount = len(boxes)
				}
			}
		}
	}

	return DesktopVideoMetadata{
		Available:        true,
		Path:             cfg.OutputPath,
		Codec:            videoCodecForPath(cfg.OutputPath),
		Framerate:        cfg.Framerate,
		MaskedBoxesCount: maskedCount,
		SpawnEpochMS:     round2(spawnMS),
		PTS0EpochMS:      round2(pts0),
		StopEpochMS:      round2(stopMS),
		DurationMS:       round2(durationMS),
	}, nil
}

func (r *DesktopVideoRecorder) consumeProgress(rc io.ReadCloser, doneCh chan<- struct{}) {
	defer close(doneCh)
	defer rc.Close()

	scanner := bufio.NewScanner(rc)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "out_time_us=") {
			rawVal := strings.TrimPrefix(line, "out_time_us=")
			if us, err := strconv.ParseInt(strings.TrimSpace(rawVal), 10, 64); err == nil && us >= 0 {
				nowMS := float64(r.cfg.Now().UnixNano()) / 1e6
				r.mu.Lock()
				r.lastOutUS = us
				r.pts0EpochMS = nowMS - (float64(us) / 1000.0)
				r.mu.Unlock()
			}
		}
	}
}

// AlignTraceEvents maps each desktop trace timestamp against video PTS0 within toleranceMS (ADR-010).
func AlignTraceEvents(events []TraceEvent, meta DesktopVideoMetadata, toleranceMS float64) []AlignedTraceEvent {
	if !meta.Available {
		return nil
	}
	if toleranceMS <= 0 {
		toleranceMS = defaultTraceAlignToleranceMS
	}
	aligned := make([]AlignedTraceEvent, 0, len(events))
	for _, ev := range events {
		offsetMS := ev.EpochMS - meta.PTS0EpochMS
		inBounds := offsetMS >= -toleranceMS && offsetMS <= meta.DurationMS+toleranceMS
		aligned = append(aligned, AlignedTraceEvent{
			Event:         ev.Event,
			EpochMS:       round2(ev.EpochMS),
			VideoOffsetMS: round2(offsetMS),
			InBounds:      inBounds,
		})
	}
	return aligned
}

func extractTraceEvents(raw any) []TraceEvent {
	var rawList []any
	switch x := raw.(type) {
	case []any:
		rawList = x
	case map[string]any:
		for _, k := range []string{"events", "timeline", "entries", "items"} {
			if arr, ok := x[k].([]any); ok {
				rawList = arr
				break
			}
		}
	}

	out := make([]TraceEvent, 0, len(rawList))
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		epochMS, okTS := extractEpochMS(m)
		if !okTS {
			continue
		}
		label := firstNonEmptyString(
			stringFromAny(m["event"]),
			stringFromAny(m["command"]),
			stringFromAny(m["kind"]),
			"event",
		)
		out = append(out, TraceEvent{
			Event:   label,
			Command: stringFromAny(m["command"]),
			EpochMS: epochMS,
			StepID:  stringFromAny(m["stepId"]),
			Raw:     m,
		})
	}
	return out
}

func extractEpochMS(m map[string]any) (float64, bool) {
	for _, k := range []string{"ts_ms", "timestamp_ms", "epochMs", "timestamp", "started_at", "at", "ts"} {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case float64:
			if t < 1e12 {
				return t * 1000.0, true
			}
			return t, true
		case int64:
			f := float64(t)
			if f < 1e12 {
				return f * 1000.0, true
			}
			return f, true
		case int:
			f := float64(t)
			if f < 1e12 {
				return f * 1000.0, true
			}
			return f, true
		case string:
			s := strings.TrimSpace(t)
			if s == "" {
				continue
			}
			if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return float64(parsed.UnixNano()) / 1e6, true
			}
			if parsed, err := time.Parse(time.RFC3339, s); err == nil {
				return float64(parsed.UnixNano()) / 1e6, true
			}
		}
	}
	return 0, false
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

type osVideoProcess struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
}

func defaultStartVideoProcess(_ context.Context, binary string, args []string) (VideoProcess, error) {
	cmd := exec.Command(binary, args...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &osVideoProcess{cmd: cmd, stdout: pipe}, nil
}

func (p *osVideoProcess) SignalInterrupt() error {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Signal(syscall.SIGINT)
	}
	return nil
}

func (p *osVideoProcess) Terminate() error {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Kill()
	}
	return nil
}

func (p *osVideoProcess) Wait() error {
	if p.cmd != nil {
		return p.cmd.Wait()
	}
	return nil
}

func (p *osVideoProcess) StdoutPipe() io.ReadCloser {
	return p.stdout
}
