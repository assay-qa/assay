package studio

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/assay-qa/assay/internal/cloud"
)

const (
	wsGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSMessageBytes = 16 << 20 // 16 MiB

	wsOpContinuation byte = 0x0
	wsOpText         byte = 0x1
	wsOpBinary       byte = 0x2
	wsOpClose        byte = 0x8
	wsOpPing         byte = 0x9
	wsOpPong         byte = 0xA
)

// wsConn implements minimal RFC 6455 message framing over an upgraded or dialed TCP connection.
type wsConn struct {
	conn     net.Conn
	br       *bufio.Reader
	isClient bool
	writeMu  sync.Mutex
	closeMu  sync.Mutex
	closed   bool
}

func newWSConn(conn net.Conn, br *bufio.Reader, isClient bool) *wsConn {
	if br == nil {
		br = bufio.NewReader(conn)
	}
	return &wsConn{
		conn:     conn,
		br:       br,
		isClient: isClient,
	}
}

func computeWebSocketAccept(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, strings.TrimSpace(key)+wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "Upgrade: websocket required", http.StatusBadRequest)
		return nil, errors.New("missing Upgrade: websocket header")
	}
	if !headerContainsToken(r.Header.Get("Connection"), "upgrade") {
		http.Error(w, "Connection: Upgrade required", http.StatusBadRequest)
		return nil, errors.New("missing Connection: Upgrade header")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "Sec-WebSocket-Key required", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	if ver := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")); ver != "" && ver != "13" {
		http.Error(w, "Sec-WebSocket-Version 13 required", http.StatusBadRequest)
		return nil, fmt.Errorf("unsupported Sec-WebSocket-Version %q", ver)
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "webserver does not support hijacking", http.StatusInternalServerError)
		return nil, errors.New("response writer does not implement http.Hijacker")
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, fmt.Errorf("hijack ws connection: %w", err)
	}

	accept := computeWebSocketAccept(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := io.WriteString(conn, resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write 101 switching protocols: %w", err)
	}
	return newWSConn(conn, rw.Reader, false), nil
}

func dialWebSocket(ctx context.Context, rawURL, origin string) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse upstream ws url: %w", err)
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("only loopback ws:// upstream scheme is supported (got %q)", u.Scheme)
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("dial upstream ws %s: %w", u.Host, err)
	}

	var keyRaw [16]byte
	if _, err := rand.Read(keyRaw[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyRaw[:])

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&req, "Host: %s\r\n", u.Host)
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", secKey)
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	if origin != "" {
		fmt.Fprintf(&req, "Origin: %s\r\n", origin)
	}
	req.WriteString("\r\n")

	if _, err := io.WriteString(conn, req.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	httpResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read upstream ws handshake: %w", err)
	}
	if httpResp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("upstream ws handshake failed: %s", httpResp.Status)
	}
	wantAccept := computeWebSocketAccept(secKey)
	if strings.TrimSpace(httpResp.Header.Get("Sec-WebSocket-Accept")) != wantAccept {
		_ = conn.Close()
		return nil, errors.New("upstream ws Sec-WebSocket-Accept mismatch")
	}

	return newWSConn(conn, br, true), nil
}

func (c *wsConn) ReadMessage() (byte, []byte, error) {
	var (
		msgOp byte
		buf   []byte
	)
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case wsOpClose:
			_ = c.WriteControlClose()
			return 0, nil, io.EOF
		case wsOpPing:
			_ = c.WriteMessage(wsOpPong, payload)
			continue
		case wsOpPong:
			continue
		case wsOpText, wsOpBinary:
			msgOp = op
			buf = append(buf[:0], payload...)
		case wsOpContinuation:
			if msgOp == 0 {
				return 0, nil, errors.New("unexpected continuation frame")
			}
			if len(buf)+len(payload) > maxWSMessageBytes {
				return 0, nil, errors.New("websocket message exceeds size limit")
			}
			buf = append(buf, payload...)
		default:
			return 0, nil, fmt.Errorf("unsupported websocket opcode 0x%x", op)
		}
		if fin {
			return msgOp, buf, nil
		}
	}
}

func (c *wsConn) readFrame() (bool, byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin := (hdr[0] & 0x80) != 0
	op := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > maxWSMessageBytes {
		return false, 0, nil, fmt.Errorf("websocket frame too large (%d bytes)", length)
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	payload := make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}
	return fin, op, payload, nil
}

func (c *wsConn) WriteMessage(op byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	header := make([]byte, 0, 14)
	header = append(header, 0x80|op)

	maskBit := byte(0)
	if c.isClient {
		maskBit = 0x80
	}

	n := len(payload)
	switch {
	case n <= 125:
		header = append(header, maskBit|byte(n))
	case n <= 65535:
		header = append(header, maskBit|126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		header = append(header, ext[:]...)
	default:
		header = append(header, maskBit|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, ext[:]...)
	}

	out := make([]byte, len(header)+n)
	copy(out, header)
	dataStart := len(header)

	if c.isClient {
		var maskKey [4]byte
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		// Insert maskKey right before payload in out.
		out = make([]byte, len(header)+4+n)
		copy(out, header)
		copy(out[len(header):], maskKey[:])
		dataStart = len(header) + 4
		for i, b := range payload {
			out[dataStart+i] = b ^ maskKey[i%4]
		}
	} else {
		copy(out[dataStart:], payload)
	}

	_, err := c.conn.Write(out)
	return err
}

func (c *wsConn) WriteControlClose() error {
	return c.WriteMessage(wsOpClose, nil)
}

func (c *wsConn) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.conn.Close()
}

