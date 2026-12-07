package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// DesktopFFIABIVersion specifies the required ABI version of `libagent_desktop_ffi` (SRS §6, SRS-008).
const DesktopFFIABIVersion = 7

// DesktopPollTransport abstracts optional fast desktop AX/state polling (e.g. `libagent_desktop_ffi` ABI v7).
type DesktopPollTransport interface {
	Name() string
	Poll(ctx context.Context, req DesktopFFIRequest) (DesktopFFIResponse, error)
	Close() error
}

// DesktopFFIRequest carries structured polling parameters with strict --skeleton / --root / --surface isolation.
type DesktopFFIRequest struct {
	ABIVersion  int    `json:"abiVersion"`
	SessionID   string `json:"sessionId,omitempty"`
	Command     string `json:"command"`
	App         string `json:"app,omitempty"`
	Surface     string `json:"surface,omitempty"`
	RootRef     string `json:"rootRef,omitempty"`
	Skeleton    bool   `json:"skeleton"`
	Compact     bool   `json:"compact"`
	Interactive bool   `json:"interactive"`
	Ref         string `json:"ref,omitempty"`
	Property    string `json:"property,omitempty"`
}

// DesktopFFIResponse normalizes JSON payloads returned by `libagent_desktop_ffi`.
type DesktopFFIResponse struct {
	Success bool           `json:"success"`
	Error   string         `json:"error,omitempty"`
	Raw     string         `json:"raw,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
}

// DesktopFFIInvoker invokes the underlying C ABI (`ad_abi_version`, `ad_poll_json`, `ad_free_string`).
type DesktopFFIInvoker interface {
	ABIVersion() int
	PollJSON(ctx context.Context, reqJSON []byte) ([]byte, error)
	Close() error
}

// FFIPollTransport accelerates read-only `DesktopDriver` polling via `libagent_desktop_ffi` (ABI v7).
type FFIPollTransport struct {
	invoker DesktopFFIInvoker
}

// NewFFIPollTransport wraps an ABI-versioned `DesktopFFIInvoker` for accelerated desktop AX polling.
func NewFFIPollTransport(invoker DesktopFFIInvoker) *FFIPollTransport {
	return &FFIPollTransport{invoker: invoker}
}

// OpenDesktopFFITransport loads `libagent_desktop_ffi` when built with CGo + `-tags desktop_ffi`,
// otherwise returns a clean fallback error so static builds stay zero-dependency.
func OpenDesktopFFITransport(libPath string) (DesktopPollTransport, error) {
	inv, err := loadDesktopFFIInvoker(libPath)
	if err != nil {
		return nil, err
	}
	return NewFFIPollTransport(inv), nil
}

// Name identifies this desktop polling transport.
func (t *FFIPollTransport) Name() string {
	return fmt.Sprintf("ffi-v%d", DesktopFFIABIVersion)
}

// Close releases any underlying dynamic library handle.
func (t *FFIPollTransport) Close() error {
	if t == nil || t.invoker == nil {
		return nil
	}
	return t.invoker.Close()
}

// NormalizeDesktopFFIRequest enforces mutual exclusion between --skeleton and --surface/--root isolation.
func NormalizeDesktopFFIRequest(req DesktopFFIRequest) (DesktopFFIRequest, error) {
	if req.Skeleton && (strings.TrimSpace(req.Surface) != "" || strings.TrimSpace(req.RootRef) != "") {
		return req, errors.New("FFI isolation violation: skeleton cannot be combined with surface or rootRef")
	}
	req.ABIVersion = DesktopFFIABIVersion
	req.App = strings.TrimSpace(req.App)
	req.Surface = strings.TrimSpace(req.Surface)
	req.RootRef = strings.TrimSpace(req.RootRef)
	req.Command = strings.TrimSpace(req.Command)
	return req, nil
}

// Poll verifies ABI v7, enforces `--skeleton`/`--root` isolation, and decodes the FFI JSON response.
func (t *FFIPollTransport) Poll(ctx context.Context, req DesktopFFIRequest) (DesktopFFIResponse, error) {
	if err := ctx.Err(); err != nil {
		return DesktopFFIResponse{}, err
	}
	if t == nil || t.invoker == nil {
		return DesktopFFIResponse{}, errors.New("desktop FFI invoker is unavailable")
	}
	if gotABI := t.invoker.ABIVersion(); gotABI != DesktopFFIABIVersion {
		return DesktopFFIResponse{}, fmt.Errorf("libagent_desktop_ffi ABI mismatch: got v%d, want v%d", gotABI, DesktopFFIABIVersion)
	}

	cleanReq, err := NormalizeDesktopFFIRequest(req)
	if err != nil {
		return DesktopFFIResponse{}, err
	}

	encoded, err := json.Marshal(cleanReq)
	if err != nil {
		return DesktopFFIResponse{}, fmt.Errorf("marshal FFI request: %w", err)
	}

	rawBytes, err := t.invoker.PollJSON(ctx, encoded)
	if err != nil {
		return DesktopFFIResponse{}, err
	}
	var resp DesktopFFIResponse
	if jErr := json.Unmarshal(rawBytes, &resp); jErr != nil {
		return DesktopFFIResponse{}, fmt.Errorf("decode FFI JSON response: %w", jErr)
	}
	resp.Raw = strings.TrimSpace(string(rawBytes))
	if !resp.Success {
		msg := strings.TrimSpace(resp.Error)
		if msg == "" {
			msg = "desktop FFI poll returned success=false"
		}
		return DesktopFFIResponse{}, errors.New(msg)
	}
	return resp, nil
}
