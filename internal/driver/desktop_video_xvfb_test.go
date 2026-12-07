package driver

import (
	"context"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/spec"
)

func TestBuildDrawboxFilterAndFFmpegArgsMP4AndWebM(t *testing.T) {
	filter := BuildDrawboxFilter([]Box{
		{X: -4, Y: 18.4, Width: 120.2, Height: 34.8},
		{X: 10, Y: 20, Width: 0, Height: 10}, // zero-width box ignored
		{X: 300, Y: 210, Width: 80, Height: 24},
	}, "")
	wantFilter := "drawbox=x=0:y=18:w=120:h=35:color=black@1.0:t=fill,drawbox=x=300:y=210:w=80:h=24:color=black@1.0:t=fill"
	if filter != wantFilter {
		t.Fatalf("unexpected drawbox filter:\n got: %s\nwant: %s", filter, wantFilter)
	}

	mp4Args := BuildFFmpegArgs(DesktopVideoConfig{
		GOOS:        "linux",
		Display:     ":77.0",
		VideoSize:   "1280x720",
		Framerate:   15,
		SecretBoxes: []Box{{X: 10, Y: 20, Width: 100, Height: 30}},
		OutputPath:  "/tmp/capture.mp4",
	})
	if !containsSlicePair(mp4Args, "-f", "x11grab") || !containsSlicePair(mp4Args, "-video_size", "1280x720") || !containsSlicePair(mp4Args, "-i", ":77.0") {
		t.Fatalf("expected x11grab args in mp4 config: %v", mp4Args)
	}
	if !containsSlicePair(mp4Args, "-c:v", "libx264") || !containsSlicePair(mp4Args, "-pix_fmt", "yuv420p") {
		t.Fatalf("expected h264 yuv420p encoder args for .mp4: %v", mp4Args)
	}
	vfIdx := indexOf(mp4Args, "-vf")
	if vfIdx < 0 || vfIdx+1 >= len(mp4Args) || !strings.Contains(mp4Args[vfIdx+1], "drawbox=x=10:y=20:w=100:h=30:color=black@1.0:t=fill") {
		t.Fatalf("expected drawbox inside -vf chain: %v", mp4Args)
	}

	webmArgs := BuildFFmpegArgs(DesktopVideoConfig{
		GOOS:       "linux",
		Display:    ":78",
		Framerate:  12,
		OutputPath: "/tmp/capture.webm",
	})
	if !containsSlicePair(webmArgs, "-c:v", "libvpx") {
		t.Fatalf("expected libvpx encoder for .webm: %v", webmArgs)
	}

	xvfbArgs := BuildXvfbArgs(":78", "1280x720x24")
	if len(xvfbArgs) < 5 || xvfbArgs[0] != ":78" || !containsSlicePair(xvfbArgs, "-screen", "0") {
		t.Fatalf("unexpected BuildXvfbArgs output: %v", xvfbArgs)
	}
}

func TestFFmpegDrawboxMasksSecretBoxesMP4AndWebM(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("skipping live ffmpeg drawbox test: ffmpeg not found on PATH")
	}

	tmpDir := t.TempDir()
	box := Box{X: 120, Y: 80, Width: 160, Height: 60}

	for _, ext := range []string{".mp4", ".webm"} {
		t.Run("format"+ext, func(t *testing.T) {
			videoPath := filepath.Join(tmpDir, "white"+ext)
			createArgs := []string{
				"-y", "-loglevel", "error",
				"-f", "lavfi", "-i", "color=c=white:s=640x480:r=10:d=0.6",
			}
			createArgs = appendEncoderArgs(createArgs, videoPath)
			if out, runErr := exec.Command(ffmpegBin, createArgs...).CombinedOutput(); runErr != nil {
				if strings.Contains(string(out), "Unknown encoder") {
					t.Skipf("ffmpeg lacks encoder for %s: %s", ext, strings.TrimSpace(string(out)))
				}
				t.Fatalf("generate synthetic %s failed: %v (%s)", ext, runErr, strings.TrimSpace(string(out)))
			}

			if mErr := MaskVideoSecretBoxes(context.Background(), ffmpegBin, videoPath, videoPath, []Box{box}, "black"); mErr != nil {
				t.Fatalf("MaskVideoSecretBoxes(%s) failed: %v", ext, mErr)
			}

			framePath := filepath.Join(tmpDir, "frame"+ext+".png")
			extCmd := exec.Command(ffmpegBin, "-y", "-loglevel", "error", "-i", videoPath, "-frames:v", "1", framePath)
			if out, fErr := extCmd.CombinedOutput(); fErr != nil {
				t.Fatalf("extract frame from masked %s failed: %v (%s)", ext, fErr, strings.TrimSpace(string(out)))
			}

			f, oErr := os.Open(framePath)
			if oErr != nil {
				t.Fatalf("open extracted frame: %v", oErr)
			}
			img, decErr := png.Decode(f)
			_ = f.Close()
			if decErr != nil {
				t.Fatalf("decode extracted frame: %v", decErr)
			}

			inR, inG, inB, _ := img.At(200, 110).RGBA()
			if (inR>>8) > 25 || (inG>>8) > 25 || (inB>>8) > 25 {
				t.Fatalf("expected masked pixel inside box in %s to be black, got rgb=(%d,%d,%d)", ext, inR>>8, inG>>8, inB>>8)
			}

			outR, outG, outB, _ := img.At(20, 20).RGBA()
			if (outR>>8) < 220 || (outG>>8) < 220 || (outB>>8) < 220 {
				t.Fatalf("expected unmasked pixel outside box in %s to remain white, got rgb=(%d,%d,%d)", ext, outR>>8, outG>>8, outB>>8)
			}
		})
	}
}

