package studio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/explore"
	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

type stubSnapshotProvider struct {
	nodes []AXNode
}

func (s *stubSnapshotProvider) InteractiveSnapshot(context.Context) ([]AXNode, error) {
	out := make([]AXNode, len(s.nodes))
	copy(out, s.nodes)
	return out, nil
}

type stubStudioRunner struct {
	fn func(ctx context.Context, sp *spec.TestSpec) (runner.RunResult, error)
}

func (r *stubStudioRunner) Execute(ctx context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
	return r.fn(ctx, sp)
}

type mockCLIProvider struct {
	name    string
	content string
}

func (m *mockCLIProvider) Name() string { return m.name }

func (m *mockCLIProvider) CompleteJSON(context.Context, model.RoleRequest) (model.ProviderResponse, error) {
	return model.ProviderResponse{
		Provider:  m.name,
		Model:     "gpt-test",
		Content:   m.content,
		TokensIn:  80,
		TokensOut: 40,
	}, nil
}

func startTestStudioServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	if cfg.WorkDir == "" {
		cfg.WorkDir = t.TempDir()
	}
	if cfg.EvidenceDir == "" {
		cfg.EvidenceDir = filepath.Join(cfg.WorkDir, ".assay", "evidence")
	}
	cfg.Port = 0
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

func newTestHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newAuthenticatedClient(t *testing.T, srv *Server) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := newTestHTTPClient()
	client.Jar = jar
	resp, err := client.Get(srv.BootstrapURL())
	if err != nil {
		t.Fatalf("GET bootstrap: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 redirect on bootstrap, got %d", resp.StatusCode)
	}
	return client
}

func TestLoopbackBindingHostAndOriginGuards(t *testing.T) {
	srv := startTestStudioServer(t, Config{})

	if !strings.HasPrefix(srv.Addr(), "127.0.0.1:") {
		t.Fatalf("expected strict 127.0.0.1 bind, got %q", srv.Addr())
	}

	client := newAuthenticatedClient(t, srv)

	// Reject mismatched Host (DNS rebinding / localhost alias).
	for _, badHost := range []string{"evil.example:4900", strings.Replace(srv.Addr(), "127.0.0.1", "localhost", 1)} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL()+"/api/v1/health", nil)
		req.Host = badHost
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request with Host %q failed: %v", badHost, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), ErrCodeHostMismatch) {
			t.Fatalf("expected 403 %s for Host=%q, got %d body=%s", ErrCodeHostMismatch, badHost, resp.StatusCode, string(raw))
		}
	}

	// Reject missing or mismatched Origin on POST mutation.
	for _, tc := range []struct {
		name   string
		origin string
	}{
		{name: "missing_origin", origin: ""},
		{name: "cross_port_origin", origin: "http://127.0.0.1:9999"},
		{name: "external_origin", origin: "https://attacker.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/auth/ws-ticket", nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), ErrCodeOriginMismatch) {
				t.Fatalf("expected 403 %s, got %d body=%s", ErrCodeOriginMismatch, resp.StatusCode, string(raw))
			}
		})
	}

	// Reject mismatched Origin on WebSocket upgrade before hijacking.
	wsReq, _ := http.NewRequest(http.MethodGet, srv.URL()+"/ws/studio/stream?ticket=abc", nil)
	wsReq.Header.Set("Origin", "http://127.0.0.1:12345")
	wsReq.Header.Set("Upgrade", "websocket")
	wsReq.Header.Set("Connection", "Upgrade")
	wsResp, err := client.Do(wsReq)
	if err != nil {
		t.Fatalf("WS origin test failed: %v", err)
	}
	wsBody, _ := io.ReadAll(wsResp.Body)
	wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusForbidden || !strings.Contains(string(wsBody), ErrCodeOriginMismatch) {
		t.Fatalf("expected 403 %s on bad WS Origin, got %d body=%s", ErrCodeOriginMismatch, wsResp.StatusCode, string(wsBody))
	}
}

func TestLaunchTokenCookieAndSingleUseWSTicket(t *testing.T) {
	srv := startTestStudioServer(t, Config{})

	// Invalid launch token rejected cleanly.
	hc := newTestHTTPClient()
	reqBadTok, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/auth/session", strings.NewReader(`{"token":"bad-token"}`))
	reqBadTok.Header.Set("Origin", srv.URL())
	respBadTok, err := hc.Do(reqBadTok)
	if err != nil {
		t.Fatalf("POST /api/v1/auth/session: %v", err)
	}
	respBadTok.Body.Close()
	if respBadTok.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad launch token, got %d", respBadTok.StatusCode)
	}

	// Unauthenticated API & ticket calls rejected.
	reqNoCookie, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/auth/ws-ticket", nil)
	reqNoCookie.Header.Set("Origin", srv.URL())
	respNoCookie, _ := hc.Do(reqNoCookie)
	respNoCookie.Body.Close()
	if respNoCookie.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session cookie, got %d", respNoCookie.StatusCode)
	}

	// Valid bootstrap sets HttpOnly; SameSite=Strict cookie.
	respBoot, err := hc.Get(srv.BootstrapURL())
	if err != nil {
		t.Fatalf("GET bootstrap: %v", err)
	}
	respBoot.Body.Close()
	var sessionCookie *http.Cookie
	for _, c := range respBoot.Cookies() {
		if c.Name == sessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected HttpOnly SameSite=Strict session cookie, got %+v", sessionCookie)
	}

	// Exchange cookie for single-use WS ticket.
	reqTicket, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/auth/ws-ticket", nil)
	reqTicket.Header.Set("Origin", srv.URL())
	reqTicket.AddCookie(sessionCookie)
	respTicket, err := hc.Do(reqTicket)
	if err != nil {
		t.Fatalf("issue ws ticket: %v", err)
	}
	var ticketPayload struct {
		Ticket string `json:"ticket"`
		WSURL  string `json:"wsUrl"`
	}
	_ = json.NewDecoder(respTicket.Body).Decode(&ticketPayload)
	respTicket.Body.Close()
	if respTicket.StatusCode != http.StatusOK || ticketPayload.Ticket == "" {
		t.Fatalf("expected 200 with non-empty ticket, got %d payload=%+v", respTicket.StatusCode, ticketPayload)
	}

	// First WS connection with valid cookie + Origin + single-use ticket succeeds.
	wsClient, err := dialWebSocketWithCookie(context.Background(), ticketPayload.WSURL, srv.URL(), sessionCookie)
	if err != nil {
		t.Fatalf("first dialWebSocketWithCookie failed: %v", err)
	}
	wsClient.Close()

	// Replay attack reusing the same ticket MUST be rejected with 403 ASY-STUDIO-TICKET.
	_, errReplay := dialWebSocketWithCookie(context.Background(), ticketPayload.WSURL, srv.URL(), sessionCookie)
	if errReplay == nil || !strings.Contains(errReplay.Error(), "403") {
		t.Fatalf("expected 403 rejection on ticket replay, got err=%v", errReplay)
	}
}

