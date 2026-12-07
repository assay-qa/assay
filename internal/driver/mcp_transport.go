package driver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// TransportStats tracks fast-path transport usage and deterministic CLI fallback counts (SRS-008).
type TransportStats struct {
	Transport         string `json:"transport"`
	FastHits          int64  `json:"fastHits"`
	CLIFallbacks      int64  `json:"cliFallbacks"`
	LastFallbackError string `json:"lastFallbackError,omitempty"`
}

// BrowserPollTransport abstracts an optional accelerated polling channel (e.g. `agent-browser mcp` stdio).
type BrowserPollTransport interface {
	Name() string
	Call(ctx context.Context, sessionID, tool string, params map[string]any) (map[string]any, error)
	Close() error
}

// MCPConn represents a bidirectional stream to an MCP stdio server process or pipe.
type MCPConn interface {
	io.ReadWriteCloser
}

// MCPDialFunc starts or opens an MCP stdio stream on demand.
type MCPDialFunc func(ctx context.Context) (MCPConn, error)

// MCPStdioTransport speaks JSON-RPC 2.0 over stdio to `agent-browser mcp` for fast read-only browser polling.
// Any transport or RPC error is surfaced so BrowserDriver seamlessly falls back to `agent-browser --json` CLI.
type MCPStdioTransport struct {
	mu          sync.Mutex
	binary      string
	dial        MCPDialFunc
	conn        MCPConn
	reader      *bufio.Reader
	initialized bool
	nextID      int64
	closed      bool
}

// NewMCPStdioTransport constructs an optional MCP stdio polling transport for binary (default "agent-browser").
func NewMCPStdioTransport(binary string, dial ...MCPDialFunc) *MCPStdioTransport {
	cleanBin := strings.TrimSpace(binary)
	if cleanBin == "" {
		cleanBin = defaultBrowserBinary
	}
	var customDial MCPDialFunc
	if len(dial) > 0 {
		customDial = dial[0]
	}
	t := &MCPStdioTransport{
		binary: cleanBin,
		nextID: 1,
	}
	if customDial != nil {
		t.dial = customDial
	} else {
		t.dial = t.defaultDial
	}
	return t
}

// Name identifies this fast transport channel.
func (t *MCPStdioTransport) Name() string {
	return "mcp-stdio"
}

func (t *MCPStdioTransport) defaultDial(_ context.Context) (MCPConn, error) {
	cmd := exec.Command(t.binary, "mcp")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start %s mcp: %w", t.binary, err)
	}
	return &processMCPConn{
		cmd:    cmd,
		stdin:  stdin,
		stdout: stdout,
	}, nil
}

type processMCPConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
}

func (p *processMCPConn) Read(b []byte) (int, error) {
	return p.stdout.Read(b)
}

func (p *processMCPConn) Write(b []byte) (int, error) {
	return p.stdin.Write(b)
}

func (p *processMCPConn) Close() error {
	_ = p.stdin.Close()
	_ = p.stdout.Close()
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	}
	return nil
}

// Call invokes an MCP tool via JSON-RPC 2.0 `tools/call` on the active stdio connection.
func (t *MCPStdioTransport) Call(ctx context.Context, sessionID, tool string, params map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("mcp transport closed")
	}

	if err := t.ensureReadyLocked(ctx); err != nil {
		return nil, err
	}

	args := make(map[string]any, len(params)+1)
	for k, v := range params {
		args[k] = v
	}
	if strings.TrimSpace(sessionID) != "" {
		args["session"] = sessionID
	}

	rawResult, err := t.rpcLocked(ctx, "tools/call", map[string]any{
		"name":      tool,
		"arguments": args,
	})
	if err != nil {
		t.resetConnLocked()
		return nil, err
	}
	return extractMCPToolData(rawResult)
}

// Close shuts down any active MCP stdio connection.
func (t *MCPStdioTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.resetConnLocked()
	return nil
}

func (t *MCPStdioTransport) resetConnLocked() {
	if t.conn != nil {
		_ = t.conn.Close()
	}
	t.conn = nil
	t.reader = nil
	t.initialized = false
}

func (t *MCPStdioTransport) ensureReadyLocked(ctx context.Context) error {
	if t.conn == nil {
		c, err := t.dial(ctx)
		if err != nil {
			return err
		}
		t.conn = c
		t.reader = bufio.NewReader(c)
		t.initialized = false
	}
	if t.initialized {
		return nil
	}

	_, err := t.rpcLocked(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "assay",
			"version": "0.1.0",
		},
	})
	if err != nil {
		t.resetConnLocked()
		return fmt.Errorf("mcp initialize: %w", err)
	}
	if err := t.notifyLocked(ctx, "notifications/initialized", map[string]any{}); err != nil {
		t.resetConnLocked()
		return fmt.Errorf("mcp initialized notification: %w", err)
	}
	t.initialized = true
	return nil
}