func TestLinuxXvfbDesktopAndHybridVideoCaptureWithDrawboxMasking(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Xvfb test only runs on linux")
	}
	if os.Getenv("ASSAY_TEST_XVFB") != "1" {
		t.Skip("set ASSAY_TEST_XVFB=1 to run live Xvfb x11grab capture verification")
	}
	if _, err := exec.LookPath("Xvfb"); err != nil {
		t.Fatalf("Xvfb not installed on Linux runner: %v", err)
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("ffmpeg not installed on Linux runner: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	xvfbSess, err := StartXvfb(ctx, XvfbConfig{ScreenSpec: "1280x720x24"})
	if err != nil {
		t.Fatalf("StartXvfb failed: %v", err)
	}
	defer xvfbSess.Close()

	prevDisp := os.Getenv("DISPLAY")
	_ = os.Setenv("DISPLAY", xvfbSess.Display())
	defer func() {
		if prevDisp == "" {
			_ = os.Unsetenv("DISPLAY")
		} else {
			_ = os.Setenv("DISPLAY", prevDisp)
		}
	}()

	tmpDir := t.TempDir()
	secretBox := Box{X: 120, Y: 90, Width: 180, Height: 60}

	// 1. Native DesktopDriver flow (.mp4) with x11grab + dynamic drawbox masking + trace alignment.
	mp4Path := filepath.Join(tmpDir, "desktop-native.mp4")
	var stepEpochMS float64
	nativeRunner := func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
		switch {
		case len(args) >= 3 && args[0] == "session" && args[1] == "start":
			return CommandOutput{Stdout: `{"success":true,"data":{"session_id":"xvfb_native"}}`}, nil
		case len(args) >= 2 && args[0] == "trace" && args[1] == "show":
			return CommandOutput{Stdout: `{"success":true,"data":{"events":[{"event":"click_save","ts_ms":` + formatFloatMS(stepEpochMS) + `}]}}`}, nil
		default:
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}
	}

	recMP4 := NewDesktopVideoRecorder(DesktopVideoConfig{
		OutputPath: mp4Path,
		Display:    xvfbSess.Display(),
		Framerate:  10,
	})
	dd := NewDesktopDriver(
		WithDesktopCommandRunner(nativeRunner),
		WithDesktopVideoRecorder(recMP4),
	)
	if err := dd.OpenSession(ctx, "xvfb_native"); err != nil {
		t.Fatalf("DesktopDriver.OpenSession failed: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	stepEpochMS = float64(time.Now().UnixNano()) / 1e6
	dd.AddVideoSecretBox(secretBox)
	time.Sleep(500 * time.Millisecond)

	evSnap, evErr := dd.CollectDesktopEvidence(ctx)
	if evErr != nil {
		t.Fatalf("CollectDesktopEvidence failed: %v", evErr)
	}
	_ = dd.CloseSession(ctx, "xvfb_native")

	if !evSnap.Video.Available || evSnap.Video.Codec != "h264" || evSnap.Video.MaskedBoxesCount != 1 {
		t.Fatalf("unexpected native Xvfb video metadata: %+v", evSnap.Video)
	}
	if len(evSnap.AlignedTrace) != 1 || !evSnap.AlignedTrace[0].InBounds {
		t.Fatalf("expected aligned trace event within Xvfb MP4 duration bounds: %+v", evSnap.AlignedTrace)
	}
	if info, sErr := os.Stat(mp4Path); sErr != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty %s (err=%v)", mp4Path, sErr)
	}

	// Verify dynamic drawbox mask painted solid black over secretBox on Xvfb MP4 frame.
	mp4Frame := filepath.Join(tmpDir, "mp4-frame.png")
	if out, fErr := exec.Command(ffmpegBin, "-y", "-loglevel", "error", "-i", mp4Path, "-frames:v", "1", mp4Frame).CombinedOutput(); fErr != nil {
		t.Fatalf("extract mp4 frame failed: %v (%s)", fErr, string(out))
	}
	assertPNGPixelBlack(t, mp4Frame, 200, 115)

	// 2. HybridElectronBridge flow (.webm) with x11grab + drawbox masking + trace alignment.
	webmPath := filepath.Join(tmpDir, "electron-hybrid.webm")
	var hybridEpochMS float64
	deskMock := NewDesktopDriver(
		WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			if len(args) >= 2 && args[0] == "trace" && args[1] == "show" {
				return CommandOutput{Stdout: `{"success":true,"data":{"events":[{"event":"electron_save","ts_ms":` + formatFloatMS(hybridEpochMS) + `}]}}`}, nil
			}
			return CommandOutput{Stdout: `{"success":true,"data":{"session_id":"xvfb_hybrid"}}`}, nil
		}),
		WithDesktopVideoRecorder(NewDesktopVideoRecorder(DesktopVideoConfig{
			OutputPath: webmPath,
			Display:    xvfbSess.Display(),
			Framerate:  10,
		})),
	)
	webMock := NewBrowserDriver(WithCommandRunner(func(_ context.Context, _ string, _ []string, _ []string) (CommandOutput, error) {
		return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
	}))
	hb := NewHybridElectronBridge(deskMock, webMock)
	hb.ConfigureSession(SessionConfig{AllowedDomains: []string{"127.0.0.1"}, Headed: true})
	if err := hb.OpenSession(ctx, "xvfb_hybrid"); err != nil {
		t.Fatalf("HybridElectronBridge.OpenSession failed: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	hybridEpochMS = float64(time.Now().UnixNano()) / 1e6
	hb.AddVideoSecretBox(Box{X: 40, Y: 50, Width: 140, Height: 48})
	time.Sleep(500 * time.Millisecond)

	hybSnap, hybErr := hb.CollectDesktopEvidence(ctx)
	if hybErr != nil {
		t.Fatalf("HybridElectronBridge.CollectDesktopEvidence failed: %v", hybErr)
	}
	_ = hb.CloseSession(ctx, "xvfb_hybrid")

	if !hybSnap.Video.Available || hybSnap.Video.Codec != "vp8" || hybSnap.Video.MaskedBoxesCount != 1 {
		t.Fatalf("unexpected hybrid Xvfb video metadata: %+v", hybSnap.Video)
	}
	if len(hybSnap.AlignedTrace) != 1 || !hybSnap.AlignedTrace[0].InBounds {
		t.Fatalf("expected aligned trace event within Xvfb WebM duration bounds: %+v", hybSnap.AlignedTrace)
	}
	if info, sErr := os.Stat(webmPath); sErr != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty %s (err=%v)", webmPath, sErr)
	}
	_ = spec.Step{}
}

func assertPNGPixelBlack(t *testing.T, pngPath string, x, y int) {
	t.Helper()
	f, err := os.Open(pngPath)
	if err != nil {
		t.Fatalf("open %s: %v", pngPath, err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", pngPath, err)
	}
	r, g, b, _ := img.At(x, y).RGBA()
	if (r>>8) > 25 || (g>>8) > 25 || (b>>8) > 25 {
		t.Fatalf("expected black masked pixel at (%d,%d), got rgb=(%d,%d,%d)", x, y, r>>8, g>>8, b>>8)
	}
}

func formatFloatMS(ms float64) string {
	return strconv.FormatFloat(ms, 'f', 2, 64)
}

func indexOf(items []string, needle string) int {
	for i, item := range items {
		if item == needle {
			return i
		}
	}
	return -1
}