func TestWSProxyPacingAckRelayAndSnapshotTap(t *testing.T) {
	// Mock upstream agent-browser WebSocket server receiving client acks and sending frames.
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upLn.Close()

	var (
		upMu          sync.Mutex
		upstreamMsgs  []string
		upstreamDone  = make(chan struct{})
		expectedAcks  = 3
	)
	upSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgradeWebSocket(w, r)
			if err != nil {
				return
			}
			defer conn.Close()
			for i := 1; i <= 3; i++ {
				_ = sendWSJSON(conn, map[string]any{"type": "frame", "seq": i, "data": "jpeg-base64"})
			}
			for {
				op, payload, rErr := conn.ReadMessage()
				if rErr != nil {
					return
				}
				if op == wsOpText {
					upMu.Lock()
					upstreamMsgs = append(upstreamMsgs, string(payload))
					cnt := 0
					for _, m := range upstreamMsgs {
						if strings.Contains(m, `"ack"`) {
							cnt++
						}
					}
					upMu.Unlock()
					if cnt >= expectedAcks {
						select {
						case <-upstreamDone:
						default:
							close(upstreamDone)
						}
					}
				}
			}
		}),
	}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Shutdown(context.Background())

	snapProv := &stubSnapshotProvider{
		nodes: []AXNode{
			{
				Ref:      "@e2",
				Role:     "textbox",
				Name:     "Password",
				TestID:   "login-password",
				Label:    "Password",
				IsSecret: true,
				X:        40, Y: 100, Width: 220, Height: 36,
			},
			{
				Ref:    "@e4",
				Role:   "button",
				Name:   "Apply Discount",
				TestID: "apply-promo-btn",
				Hint:   "id:promo-apply-btn",
				X:      100, Y: 200, Width: 140, Height: 40,
			},
		},
	}

	srv := startTestStudioServer(t, Config{
		UpstreamWSURL:    "ws://" + upLn.Addr().String() + "/stream",
		SnapshotProvider: snapProv,
	})

	hc := newTestHTTPClient()
	respBoot, bootErr := hc.Get(srv.BootstrapURL())
	if bootErr != nil {
		t.Fatalf("GET bootstrap: %v", bootErr)
	}
	var sessionCookie *http.Cookie
	for _, c := range respBoot.Cookies() {
		if c.Name == sessionCookieName {
			sessionCookie = c
		}
	}
	respBoot.Body.Close()

	reqTicket, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/auth/ws-ticket", nil)
	reqTicket.Header.Set("Origin", srv.URL())
	reqTicket.AddCookie(sessionCookie)
	respTicket, _ := hc.Do(reqTicket)
	var tp struct {
		WSURL string `json:"wsUrl"`
	}
	_ = json.NewDecoder(respTicket.Body).Decode(&tp)
	respTicket.Body.Close()

	wsClient, err := dialWebSocketWithCookie(context.Background(), tp.WSURL, srv.URL(), sessionCookie)
	if err != nil {
		t.Fatalf("dial proxy WS: %v", err)
	}
	defer wsClient.Close()

	// Receive 3 frames from upstream & respond with 1:1 pacing acks measuring RTT (NFR-002 <= 150ms).
	start := time.Now()
	for i := 1; i <= 3; i++ {
		_, payload, rErr := wsClient.ReadMessage()
		if rErr != nil {
			t.Fatalf("read frame %d: %v", i, rErr)
		}
		if !strings.Contains(string(payload), fmt.Sprintf(`"seq":%d`, i)) {
			t.Fatalf("unexpected frame %d payload: %s", i, string(payload))
		}
		if err := sendWSJSON(wsClient, map[string]any{"type": "ack", "pacing": "ack", "seq": i}); err != nil {
			t.Fatalf("send ack %d: %v", i, err)
		}
	}
	select {
	case <-upstreamDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream ack relay")
	}
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Fatalf("expected 3 local pacing:ack roundtrips <= 150ms, took %s", elapsed)
	}
	if srv.AcksRelayed() != 3 {
		t.Fatalf("expected AcksRelayed == 3, got %d", srv.AcksRelayed())
	}

	// Send pointer click (coordinates inside @e4) + password fill over WS and check out-of-band recorded steps.
	if err := sendWSJSON(wsClient, map[string]any{"type": "click", "x": 150, "y": 220}); err != nil {
		t.Fatalf("send click: %v", err)
	}
	if err := sendWSJSON(wsClient, map[string]any{"type": "fill", "x": 100, "y": 115, "text": "super-secret-value"}); err != nil {
		t.Fatalf("send fill: %v", err)
	}

	var stepsReceived []spec.Step
	for len(stepsReceived) < 2 {
		_, msg, rErr := wsClient.ReadMessage()
		if rErr != nil {
			t.Fatalf("read recorded_step: %v", rErr)
		}
		var env struct {
			Type string    `json:"type"`
			Step spec.Step `json:"step"`
		}
		if json.Unmarshal(msg, &env) == nil && env.Type == "recorded_step" {
			stepsReceived = append(stepsReceived, env.Step)
		}
	}

	clickStep := stepsReceived[0]
	if clickStep.Target == nil || clickStep.Target.Primary.By != "testid" || clickStep.Target.Primary.Value != "apply-promo-btn" {
		t.Fatalf("expected durable testid primary locator, got %+v", clickStep.Target)
	}
	stepJSON, _ := json.Marshal(stepsReceived)
	if strings.Contains(string(stepJSON), "@e4") || strings.Contains(string(stepJSON), "@e2") {
		t.Fatalf("compiled steps must never emit ephemeral @eN refs: %s", string(stepJSON))
	}
	fillStep := stepsReceived[1]
	if fillStep.Input == nil || !fillStep.Input.IsSecret || fillStep.Input.Value != "" || strings.Contains(string(stepJSON), "super-secret-value") {
		t.Fatalf("expected masked secret input for password field, got %+v", fillStep.Input)
	}

	// Verify REST GET /api/v1/recorder/steps returns both recorded steps.
	reqRec, _ := http.NewRequest(http.MethodGet, srv.URL()+"/api/v1/recorder/steps", nil)
	reqRec.AddCookie(sessionCookie)
	respRec, err := hc.Do(reqRec)
	if err != nil {
		t.Fatalf("GET recorder steps: %v", err)
	}
	var recBody struct {
		Recording bool        `json:"recording"`
		Steps     []spec.Step `json:"steps"`
	}
	_ = json.NewDecoder(respRec.Body).Decode(&recBody)
	respRec.Body.Close()
	if len(recBody.Steps) != 2 {
		t.Fatalf("expected 2 recorded steps via REST, got %d", len(recBody.Steps))
	}
}