func (t *MCPStdioTransport) notifyLocked(ctx context.Context, method string, params map[string]any) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	return writeFramedJSONRPC(ctx, t.conn, msg)
}

func (t *MCPStdioTransport) rpcLocked(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	id := t.nextID
	t.nextID++

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := writeFramedJSONRPC(ctx, t.conn, req); err != nil {
		return nil, err
	}

	type rpcEnvelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	for {
		payload, err := readJSONRPCMessage(ctx, t.reader)
		if err != nil {
			return nil, err
		}
		var env rpcEnvelope
		if jErr := json.Unmarshal(payload, &env); jErr != nil {
			continue
		}
		if len(env.ID) == 0 {
			// Skip asynchronous server notifications.
			continue
		}
		var gotID int64
		if json.Unmarshal(env.ID, &gotID) != nil || gotID != id {
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("mcp rpc error %d: %s", env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	}
}

func writeFramedJSONRPC(ctx context.Context, w io.Writer, msg any) error {
	if w == nil {
		return errors.New("mcp connection is nil")
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	frame := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	errCh := make(chan error, 1)
	go func() {
		_, wErr := io.WriteString(w, frame)
		errCh <- wErr
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case wErr := <-errCh:
		return wErr
	}
}

func readJSONRPCMessage(ctx context.Context, r *bufio.Reader) ([]byte, error) {
	if r == nil {
		return nil, errors.New("mcp reader is nil")
	}
	type readResult struct {
		data []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		data, err := readOneJSONRPCFrame(r)
		ch <- readResult{data: data, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		return res.data, res.err
	}
}

func readOneJSONRPCFrame(r *bufio.Reader) ([]byte, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "{") {
				return []byte(trimmed), nil
			}
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Support line-delimited JSON-RPC alongside LSP Content-Length framing.
		if strings.HasPrefix(trimmed, "{") {
			return []byte(trimmed), nil
		}
		contentLen := -1
		if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
			rawLen := strings.TrimSpace(trimmed[len("content-length:"):])
			if n, pErr := strconv.Atoi(rawLen); pErr == nil && n >= 0 {
				contentLen = n
			}
		}
		for {
			hdrLine, hErr := r.ReadString('\n')
			if hErr != nil {
				return nil, hErr
			}
			hdrTrimmed := strings.TrimSpace(hdrLine)
			if hdrTrimmed == "" {
				break
			}
			if contentLen < 0 && strings.HasPrefix(strings.ToLower(hdrTrimmed), "content-length:") {
				rawLen := strings.TrimSpace(hdrTrimmed[len("content-length:"):])
				if n, pErr := strconv.Atoi(rawLen); pErr == nil && n >= 0 {
					contentLen = n
				}
			}
		}
		if contentLen < 0 || contentLen > 16<<20 {
			return nil, fmt.Errorf("invalid Content-Length %d in MCP response", contentLen)
		}
		buf := make([]byte, contentLen)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return bytes.TrimSpace(buf), nil
	}
}

func extractMCPToolData(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var payload struct {
		IsError           bool           `json:"isError"`
		StructuredContent map[string]any `json:"structuredContent"`
		Data              map[string]any `json:"data"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	if payload.IsError {
		msg := "mcp tool returned error"
		if len(payload.Content) > 0 && strings.TrimSpace(payload.Content[0].Text) != "" {
			msg = strings.TrimSpace(payload.Content[0].Text)
		}
		return nil, errors.New(msg)
	}
	if payload.StructuredContent != nil {
		return payload.StructuredContent, nil
	}
	if payload.Data != nil {
		return payload.Data, nil
	}
	for _, c := range payload.Content {
		txt := strings.TrimSpace(c.Text)
		if txt == "" {
			continue
		}
		var parsed map[string]any
		if json.Unmarshal([]byte(txt), &parsed) == nil {
			if inner, ok := parsed["data"].(map[string]any); ok {
				return inner, nil
			}
			return parsed, nil
		}
		return map[string]any{"text": txt, "snapshot": txt}, nil
	}
	var fallback map[string]any
	if json.Unmarshal(raw, &fallback) == nil {
		return fallback, nil
	}
	return map[string]any{}, nil
}
