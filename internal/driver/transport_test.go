package driver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/spec"
)

func TestBrowserMCPStdioTransportContractAndFallbackParity(t *testing.T) {
	t.Run("mcp_stdio_accelerates_read_only_probes_and_closes_cleanly", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		var serverErrCh = make(chan error, 1)

		go func() {
			defer serverConn.Close()
			r := bufio.NewReader(serverConn)
			for {
				payload, err := readOneJSONRPCFrame(r)
				if err != nil {
					if err == io.EOF {
						serverErrCh <- nil
					} else {
						serverErrCh <- err
					}
					return
				}
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					} `json:"params"`
				}
				if uErr := json.Unmarshal(payload, &req); uErr != nil {
					serverErrCh <- uErr
					return
				}
				if len(req.ID) == 0 {
					// notifications/initialized
					continue
				}

				var result map[string]any
				switch req.Method {
				case "initialize":
					result = map[string]any{
						"protocolVersion": "2024-11-05",
						"serverInfo":      map[string]any{"name": "agent-browser", "version": "0.43.0"},
					}
				case "tools/call":
					var data map[string]any
					switch req.Params.Name {
					case "browser_get_url":
						data = map[string]any{"url": "https://staging.example.dev/checkout"}
					case "browser_snapshot":
						data = map[string]any{"snapshot": `- button "Apply" [ref=e1]`}
					case "browser_get_count":
						data = map[string]any{"count": 1}
					case "browser_get_text":
						data = map[string]any{"text": "$19.20"}
					case "browser_is_visible":
						data = map[string]any{"visible": true}
					case "browser_is_enabled":
						data = map[string]any{"enabled": true}
					case "browser_is_checked":
						data = map[string]any{"checked": false}
					case "browser_console":
						data = map[string]any{"messages": []any{}}
					case "browser_errors":
						data = map[string]any{"errors": []any{}}
					default:
						data = map[string]any{}
					}
					encoded, _ := json.Marshal(map[string]any{"success": true, "data": data})
					result = map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": string(encoded)},
						},
					}
				}

				respBytes, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(req.ID),
					"result":  result,
				})
				if _, wErr := fmt.Fprintf(serverConn, "Content-Length: %d\r\n\r\n%s", len(respBytes), respBytes); wErr != nil {
					serverErrCh <- wErr
					return
				}
			}
		}()

		cliCalls := 0
		mcpTransport := NewMCPStdioTransport("agent-browser", func(_ context.Context) (MCPConn, error) {
			return clientConn, nil
		})
		defer mcpTransport.Close()

		bd := NewBrowserDriver(
			WithBrowserTransport(mcpTransport),
			WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
				cliCalls++
				return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
			}),
		)

		ctx := context.Background()
		url, err := bd.CurrentURL(ctx)
		if err != nil || url != "https://staging.example.dev/checkout" {
			t.Fatalf("unexpected CurrentURL over MCP: %q err=%v", url, err)
		}
		snap, err := bd.Snapshot(ctx)
		if err != nil || !strings.Contains(snap, "Apply") {
			t.Fatalf("unexpected Snapshot over MCP: %q err=%v", snap, err)
		}
		tgt := spec.Target{Primary: spec.Locator{By: "testid", Value: "cart-total"}}
		txt, err := bd.ElementText(ctx, tgt)
		if err != nil || txt != "$19.20" {
			t.Fatalf("unexpected ElementText over MCP: %q err=%v", txt, err)
		}
		vis, err := bd.ElementVisible(ctx, tgt)
		if err != nil || !vis {
			t.Fatalf("unexpected ElementVisible over MCP: %v err=%v", vis, err)
		}
		en, err := bd.ElementEnabled(ctx, tgt)
		if err != nil || !en {
			t.Fatalf("unexpected ElementEnabled over MCP: %v err=%v", en, err)
		}
		chk, err := bd.ElementChecked(ctx, tgt)
		if err != nil || chk {
			t.Fatalf("unexpected ElementChecked over MCP: %v err=%v", chk, err)
		}
		if msgs, mErr := bd.ConsoleMessages(ctx); mErr != nil || len(msgs) != 0 {
			t.Fatalf("unexpected ConsoleMessages over MCP: %+v err=%v", msgs, mErr)
		}
		if errs, pErr := bd.PageErrors(ctx); pErr != nil || len(errs) != 0 {
			t.Fatalf("unexpected PageErrors over MCP: %+v err=%v", errs, pErr)
		}

		if cliCalls != 0 {
			t.Fatalf("expected zero CLI subprocess spawns when MCP succeeds, got %d", cliCalls)
		}
		stats := bd.TransportStats()
		if stats.Transport != "mcp-stdio" || stats.FastHits < 8 || stats.CLIFallbacks != 0 {
			t.Fatalf("unexpected MCP TransportStats: %+v", stats)
		}
		_ = mcpTransport.Close()
		if sErr := <-serverErrCh; sErr != nil {
			t.Fatalf("mock MCP server error: %v", sErr)
		}
	})

	t.Run("mcp_failure_falls_back_cleanly_to_cli_parity", func(t *testing.T) {
		brokenMCP := NewMCPStdioTransport("nonexistent-agent-browser-bin", func(_ context.Context) (MCPConn, error) {
			return nil, fmt.Errorf("mcp pipe unavailable")
		})
		defer brokenMCP.Close()

		var cliCommands [][]string
		bd := NewBrowserDriver(
			WithBrowserTransport(brokenMCP),
			WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
				cliCommands = append(cliCommands, args)
				return CommandOutput{Stdout: `{"success":true,"data":{"url":"http://127.0.0.1:4173/cart"}}`}, nil
			}),
		)

		u, err := bd.CurrentURL(context.Background())
		if err != nil || u != "http://127.0.0.1:4173/cart" {
			t.Fatalf("expected clean CLI fallback URL, got %q err=%v", u, err)
		}
		if len(cliCommands) != 1 {
			t.Fatalf("expected 1 CLI fallback invocation, got %d", len(cliCommands))
		}
		stats := bd.TransportStats()
		if stats.CLIFallbacks != 1 || !strings.Contains(stats.LastFallbackError, "mcp pipe unavailable") {
			t.Fatalf("expected fallback telemetry recorded, got %+v", stats)
		}
	})
}