func TestStudioRESTRunsTriageAndApprovalGate(t *testing.T) {
	workDir := t.TempDir()
	specPath := filepath.Join(workDir, "tests", "promo.assay.json")
	if err := os.MkdirAll(filepath.Dir(specPath), 0o755); err != nil {
		t.Fatalf("mkdir tests: %v", err)
	}
	exact := true
	origSpec := spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "tst_studio_01",
		Title:     "Studio approval test",
		Driver:    "web",
		Steps: []spec.Step{
			{
				ID:           "step_1",
				Order:        1,
				Intent:       "Open cart",
				DriverTarget: "web",
				Action:       "open",
				Input:        &spec.StepInput{URL: "http://127.0.0.1/cart"},
				Target: &spec.Target{
					Primary: spec.Locator{By: "role", Role: "button", Name: "Apply", Exact: &exact},
				},
				Assertions: []spec.Assertion{
					{ID: "a1", Mode: "hard", Kind: "text_equals", Expected: "$19.20"},
				},
			},
		},
	}
	rawSpec, _ := json.MarshalIndent(origSpec, "", "  ")
	rawSpec = append(rawSpec, '\n')
	_ = os.WriteFile(specPath, rawSpec, 0o600)

	evDir := filepath.Join(workDir, ".assay", "evidence")
	bundleDir := filepath.Join(evDir, "run_studio_1", "tst_studio_01")
	_ = os.MkdirAll(filepath.Join(bundleDir, "steps", "step_1"), 0o755)
	_ = os.WriteFile(filepath.Join(bundleDir, "steps", "step_1", "snapshot-after.txt"), []byte(`- button "Apply Discount" [ref=e4]`), 0o600)
	_ = os.WriteFile(filepath.Join(bundleDir, "steps", "step_1", "snapshot-diff.txt"), []byte("+ - button \"Apply Discount\" [ref=e4]"), 0o600)
	manifestPath := filepath.Join(bundleDir, "evidence.manifest.json")
	_ = evidence.SaveManifest(manifestPath, &evidence.Manifest{
		SchemaVersion: evidence.SchemaVersionV1,
		RunID:         "run_studio_1",
		TestID:        "tst_studio_01",
		StepOffsets:   []evidence.StepOffset{{StepID: "step_1", SnapshotDiffPath: "steps/step_1/snapshot-diff.txt"}},
	})

	// Mock ROLE-06 claiming LOCATOR_UPDATE while secretly changing assertion expected value.
	healRouter := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RoleSelfHealer: {
				&mockCLIProvider{
					name: "openai",
					content: `{
						"patchType": "LOCATOR_UPDATE",
						"requiresLeadApproval": false,
						"stepId": "step_1",
						"jsonPatchOps": [{"op":"replace","path":"/steps/0/assertions/0/expected","value":"$24.00"}],
						"rationale": "Updated total expectation",
						"citedRef": "@e4"
					}`,
				},
			},
		},
	})

	var runCount int
	srv := startTestStudioServer(t, Config{
		WorkDir:     workDir,
		EvidenceDir: evDir,
		HealRouter:  healRouter,
		RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
			return &stubStudioRunner{
				fn: func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
					runCount++
					if cfg.SkipSoft && sp.Steps[0].Assertions[0].Expected == "$24.00" {
						return runner.RunResult{
							RunID:      "run_dry_ok",
							TestID:     sp.ID,
							FinalState: runner.StatePassRecord,
							Passed:     true,
							LLMCalls:   0,
						}, nil
					}
					return runner.RunResult{
						RunID:                "run_studio_1",
						TestID:               sp.ID,
						FinalState:           runner.StateFailRecord,
						Passed:               false,
						ErrorCode:            "ASY-RUN-LOCATOR",
						Error:                "all locators exhausted",
						EvidenceManifestPath: manifestPath,
						Steps:                []runner.StepResult{{StepID: "step_1", Passed: false, ErrorCode: "ASY-RUN-LOCATOR"}},
					}, nil
				},
			}, nil
		},
	})

	client := newAuthenticatedClient(t, srv)

	// 1. Trigger POST /api/v1/runs with triage + healDraft.
	runReqBody := `{"specPath":"tests/promo.assay.json","triage":true,"healDraft":true}`
	reqRun, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/runs", strings.NewReader(runReqBody))
	reqRun.Header.Set("Origin", srv.URL())
	respRun, err := client.Do(reqRun)
	if err != nil {
		t.Fatalf("POST /api/v1/runs: %v", err)
	}
	var runRec RunRecord
	_ = json.NewDecoder(respRun.Body).Decode(&runRec)
	respRun.Body.Close()
	if respRun.StatusCode != http.StatusOK || runRec.ApprovalID == "" {
		t.Fatalf("expected 200 RunRecord with ApprovalID, got status=%d rec=%+v", respRun.StatusCode, runRec)
	}

	// Verify GET /api/v1/runs/:id, GET /api/v1/runs/:id/triage, and evidence path traversal protection.
	respGet, _ := client.Get(srv.URL() + "/api/v1/runs/" + runRec.RunID)
	respGet.Body.Close()
	if respGet.StatusCode != http.StatusOK {
		t.Fatalf("GET run status=%d", respGet.StatusCode)
	}
	respTri, _ := client.Get(srv.URL() + "/api/v1/runs/" + runRec.RunID + "/triage")
	respTri.Body.Close()
	if respTri.StatusCode != http.StatusOK {
		t.Fatalf("GET triage status=%d", respTri.StatusCode)
	}
	respTrav, _ := client.Get(srv.URL() + "/api/v1/runs/" + runRec.RunID + "/evidence/../../../etc/passwd")
	respTrav.Body.Close()
	if respTrav.StatusCode != http.StatusForbidden && respTrav.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 403/400 on evidence path traversal, got %d", respTrav.StatusCode)
	}

	// 2. Analyst attempts to approve spoofed EXPECTATION_CHANGE -> 403 ASY-AUTH-LEAD_REQ.
	decideURL := srv.URL() + "/api/v1/approvals/" + runRec.ApprovalID + "/decide"
	reqAnalyst, _ := http.NewRequest(http.MethodPost, decideURL, strings.NewReader(`{"decision":"APPROVE","role":"analyst"}`))
	reqAnalyst.Header.Set("Origin", srv.URL())
	respAnalyst, err := client.Do(reqAnalyst)
	if err != nil {
		t.Fatalf("POST decide analyst: %v", err)
	}
	analystRaw, _ := io.ReadAll(respAnalyst.Body)
	respAnalyst.Body.Close()
	if respAnalyst.StatusCode != http.StatusForbidden || !strings.Contains(string(analystRaw), heal.ErrCodeLeadRequired) {
		t.Fatalf("expected 403 %s for analyst, got %d body=%s", heal.ErrCodeLeadRequired, respAnalyst.StatusCode, string(analystRaw))
	}

	// 3. Lead approves -> mandatory $0-LLM Dry-Run passes & writes updated spec atomically.
	reqLead, _ := http.NewRequest(http.MethodPost, decideURL, strings.NewReader(`{"decision":"APPROVE","role":"lead","comment":"approved total"}`))
	reqLead.Header.Set("Origin", srv.URL())
	respLead, err := client.Do(reqLead)
	if err != nil {
		t.Fatalf("POST decide lead: %v", err)
	}
	leadRaw, _ := io.ReadAll(respLead.Body)
	respLead.Body.Close()
	if respLead.StatusCode != http.StatusOK || !strings.Contains(string(leadRaw), `"applied":true`) {
		t.Fatalf("expected 200 applied=true for Lead, got %d body=%s", respLead.StatusCode, string(leadRaw))
	}

	updated, loadErr := spec.LoadFile(specPath)
	if loadErr != nil || updated.Steps[0].Assertions[0].Expected != "$24.00" {
		t.Fatalf("expected updated expected=$24.00 on disk, got %+v (err=%v)", updated, loadErr)
	}

	// 4. Verify REJECT and GET/PUT /api/v1/specs.
	reqReject, _ := http.NewRequest(http.MethodPost, decideURL, strings.NewReader(`{"decision":"REJECT","role":"lead","comment":"revert test"}`))
	reqReject.Header.Set("Origin", srv.URL())
	respReject, _ := client.Do(reqReject)
	respReject.Body.Close()
	if respReject.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on REJECT, got %d", respReject.StatusCode)
	}

	respSpecs, _ := client.Get(srv.URL() + "/api/v1/specs")
	specsRaw, _ := io.ReadAll(respSpecs.Body)
	respSpecs.Body.Close()
	if respSpecs.StatusCode != http.StatusOK || !strings.Contains(string(specsRaw), "tests/promo.assay.json") {
		t.Fatalf("unexpected GET /api/v1/specs: %d %s", respSpecs.StatusCode, string(specsRaw))
	}
	reqPutBad, _ := http.NewRequest(http.MethodPut, srv.URL()+"/api/v1/specs", bytes.NewBufferString(`{"path":"../../outside.assay.json","content":"{}"}`))
	reqPutBad.Header.Set("Origin", srv.URL())
	respPutBad, _ := client.Do(reqPutBad)
	respPutBad.Body.Close()
	if respPutBad.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on workspace escape PUT /api/v1/specs, got %d", respPutBad.StatusCode)
	}
}