func headerContainsToken(headerVal, token string) bool {
	for _, part := range strings.Split(headerVal, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

func (s *Server) handleStreamWS(w http.ResponseWriter, r *http.Request) {
	if !validateHost(r, s.expectedHost()) {
		writeJSONError(w, http.StatusForbidden, ErrCodeHostMismatch, "forbidden Host header")
		return
	}
	if !validateOrigin(r, s.URL(), true) {
		writeJSONError(w, http.StatusForbidden, ErrCodeOriginMismatch, "forbidden Origin header")
		return
	}
	sid, _, ok := s.auth.ValidateSessionIdentity(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "valid Studio session cookie required")
		return
	}
	wsIdent, _ := s.auth.SessionIdentity(sid)
	ticket := r.URL.Query().Get("ticket")
	if !s.auth.ConsumeWSTicket(ticket, sid) {
		writeJSONError(w, http.StatusForbidden, ErrCodeTicketInvalid, "invalid, expired, or already-used WebSocket ticket")
		return
	}

	clientWS, err := upgradeWebSocket(w, r)
	if err != nil {
		return
	}
	defer clientWS.Close()

	var upstreamWS *wsConn
	if upURL := strings.TrimSpace(s.cfg.UpstreamWSURL); upURL != "" {
		up, dialErr := dialWebSocket(r.Context(), upURL, s.URL())
		if dialErr != nil {
			_ = sendWSJSON(clientWS, map[string]any{
				"type":      "proxy_error",
				"errorCode": "ASY-STUDIO-UPSTREAM",
				"error":     dialErr.Error(),
			})
			_ = clientWS.WriteControlClose()
			return
		}
		upstreamWS = up
		defer upstreamWS.Close()
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var wg sync.WaitGroup
	if upstreamWS != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			for {
				op, payload, rErr := upstreamWS.ReadMessage()
				if rErr != nil {
					_ = clientWS.WriteControlClose()
					return
				}
				if wErr := clientWS.WriteMessage(op, payload); wErr != nil {
					return
				}
			}
		}()
	} else {
		_ = sendWSJSON(clientWS, map[string]any{
			"type":      "studio_ready",
			"env":       s.cfg.EnvName,
			"recording": s.tap.Recording(),
		})
	}

	for {
		op, payload, rErr := clientWS.ReadMessage()
		if rErr != nil {
			cancel()
			break
		}
		if upstreamWS != nil {
			if isPacingAck(op, payload) {
				s.acksRelayed.Add(1)
			}
			if wErr := upstreamWS.WriteMessage(op, payload); wErr != nil {
				cancel()
				break
			}
		} else if isPacingAck(op, payload) {
			s.acksRelayed.Add(1)
		}

		if op == wsOpText {
			if ev, matched := parseInputTapEvent(payload); matched {
				if cErr := cloud.Authorize(wsIdent, cloud.PermRunsWrite); cErr != nil {
					_ = sendWSJSON(clientWS, map[string]any{
						"type":      "rbac_error",
						"errorCode": cErr.Code,
						"error":     cErr.Message,
					})
					continue
				}
				if s.tap.Recording() {
					step, recorded, tapErr := s.tap.Correlate(ctx, ev)
					if tapErr == nil && recorded {
						_ = sendWSJSON(clientWS, map[string]any{
							"type": "recorded_step",
							"step": step,
						})
					}
				}
			}
		}
	}

	wg.Wait()
}

func sendWSJSON(c *wsConn, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.WriteMessage(wsOpText, raw)
}

func isPacingAck(op byte, payload []byte) bool {
	if op != wsOpText {
		return false
	}
	var msg map[string]any
	if json.Unmarshal(payload, &msg) != nil {
		return false
	}
	typ, _ := msg["type"].(string)
	pacing, _ := msg["pacing"].(string)
	return strings.EqualFold(typ, "ack") || strings.EqualFold(pacing, "ack")
}

func parseInputTapEvent(payload []byte) (InputEvent, bool) {
	var raw struct {
		Type   string  `json:"type"`
		Action string  `json:"action"`
		X      float64 `json:"x"`
		Y      float64 `json:"y"`
		Ref    string  `json:"ref"`
		Text   string  `json:"text"`
		Value  string  `json:"value"`
		Key    string  `json:"key"`
		URL    string  `json:"url"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return InputEvent{}, false
	}

	kind := strings.ToLower(strings.TrimSpace(raw.Action))
	if kind == "" {
		kind = strings.ToLower(strings.TrimSpace(raw.Type))
	}
	switch kind {
	case "click", "dblclick", "fill", "type", "press", "open", "input":
	default:
		return InputEvent{}, false
	}
	val := raw.Text
	if val == "" {
		val = raw.Value
	}
	return InputEvent{
		Kind: kind,
		X:    raw.X,
		Y:    raw.Y,
		Ref:  raw.Ref,
		Text: val,
		Key:  raw.Key,
		URL:  raw.URL,
	}, true
}