type fakeDesktopFFIInvoker struct {
	abi  int
	fn   func(req DesktopFFIRequest) (DesktopFFIResponse, error)
	reqs []DesktopFFIRequest
}

func (f *fakeDesktopFFIInvoker) ABIVersion() int { return f.abi }
func (f *fakeDesktopFFIInvoker) Close() error    { return nil }
func (f *fakeDesktopFFIInvoker) PollJSON(_ context.Context, reqJSON []byte) ([]byte, error) {
	var req DesktopFFIRequest
	if err := json.Unmarshal(reqJSON, &req); err != nil {
		return nil, err
	}
	f.reqs = append(f.reqs, req)
	resp, err := f.fn(req)
	if err != nil {
		return nil, err
	}
	return json.Marshal(resp)
}

func TestDesktopFFITransportABIv7ContractSkeletonIsolationAndFallbackParity(t *testing.T) {
	t.Run("ffi_v7_preserves_skeleton_and_root_surface_isolation", func(t *testing.T) {
		inv := &fakeDesktopFFIInvoker{
			abi: DesktopFFIABIVersion,
			fn: func(req DesktopFFIRequest) (DesktopFFIResponse, error) {
				switch req.Command {
				case "snapshot":
					return DesktopFFIResponse{
						Success: true,
						Data: map[string]any{
							"snapshot": "- button \"Save\" [ref=@d1]",
							"nodes": []any{
								map[string]any{"ref": "@d1", "role": "button", "name": "Save", "enabled": true},
							},
						},
					}, nil
				case "list-surfaces":
					return DesktopFFIResponse{
						Success: true,
						Data:    map[string]any{"surfaces": []any{map[string]any{"kind": "sheet"}}},
					}, nil
				case "is":
					return DesktopFFIResponse{
						Success: true,
						Data:    map[string]any{"value": true},
					}, nil
				default:
					return DesktopFFIResponse{Success: true, Data: map[string]any{}}, nil
				}
			},
		}

		cliSpawns := 0
		dd := NewDesktopDriver(
			WithDesktopTransport(NewFFIPollTransport(inv)),
			WithDesktopCommandRunner(func(_ context.Context, _ string, _ []string, _ []string) (CommandOutput, error) {
				cliSpawns++
				return CommandOutput{Stdout: `{"success":true}`}, nil
			}),
		)
		dd.ConfigureSession(SessionConfig{AppName: "AcmeStudio"})

		ctx := context.Background()

		// 1. Default snapshot -> Skeleton=true, Surface="", RootRef="".
		if _, _, err := dd.SnapshotWithOptions(ctx, "", ""); err != nil {
			t.Fatalf("default snapshot failed: %v", err)
		}
		// 2. Surface snapshot -> Skeleton=false, Surface="sheet".
		if _, _, err := dd.SnapshotWithOptions(ctx, "sheet", ""); err != nil {
			t.Fatalf("surface snapshot failed: %v", err)
		}
		// 3. Subtree root snapshot -> Skeleton=false, RootRef="@d1".
		if _, _, err := dd.SnapshotWithOptions(ctx, "", "@d1"); err != nil {
			t.Fatalf("root snapshot failed: %v", err)
		}
		// 4. list-surfaces and desktop_prop via FFI.
		if present, err := dd.SurfacePresent(ctx, "sheet"); err != nil || !present {
			t.Fatalf("expected SurfacePresent=true over FFI, got %v err=%v", present, err)
		}
		if val, err := dd.DesktopProperty(ctx, spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "button", Name: "Save"}}, "enabled"); err != nil || val != "true" {
			t.Fatalf("expected enabled=true over FFI, got %q err=%v", val, err)
		}

		if cliSpawns != 0 {
			t.Fatalf("expected 0 CLI spawns on FFI v7 fast path, got %d", cliSpawns)
		}
		if len(inv.reqs) < 5 {
			t.Fatalf("expected >=5 FFI requests, got %d", len(inv.reqs))
		}
		if !inv.reqs[0].Skeleton || inv.reqs[0].Surface != "" || inv.reqs[0].RootRef != "" {
			t.Fatalf("req[0] should request skeleton=true only: %+v", inv.reqs[0])
		}
		if inv.reqs[1].Skeleton || inv.reqs[1].Surface != "sheet" {
			t.Fatalf("req[1] surface isolation broken (skeleton must be false): %+v", inv.reqs[1])
		}
		if inv.reqs[2].Skeleton || inv.reqs[2].RootRef != "@d1" {
			t.Fatalf("req[2] --root isolation broken (skeleton must be false): %+v", inv.reqs[2])
		}
		stats := dd.TransportStats()
		if stats.Transport != "ffi-v7" || stats.FastHits < 5 || stats.CLIFallbacks != 0 {
			t.Fatalf("unexpected FFI TransportStats: %+v", stats)
		}

		// Explicitly enforce NormalizeDesktopFFIRequest rejects invalid skeleton + surface/root.
		if _, normErr := NormalizeDesktopFFIRequest(DesktopFFIRequest{Skeleton: true, RootRef: "@d1"}); normErr == nil {
			t.Fatal("expected NormalizeDesktopFFIRequest to reject Skeleton=true combined with RootRef")
		}
	})

	t.Run("abi_mismatch_falls_back_cleanly_to_cli", func(t *testing.T) {
		badABI := &fakeDesktopFFIInvoker{abi: 6} // v6 != v7
		var cliArgs [][]string
		dd := NewDesktopDriver(
			WithDesktopTransport(NewFFIPollTransport(badABI)),
			WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
				cliArgs = append(cliArgs, args)
				return CommandOutput{Stdout: `{"success":true,"data":{"snapshot":"- window \"AcmeStudio\""}}`}, nil
			}),
		)
		dd.ConfigureSession(SessionConfig{AppName: "AcmeStudio"})

		ok, err := dd.WindowExists(context.Background(), "AcmeStudio")
		if err != nil || !ok {
			t.Fatalf("expected CLI fallback WindowExists=true, got %v err=%v", ok, err)
		}
		if len(cliArgs) != 1 || containsSlicePair(cliArgs[0], "--skeleton", "--surface") {
			t.Fatalf("unexpected CLI fallback args: %+v", cliArgs)
		}
		stats := dd.TransportStats()
		if stats.CLIFallbacks != 1 || !strings.Contains(stats.LastFallbackError, "ABI mismatch") {
			t.Fatalf("expected ABI mismatch fallback telemetry, got %+v", stats)
		}
	})
}