// dialWebSocketWithCookie mirrors dialWebSocket while forwarding an HttpOnly session cookie for tests.
func dialWebSocketWithCookie(ctx context.Context, rawURL, origin string, cookie *http.Cookie) (*wsConn, error) {
	u, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	addr := u.URL.Host
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	var rawReq strings.Builder
	fmt.Fprintf(&rawReq, "GET %s HTTP/1.1\r\n", u.URL.RequestURI())
	fmt.Fprintf(&rawReq, "Host: %s\r\n", addr)
	rawReq.WriteString("Upgrade: websocket\r\n")
	rawReq.WriteString("Connection: Upgrade\r\n")
	rawReq.WriteString("Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n")
	rawReq.WriteString("Sec-WebSocket-Version: 13\r\n")
	if origin != "" {
		fmt.Fprintf(&rawReq, "Origin: %s\r\n", origin)
	}
	if cookie != nil {
		fmt.Fprintf(&rawReq, "Cookie: %s=%s\r\n", cookie.Name, cookie.Value)
	}
	rawReq.WriteString("\r\n")
	if _, err := io.WriteString(conn, rawReq.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("ws upgrade failed: %s", resp.Status)
	}
	return newWSConn(conn, br, true), nil
}

func TestSnapshotTapAndAuthUnit(t *testing.T) {
	// Verify authStore 256-bit token + single-use WS ticket guarantees without sockets.
	auth, err := newAuthStore()
	if err != nil {
		t.Fatalf("newAuthStore: %v", err)
	}
	if len(auth.LaunchToken()) != 64 || !auth.VerifyLaunchToken(auth.LaunchToken()) || auth.VerifyLaunchToken("wrong") {
		t.Fatalf("unexpected LaunchToken verification behavior")
	}
	sid, err := auth.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	ticket, err := auth.IssueWSTicket(sid)
	if err != nil {
		t.Fatalf("IssueWSTicket: %v", err)
	}
	if !auth.ConsumeWSTicket(ticket, sid) {
		t.Fatal("expected first ticket consumption to succeed")
	}
	if auth.ConsumeWSTicket(ticket, sid) {
		t.Fatal("expected second ticket consumption to fail")
	}

	// Verify smallest-area bounding box hit testing + durable Target chain + secret masking.
	tap := NewSnapshotTap(&stubSnapshotProvider{
		nodes: []AXNode{
			{Ref: "@e1", Role: "region", Name: "Card", X: 0, Y: 0, Width: 500, Height: 400, CSS: ".card"},
			{Ref: "@e2", Role: "button", Name: "Submit Order", TestID: "submit-btn", Label: "Submit Order", X: 20, Y: 20, Width: 120, Height: 40},
			{Ref: "@e3", Role: "textbox", Name: "API Token", Placeholder: "Enter token", IsSecret: true, X: 20, Y: 80, Width: 200, Height: 32},
		},
	})

	st1, ok, err := tap.Correlate(context.Background(), InputEvent{Kind: "click", X: 50, Y: 35})
	if err != nil || !ok || st1.Target == nil || st1.Target.Primary.By != "testid" || st1.Target.Primary.Value != "submit-btn" {
		t.Fatalf("expected click to match smallest overlapping box @e2 testid, got st=%+v ok=%v err=%v", st1, ok, err)
	}
	if len(st1.Target.Fallbacks) < 2 || st1.Target.Fallbacks[0].By != "role" {
		t.Fatalf("expected role fallback locator, got %+v", st1.Target.Fallbacks)
	}

	st2, ok, err := tap.Correlate(context.Background(), InputEvent{Kind: "fill", X: 40, Y: 95, Text: "tok_live_secret"})
	if err != nil || !ok || st2.Input == nil || !st2.Input.IsSecret || st2.Input.Value != "" {
		t.Fatalf("expected masked secret input, got st=%+v ok=%v err=%v", st2, ok, err)
	}
}

