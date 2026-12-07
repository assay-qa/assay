package driver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultXvfbBinary       = "Xvfb"
	defaultXvfbScreenSpec   = "1280x720x24"
	defaultXvfbDisplay      = ":99"
	defaultXvfbReadyTimeout = 4 * time.Second
)

// XvfbConfig configures an ephemeral Linux Xvfb virtual framebuffer display (UNV-03, TSD §11.1 #5).
type XvfbConfig struct {
	Display      string
	ScreenSpec   string
	XvfbBinary   string
	ReadyTimeout time.Duration
	LookPath     func(file string) (string, error)
}

// XvfbSession owns a spawned Xvfb process and restores the previous DISPLAY on Close.
type XvfbSession struct {
	mu      sync.Mutex
	display string
	cmd     *exec.Cmd
	waitCh  chan error
	closed  bool
}

// BuildXvfbArgs constructs the CLI flags to start Xvfb on display with screenSpec.
func BuildXvfbArgs(display, screenSpec string) []string {
	disp := strings.TrimSpace(display)
	if disp == "" {
		disp = defaultXvfbDisplay
	}
	spec := strings.TrimSpace(screenSpec)
	if spec == "" {
		spec = defaultXvfbScreenSpec
	}
	return []string{
		disp,
		"-screen", "0", spec,
		"-nolisten", "tcp",
		"-ac",
	}
}

// StartXvfb spawns an isolated virtual X11 display and waits for its UNIX socket to become ready.
func StartXvfb(ctx context.Context, cfg XvfbConfig) (*XvfbSession, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("Xvfb is supported only on linux (current GOOS=%s)", runtime.GOOS)
	}
	lookPath := cfg.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	bin := strings.TrimSpace(cfg.XvfbBinary)
	if bin == "" {
		bin = defaultXvfbBinary
	}
	resolved, err := lookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("xvfb binary %q not found: %w", bin, err)
	}

	disp := normalizeXDisplay(cfg.Display)
	if disp == "" {
		disp = findAvailableXDisplay(99, 199)
	}
	screenSpec := strings.TrimSpace(cfg.ScreenSpec)
	if screenSpec == "" {
		if size := strings.TrimSpace(os.Getenv("ASSAY_XVFB_SIZE")); size != "" {
			screenSpec = size + "x24"
		} else {
			screenSpec = defaultXvfbScreenSpec
		}
	}
	readyTimeout := cfg.ReadyTimeout
	if readyTimeout <= 0 {
		readyTimeout = defaultXvfbReadyTimeout
	}

	args := BuildXvfbArgs(disp, screenSpec)
	cmd := exec.Command(resolved, args...)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawn Xvfb on %s: %w", disp, err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	sockPath := x11SocketPath(disp)
	deadline := time.Now().Add(readyTimeout)
	for {
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			<-waitCh
			return nil, ctx.Err()
		case waitErr := <-waitCh:
			return nil, fmt.Errorf("Xvfb exited early on %s: %v", disp, waitErr)
		default:
		}
		if _, statErr := os.Stat(sockPath); statErr == nil {
			return &XvfbSession{
				display: disp,
				cmd:     cmd,
				waitCh:  waitCh,
			}, nil
		}
		if time.Now().After(deadline) {
			// Fall back if socket directory layout differs (e.g. non-/tmp/.X11-unix containers) while process is alive.
			return &XvfbSession{
				display: disp,
				cmd:     cmd,
				waitCh:  waitCh,
			}, nil
		}
		time.Sleep(40 * time.Millisecond)
	}
}

// Display returns the X11 DISPLAY string (e.g., ":99").
func (s *XvfbSession) Display() string {
	if s == nil {
		return ""
	}
	return s.display
}

// Close terminates the Xvfb process cleanly.
func (s *XvfbSession) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cmd := s.cmd
	waitCh := s.waitCh
	s.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		select {
		case <-waitCh:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// ResolveLinuxDisplay returns an existing DISPLAY on Linux or spawns an ephemeral Xvfb session when headless.
func ResolveLinuxDisplay(ctx context.Context, preferredDisplay string) (string, func(), error) {
	if d := strings.TrimSpace(preferredDisplay); d != "" {
		return d, func() {}, nil
	}
	if d := strings.TrimSpace(os.Getenv("DISPLAY")); d != "" {
		return d, func() {}, nil
	}
	sess, err := StartXvfb(ctx, XvfbConfig{})
	if err != nil {
		return "", func() {}, err
	}
	return sess.Display(), func() { _ = sess.Close() }, nil
}

func normalizeXDisplay(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "."); idx > 0 {
		s = s[:idx]
	}
	if !strings.HasPrefix(s, ":") {
		s = ":" + s
	}
	return s
}

func findAvailableXDisplay(minNum, maxNum int) string {
	for n := minNum; n <= maxNum; n++ {
		disp := fmt.Sprintf(":%d", n)
		lockFile := fmt.Sprintf("/tmp/.X%d-lock", n)
		if _, err := os.Stat(lockFile); os.IsNotExist(err) {
			if _, sockErr := os.Stat(x11SocketPath(disp)); os.IsNotExist(sockErr) {
				return disp
			}
		}
	}
	return defaultXvfbDisplay
}

func x11SocketPath(display string) string {
	numStr := strings.TrimPrefix(normalizeXDisplay(display), ":")
	if n, err := strconv.Atoi(numStr); err == nil {
		return fmt.Sprintf("/tmp/.X11-unix/X%d", n)
	}
	return "/tmp/.X11-unix/X99"
}