func TestStudioGenerateEndpointSecurityAndWorkflow(t *testing.T) {
	workDir := t.TempDir()
	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RolePlanner: {&mockCLIProvider{
				name:    "studio-planner",
				content: `{"outlines":[{"title":"Apply 20% promo","acRefs":["AC-1"],"steps":[{"intent":"Click Apply","action":"click","targetHint":"Apply"}]}]}`,
			}},
			model.RoleActor: {&mockCLIProvider{
				name:    "studio-actor",
				content: `{"command":"click","primaryLocator":{"by":"ref","value":"@e4"},"fallbackLocators":[],"confidence":0.95,"requiresHeaded":false}`,
			}},
		},
	})

	srv := startTestStudioServer(t, Config{
		WorkDir:        workDir,
		BaseURL:        "http://127.0.0.1:4173",
		GenerateRouter: router,
		SnapshotProvider: &stubSnapshotProvider{
			nodes: []AXNode{
				{Ref: "@e4", Role: "button", Name: "Apply", TestID: "promo-apply-btn"},
			},
		},
	})

	// 1. Reject unauthenticated request.
	unauthClient := newTestHTTPClient()
	unauthReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/generate", strings.NewReader(`{"acText":"AC-1: Apply"}`))
	unauthReq.Header.Set("Origin", srv.URL())
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthResp, err := unauthClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauthenticated POST failed: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session cookie, got %d", unauthResp.StatusCode)
	}

	client := newAuthenticatedClient(t, srv)

	// 2. Empty input returns 400 ASY-VAL-001.
	emptyReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/generate", strings.NewReader(`{}`))
	emptyReq.Header.Set("Origin", srv.URL())
	emptyReq.Header.Set("Content-Type", "application/json")
	emptyResp, err := client.Do(emptyReq)
	if err != nil {
		t.Fatalf("empty POST failed: %v", err)
	}
	emptyBytes, _ := io.ReadAll(emptyResp.Body)
	_ = emptyResp.Body.Close()
	if emptyResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(emptyBytes), "ASY-VAL-001") {
		t.Fatalf("expected 400 ASY-VAL-001, got status=%d body=%s", emptyResp.StatusCode, string(emptyBytes))
	}

	// 3. Reject path traversal on savePath (403 ASY-STUDIO-PATH).
	travReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/generate", strings.NewReader(`{"acText":"AC-1: Apply promo","savePath":"../escape.assay.json"}`))
	travReq.Header.Set("Origin", srv.URL())
	travReq.Header.Set("Content-Type", "application/json")
	travResp, err := client.Do(travReq)
	if err != nil {
		t.Fatalf("traversal POST failed: %v", err)
	}
	_ = travResp.Body.Close()
	if travResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for escaping savePath, got %d", travResp.StatusCode)
	}

	// 4. Stage 1 DraftOnly returns outlines without writing files.
	draftReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/generate", strings.NewReader(`{"acText":"AC-1: Apply 20% promo","draftOnly":true}`))
	draftReq.Header.Set("Origin", srv.URL())
	draftReq.Header.Set("Content-Type", "application/json")
	draftResp, err := client.Do(draftReq)
	if err != nil {
		t.Fatalf("draft POST failed: %v", err)
	}
	draftBytes, _ := io.ReadAll(draftResp.Body)
	_ = draftResp.Body.Close()
	if draftResp.StatusCode != http.StatusOK || !strings.Contains(string(draftBytes), `"plannerSource":"role-01"`) {
		t.Fatalf("expected 200 ROLE-01 draft, got status=%d body=%s", draftResp.StatusCode, string(draftBytes))
	}

	// 5. Stage 2 Compile + savePath resolves @e4 via SnapshotProvider and writes valid JSON inside workDir.
	compReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/generate", strings.NewReader(`{"acText":"AC-1: Apply 20% promo","savePath":"tests/promo.assay.json"}`))
	compReq.Header.Set("Origin", srv.URL())
	compReq.Header.Set("Content-Type", "application/json")
	compResp, err := client.Do(compReq)
	if err != nil {
		t.Fatalf("compile POST failed: %v", err)
	}
	compBytes, _ := io.ReadAll(compResp.Body)
	_ = compResp.Body.Close()
	if compResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 compile, got status=%d body=%s", compResp.StatusCode, string(compBytes))
	}
	if !strings.Contains(string(compBytes), `"saved":true`) || !strings.Contains(string(compBytes), "promo-apply-btn") {
		t.Fatalf("expected saved spec with durable testid locator, got %s", string(compBytes))
	}
	if strings.Contains(string(compBytes), `@e4`) {
		t.Fatalf("compiled API payload leaked raw @e4 locator: %s", string(compBytes))
	}
	savedDisk, err := os.ReadFile(filepath.Join(workDir, "tests", "promo.assay.json"))
	if err != nil {
		t.Fatalf("expected saved spec on disk: %v", err)
	}
	if !strings.Contains(string(savedDisk), `"promo-apply-btn"`) {
		t.Fatalf("expected saved disk spec to contain durable locator, got %s", string(savedDisk))
	}
}

func TestStudioCoverageEndpointAuthAndMatrix(t *testing.T) {
	workDir := t.TempDir()
	acPath := filepath.Join(workDir, "stories.json")
	if err := os.WriteFile(acPath, []byte(`{"id":"PAY-142","acceptanceCriteria":["AC-1: Promo works","AC-2: Missing test"]}`), 0o600); err != nil {
		t.Fatalf("write stories.json: %v", err)
	}
	specDir := filepath.Join(workDir, "tests")
	_ = os.MkdirAll(specDir, 0o755)
	_ = os.WriteFile(filepath.Join(specDir, "promo.assay.json"), []byte(`{
  "schemaVersion": "assay.test.v1",
  "id": "tst_promo",
  "title": "Promo test",
  "driver": "web",
  "metadata": { "acRefs": ["PAY-142#AC-1"] },
  "steps": [{"id":"s1","order":1,"intent":"Open","driverTarget":"web","action":"open","assertions":[{"id":"a1","mode":"hard","kind":"visible","acClauseId":"PAY-142#AC-1"}]}]
}`), 0o600)

	srv := startTestStudioServer(t, Config{
		WorkDir:       workDir,
		DefaultACFile: "stories.json",
	})
	srv.RegisterRun(&RunRecord{
		RunID:         "run_cov_1",
		TestID:        "tst_promo",
		RecordedAtUTC: time.Now().UTC().Format(time.RFC3339),
		Result:        runner.RunResult{RunID: "run_cov_1", TestID: "tst_promo", Passed: true},
	})

	// 1. Unauthenticated request is rejected with 401.
	unauthResp, err := newTestHTTPClient().Get(srv.URL() + "/api/v1/coverage")
	if err != nil {
		t.Fatalf("unauth GET /api/v1/coverage failed: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session cookie, got %d", unauthResp.StatusCode)
	}

	client := newAuthenticatedClient(t, srv)

	// 2. Reject escaping acFile path traversal with 403 ASY-STUDIO-PATH.
	travResp, err := client.Get(srv.URL() + "/api/v1/coverage?acFile=../secret.json")
	if err != nil {
		t.Fatalf("traversal GET failed: %v", err)
	}
	_ = travResp.Body.Close()
	if travResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for escaping acFile, got %d", travResp.StatusCode)
	}

	// 3. Authenticated request returns coverage matrix correlated with latest runs.
	okResp, err := client.Get(srv.URL() + "/api/v1/coverage")
	if err != nil {
		t.Fatalf("GET /api/v1/coverage failed: %v", err)
	}
	body, _ := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 coverage response, got %d (%s)", okResp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), `"coveredPassing":1`) || !strings.Contains(string(body), `"uncovered":1`) {
		t.Fatalf("expected 1 coveredPassing and 1 uncovered, got %s", string(body))
	}
}

func TestStudioRunsForwardSpecDriverToRunnerFactory(t *testing.T) {
	workDir := t.TempDir()
	specDir := filepath.Join(workDir, "tests")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatalf("mkdir tests: %v", err)
	}
	if err := os.WriteFile(filepath.Join(specDir, "desktop.assay.json"), []byte(`{
  "schemaVersion": "assay.test.v1",
  "id": "tst_studio_desk",
  "title": "Desktop smoke",
  "driver": "desktop",
  "steps": [{"id":"s1","order":1,"intent":"Launch","driverTarget":"desktop","action":"launch","input":{"app":"SampleApp"}}]
}`), 0o600); err != nil {
		t.Fatalf("write desktop spec: %v", err)
	}

	var seenDriver string
	srv := startTestStudioServer(t, Config{
		WorkDir: workDir,
		RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
			seenDriver = cfg.Driver
			return &stubStudioRunner{
				fn: func(_ context.Context, _ *spec.TestSpec) (runner.RunResult, error) {
					return runner.RunResult{
						RunID:      "run_studio_desk_1",
						TestID:     "tst_studio_desk",
						FinalState: runner.StatePassRecord,
						Passed:     true,
						StepsTotal: 1,
					}, nil
				},
			}, nil
		},
	})

	client := newAuthenticatedClient(t, srv)
	req, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/runs", strings.NewReader(`{"specPath":"tests/desktop.assay.json"}`))
	req.Header.Set("Origin", srv.URL())
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/runs failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
	if seenDriver != "desktop" {
		t.Fatalf("expected RunnerFactory to receive Driver=%q, got %q", "desktop", seenDriver)
	}
}

type spyStudioModelProvider struct {
	name     string
	requests []model.RoleRequest
	content  string
}

func (p *spyStudioModelProvider) Name() string { return p.name }

func (p *spyStudioModelProvider) CompleteJSON(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	p.requests = append(p.requests, req)
	return model.ProviderResponse{
		Provider: p.name,
		Model:    "vision-studio",
		Content:  p.content,
	}, nil
}

func TestStudioGenerateMultimodalImagesAndValidation(t *testing.T) {
	workDir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 50, G: 100, B: 150, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngB64 := base64.StdEncoding.EncodeToString(pngBuf.Bytes())

	mockupsDir := filepath.Join(workDir, "mockups")
	if err := os.MkdirAll(mockupsDir, 0o755); err != nil {
		t.Fatalf("mkdir mockups: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mockupsDir, "figma.png"), pngBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write figma mockup: %v", err)
	}

	planner := &spyStudioModelProvider{
		name:    "studio-vision",
		content: `{"outlines":[{"title":"Figma Check","acRefs":["AC-1"],"steps":[{"intent":"Click Save","action":"click","targetHint":"Save"}]}]}`,
	}
	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{model.RolePlanner: {planner}},
	})
	srv := startTestStudioServer(t, Config{
		WorkDir:        workDir,
		GenerateRouter: router,
	})
	client := newAuthenticatedClient(t, srv)

	// 1. Inline base64 PNG + workspace imagePaths both forward cleanly to ROLE-01.
	payload := fmt.Sprintf(`{"acText":"AC-1: Check Figma","draftOnly":true,"images":[{"label":"inline.png","mediaType":"image/png","data":%q}],"imagePaths":["mockups/figma.png"]}`, pngB64)
	req, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/generate", strings.NewReader(payload))
	req.Header.Set("Origin", srv.URL())
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/generate multimodal failed: %v", err)
	}
	respBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", resp.StatusCode, string(respBytes))
	}
	if len(planner.requests) != 1 || len(planner.requests[0].Images) != 2 {
		t.Fatalf("expected ROLE-01 to receive 2 images, got %+v", planner.requests)
	}

	// 2. Reject invalid image payload with HTTP 400 + ASY-IMG-INVALID.
	badReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/generate", strings.NewReader(`{"acText":"AC-1: x","images":[{"label":"bad.png","mediaType":"image/png","data":"aGVsbG8="}]}`))
	badReq.Header.Set("Origin", srv.URL())
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := client.Do(badReq)
	if err != nil {
		t.Fatalf("bad image POST failed: %v", err)
	}
	badBytes, _ := io.ReadAll(badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(badBytes), "ASY-IMG-INVALID") {
		t.Fatalf("expected 400 ASY-IMG-INVALID, got status=%d body=%s", badResp.StatusCode, string(badBytes))
	}

	// 3. Reject escaping imagePaths traversal with 403 ASY-STUDIO-PATH.
	travReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/generate", strings.NewReader(`{"acText":"AC-1: x","imagePaths":["../outside.png"]}`))
	travReq.Header.Set("Origin", srv.URL())
	travReq.Header.Set("Content-Type", "application/json")
	travResp, err := client.Do(travReq)
	if err != nil {
		t.Fatalf("traversal imagePaths POST failed: %v", err)
	}
	_ = travResp.Body.Close()
	if travResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for escaping imagePaths, got %d", travResp.StatusCode)
	}
}

type stubStudioExploreDriver struct {
	currentURL string
	snapshots  map[string]string
}

func (d *stubStudioExploreDriver) ConfigureSession(driver.SessionConfig)          {}
func (d *stubStudioExploreDriver) OpenSession(context.Context, string) error      { return nil }
func (d *stubStudioExploreDriver) CloseSession(context.Context, string) error     { return nil }
func (d *stubStudioExploreDriver) CurrentURL(context.Context) (string, error)     { return d.currentURL, nil }
func (d *stubStudioExploreDriver) CompactSnapshot(context.Context) (string, error) {
	return d.snapshots[d.currentURL], nil
}
func (d *stubStudioExploreDriver) ExecuteStep(_ context.Context, st spec.Step) (driver.ActionResult, error) {
	if st.Input != nil && st.Input.URL != "" {
		d.currentURL = st.Input.URL
	}
	return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
}

func TestStudioExploreEndpointAuthPolicyAndCandidates(t *testing.T) {
	workDir := t.TempDir()
	srv := startTestStudioServer(t, Config{
		WorkDir: workDir,
		BaseURL: "https://staging.example.com/",
		ExploreDriverFactory: func() (explore.ExploreDriver, error) {
			return &stubStudioExploreDriver{
				snapshots: map[string]string{
					"https://staging.example.com/":         `- link "Checkout" [href=/checkout] [testid=nav-checkout]`,
					"https://staging.example.com/checkout": `- button "Place Order" [testid=place-order]`,
				},
			}, nil
		},
	})

	// 1. Unauthenticated POST /api/v1/explore is rejected with 401.
	unauthReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/explore", strings.NewReader(`{"startUrl":"https://staging.example.com/","allowedDomains":["staging.example.com"]}`))
	unauthReq.Header.Set("Origin", srv.URL())
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthResp, err := newTestHTTPClient().Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth POST /api/v1/explore failed: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", unauthResp.StatusCode)
	}

	client := newAuthenticatedClient(t, srv)

	// 2. Missing allowedDomains returns 400 ASY-DRV-POLICY.
	noDomReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/explore", strings.NewReader(`{"startUrl":"https://staging.example.com/"}`))
	noDomReq.Header.Set("Origin", srv.URL())
	noDomReq.Header.Set("Content-Type", "application/json")
	noDomResp, err := client.Do(noDomReq)
	if err != nil {
		t.Fatalf("missing allowedDomains POST failed: %v", err)
	}
	noDomBody, _ := io.ReadAll(noDomResp.Body)
	_ = noDomResp.Body.Close()
	if noDomResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(noDomBody), driver.ErrCodeDriverPolicy) {
		t.Fatalf("expected 400 %s, got status=%d body=%s", driver.ErrCodeDriverPolicy, noDomResp.StatusCode, string(noDomBody))
	}

	// 3. Escaping outDir returns 403 ASY-STUDIO-PATH.
	travReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/explore", strings.NewReader(`{"startUrl":"https://staging.example.com/","allowedDomains":["staging.example.com"],"outDir":"../escape"}`))
	travReq.Header.Set("Origin", srv.URL())
	travReq.Header.Set("Content-Type", "application/json")
	travResp, err := client.Do(travReq)
	if err != nil {
		t.Fatalf("traversal outDir POST failed: %v", err)
	}
	_ = travResp.Body.Close()
	if travResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on escaping outDir, got %d", travResp.StatusCode)
	}

	// 4. Authenticated bounded explore returns ranked compiled candidates.
	okReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/explore", strings.NewReader(`{"startUrl":"https://staging.example.com/","allowedDomains":["staging.example.com"],"maxSteps":5,"maxDepth":2}`))
	okReq.Header.Set("Origin", srv.URL())
	okReq.Header.Set("Content-Type", "application/json")
	okResp, err := client.Do(okReq)
	if err != nil {
		t.Fatalf("POST /api/v1/explore failed: %v", err)
	}
	okBody, _ := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", okResp.StatusCode, string(okBody))
	}
	var expRes explore.Result
	if err := json.Unmarshal(okBody, &expRes); err != nil {
		t.Fatalf("decode explore response: %v", err)
	}
	if expRes.PolicyName != "production-read-only" || len(expRes.Candidates) != 2 || expRes.Candidates[0].Spec == nil {
		t.Fatalf("unexpected explore result: %+v", expRes)
	}
}

type studioRTFunc func(*http.Request) (*http.Response, error)

func (f studioRTFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestStudioIntegrationsBugFilingAuthAndProviders(t *testing.T) {
	workDir := t.TempDir()
	srv := startTestStudioServer(t, Config{
		WorkDir: workDir,
		BaseURL: "https://staging.example.com",
		TrackerConfig: &integrations.TrackerConfig{
			JiraURL:     "https://jira.example.test",
			JiraToken:   "jira-tok",
			JiraProject: "PAY",
		},
		IntegrationsHTTPClient: &http.Client{
			Transport: studioRTFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusCreated,
					Body:       io.NopCloser(strings.NewReader(`{"id":"201","key":"PAY-888"}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	})

	srv.RegisterRun(&RunRecord{
		RunID:         "run_bug_studio",
		TestID:        "tst_studio_bug",
		SpecFile:      "tests/promo.assay.json",
		BaseURL:       "https://staging.example.com",
		RecordedAtUTC: time.Now().UTC().Format(time.RFC3339),
		Result: runner.RunResult{
			RunID:      "run_bug_studio",
			TestID:     "tst_studio_bug",
			FinalState: runner.StateFailRecord,
			Passed:     false,
			ErrorCode:  "ASY-ASSERT-FAIL",
			Error:      "promo HTTP 500",
			Steps:      []runner.StepResult{{StepID: "s2", Order: 2, Passed: false}},
		},
		Triage: map[string]triage.TriageOutcome{
			"tst_studio_bug": {
				Report: triage.Report{
					Category:            triage.CategoryProductBug,
					Confidence:          0.95,
					Summary:             "Backend HTTP 500 on promo endpoint",
					CitedEvidenceIDs:    []string{"har_req#0"},
					IsExpectationBroken: true,
				},
			},
		},
	})

	// 1. Unauthenticated POST /api/v1/integrations/bugs returns 401.
	unauthReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/integrations/bugs", strings.NewReader(`{"runId":"run_bug_studio","provider":"jira"}`))
	unauthReq.Header.Set("Origin", srv.URL())
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthResp, err := newTestHTTPClient().Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth POST failed: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", unauthResp.StatusCode)
	}

	client := newAuthenticatedClient(t, srv)

	// 2. Unsupported provider returns 400 ASY-INT-CONFIG.
	badReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/integrations/bugs", strings.NewReader(`{"runId":"run_bug_studio","provider":"bugzilla"}`))
	badReq.Header.Set("Origin", srv.URL())
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := client.Do(badReq)
	if err != nil {
		t.Fatalf("bad provider POST failed: %v", err)
	}
	badBody, _ := io.ReadAll(badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(badBody), integrations.ErrCodeConfig) {
		t.Fatalf("expected 400 %s, got status=%d body=%s", integrations.ErrCodeConfig, badResp.StatusCode, string(badBody))
	}

	// 3. Valid Jira filing returns 200 with created PAY-888 key and URL.
	okReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/v1/integrations/bugs", strings.NewReader(`{"runId":"run_bug_studio","provider":"jira"}`))
	okReq.Header.Set("Origin", srv.URL())
	okReq.Header.Set("Content-Type", "application/json")
	okResp, err := client.Do(okReq)
	if err != nil {
		t.Fatalf("POST /api/v1/integrations/bugs failed: %v", err)
	}
	okBody, _ := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", okResp.StatusCode, string(okBody))
	}
	var filed integrations.BugFilingResult
	if err := json.Unmarshal(okBody, &filed); err != nil {
		t.Fatalf("decode BugFilingResult: %v", err)
	}
	if !filed.Created || filed.IssueKey != "PAY-888" || !strings.Contains(filed.IssueURL, "PAY-888") {
		t.Fatalf("unexpected Studio bug filing result: %+v", filed)
	}
}
