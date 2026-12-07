package studio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/assay-qa/assay/internal/cloud"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/explore"
	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/triage"
)

// RunConfig carries per-spec execution parameters passed from Studio to RunnerFactory.
type RunConfig struct {
	Driver      string
	BaseURL     string
	Headed      bool
	Timeout     time.Duration
	SessionID   string
	SpecFile    string
	SkipSoft    bool
	EvidenceDir string
}

// RunnerFactory constructs a deterministic runner for Studio run/dry-run requests.
type RunnerFactory func(cfg RunConfig) (runner.Runner, error)

// Config configures the ADR-011 authenticated loopback Authoring Studio gateway.
type Config struct {
	Port                   int
	WorkDir                string
	EvidenceDir            string
	EnvName                string
	BaseURL                string
	UpstreamWSURL          string
	RunnerFactory          RunnerFactory
	TriageRouter           *model.RoleRouter
	HealRouter             *model.RoleRouter
	GenerateRouter         *model.RoleRouter
	ExploreRouter          *model.RoleRouter
	CoverageRouter         *model.RoleRouter
	GenerateSnapshotSource generate.SnapshotSource
	ExploreDriverFactory   func() (explore.ExploreDriver, error)
	SnapshotProvider       SnapshotProvider
	IntegrationsHTTPClient *http.Client
	TrackerConfig          *integrations.TrackerConfig
	FigmaConfig            *integrations.FigmaConfig
	GitHubPRConfig         *integrations.GitHubPRConfig
	FlakeStorePath     string
	DefaultACFile      string
	StaticFS           iofs.FS
	DefaultSessionRole string
	DefaultTenantID    string
	IdentityManager    *cloud.IdentityManager
	AuditLogger        *cloud.AuditLogger
	AuditSink          cloud.AuditSink
	StrictCompliance   bool
	EscalationQueue    *cloud.LeadEscalationQueue
	EscalationWebhooks cloud.EscalationWebhookConfig
	SignOffService     *cloud.SignOffService
}

// RunRecord stores execution results, manifest metadata, and optional triage results for `/api/v1/runs`.
type RunRecord struct {
	RunID         string                          `json:"runId"`
	SpecFile      string                          `json:"specFile,omitempty"`
	TestID        string                          `json:"testId"`
	BaseURL       string                          `json:"baseUrl,omitempty"`
	BundleDir     string                          `json:"bundleDir,omitempty"`
	Result        runner.RunResult                `json:"result"`
	Manifest      *evidence.Manifest              `json:"manifest,omitempty"`
	Triage        map[string]triage.TriageOutcome `json:"triage,omitempty"`
	ApprovalID    string                          `json:"approvalId,omitempty"`
	RecordedAtUTC string                          `json:"recordedAtUtc"`
}

// ApprovalItem tracks a pending or decided self-heal proposal in `/api/v1/approvals`.
type ApprovalItem struct {
	ID        string         `json:"id"`
	RunID     string         `json:"runId"`
	TestID    string         `json:"testId"`
	BundleDir string         `json:"bundleDir,omitempty"`
	Draft     heal.HealDraft `json:"draft"`
}

// Server hosts the ADR-011 loopback Studio gateway (`/ws/studio/stream` + `/api/v1/*`).
type Server struct {
	cfg         Config
	auth        *authStore
	tap         *SnapshotTap
	acksRelayed atomic.Int64
	audit       *cloud.AuditLogger
	escalation  *cloud.LeadEscalationQueue
	signOff     *cloud.SignOffService

	mu       sync.RWMutex
	ln       net.Listener
	httpSrv  *http.Server
	bound    string
	runs     map[string]*RunRecord
	runOrder []string
	approval map[string]*ApprovalItem
}

// NewServer constructs an ADR-011 Studio Server ready to Start on 127.0.0.1:<Port>.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Port < 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("invalid port %d (must be 0..65535)", cfg.Port)
	}
	if strings.TrimSpace(cfg.WorkDir) == "" {
		cfg.WorkDir = "."
	}
	if strings.TrimSpace(cfg.EvidenceDir) == "" {
		cfg.EvidenceDir = filepath.Join(cfg.WorkDir, ".assay", "evidence")
	}
	if strings.TrimSpace(cfg.FlakeStorePath) == "" {
		cfg.FlakeStorePath = filepath.Join(cfg.WorkDir, ".assay", "flakes.json")
	}
	if strings.TrimSpace(cfg.EnvName) == "" {
		cfg.EnvName = "local"
	}

	auth, err := newAuthStoreWithDefaults(cfg.DefaultSessionRole, cfg.DefaultTenantID)
	if err != nil {
		return nil, fmt.Errorf("init studio auth store: %w", err)
	}
	audit := cfg.AuditLogger
	if audit == nil {
		audit, err = cloud.NewAuditLogger(cfg.AuditSink, cfg.StrictCompliance, nil)
		if err != nil {
			return nil, fmt.Errorf("init studio audit logger: %w", err)
		}
	}
	escalation := cfg.EscalationQueue
	if escalation == nil {
		webhooks := cfg.EscalationWebhooks
		if webhooks.EnvName == "" {
			webhooks.EnvName = cfg.EnvName
		}
		if webhooks.HTTPClient == nil {
			webhooks.HTTPClient = cfg.IntegrationsHTTPClient
		}
		escalation = cloud.NewLeadEscalationQueue(webhooks, nil)
	}
	signOff := cfg.SignOffService
	if signOff == nil {
		signOff, err = cloud.NewSignOffService("", nil, nil)
		if err != nil {
			return nil, fmt.Errorf("init studio signoff service: %w", err)
		}
	}

	s := &Server{
		cfg:        cfg,
		auth:       auth,
		tap:        NewSnapshotTap(cfg.SnapshotProvider),
		audit:      audit,
		escalation: escalation,
		signOff:    signOff,
		runs:       make(map[string]*RunRecord),
		approval:   make(map[string]*ApprovalItem),
	}
	return s, nil
}

// Start binds strictly to 127.0.0.1:<port> and starts serving requests in the background.
func (s *Server) Start() error {
	addr := fmt.Sprintf("127.0.0.1:%d", s.cfg.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.mu.Lock()
	s.ln = ln
	s.httpSrv = srv
	s.bound = ln.Addr().String()
	s.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()
	return nil
}

// Shutdown gracefully stops the HTTP/WS Studio server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.RLock()
	srv := s.httpSrv
	s.mu.RUnlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

// Addr returns the bound `127.0.0.1:<port>` address after Start.
func (s *Server) Addr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bound
}

// URL returns the exact loopback origin (`http://127.0.0.1:<port>`).
func (s *Server) URL() string {
	addr := s.Addr()
	if addr == "" {
		return fmt.Sprintf("http://127.0.0.1:%d", s.cfg.Port)
	}
	return "http://" + addr
}

// BootstrapURL returns the authenticated launch URL containing the 256-bit CSPRNG launch token.
func (s *Server) BootstrapURL() string {
	return s.URL() + "/?token=" + s.auth.LaunchToken()
}

// LaunchToken returns the per-launch 256-bit CSPRNG token.
func (s *Server) LaunchToken() string {
	return s.auth.LaunchToken()
}

// AcksRelayed returns the number of `pacing: ack` WebSocket frames relayed 1:1.
func (s *Server) AcksRelayed() int64 {
	return s.acksRelayed.Load()
}

// RegisterRun adds or updates a RunRecord in Studio's in-memory index (useful for tests & preloaded runs).
func (s *Server) RegisterRun(rec *RunRecord) {
	if rec == nil || rec.RunID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.runs[rec.RunID]; !exists {
		s.runOrder = append(s.runOrder, rec.RunID)
	}
	s.runs[rec.RunID] = rec
}

// RegisterApproval adds or updates an ApprovalItem in Studio's queue.
func (s *Server) RegisterApproval(item *ApprovalItem) {
	if item == nil || item.ID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.approval[item.ID] = item
}

func (s *Server) expectedHost() string {
	addr := s.Addr()
	if addr != "" {
		return addr
	}
	return fmt.Sprintf("127.0.0.1:%d", s.cfg.Port)
}

// Handler builds the root http.Handler enforcing ADR-011 Host, Origin, cookie, and ticket rules.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !validateHost(r, s.expectedHost()) {
			writeJSONError(w, http.StatusForbidden, ErrCodeHostMismatch, "forbidden Host header (loopback 127.0.0.1 required)")
			return
		}

		isMutation := r.Method == http.MethodPost || r.Method == http.MethodPut ||
			r.Method == http.MethodPatch || r.Method == http.MethodDelete

		if r.URL.Path == "/ws/studio/stream" {
			s.handleStreamWS(w, r)
			return
		}

		if isMutation {
			if !validateOrigin(r, s.URL(), true) {
				writeJSONError(w, http.StatusForbidden, ErrCodeOriginMismatch, "forbidden or missing Origin header")
				return
			}
		} else if !validateOrigin(r, s.URL(), false) {
			writeJSONError(w, http.StatusForbidden, ErrCodeOriginMismatch, "forbidden Origin header")
			return
		}

		switch {
		case r.URL.Path == "/api/v1/health" && r.Method == http.MethodGet:
			writeJSONResponse(w, http.StatusOK, map[string]any{
				"ok":          true,
				"addr":        s.Addr(),
				"env":         s.cfg.EnvName,
				"acksRelayed": s.acksRelayed.Load(),
			})
			return

		case r.URL.Path == "/api/v1/auth/session" && r.Method == http.MethodPost:
			s.handleAuthSession(w, r)
			return

		case r.URL.Path == "/api/v1/auth/ws-ticket" && r.Method == http.MethodPost:
			s.handleIssueWSTicket(w, r)
			return

		case strings.HasPrefix(r.URL.Path, "/api/"):
			ident, err := s.authenticateStudioAPI(r)
			if err != nil {
				writeJSONError(w, err.HTTPStatus, err.Code, err.Message)
				return
			}
			s.routeAuthenticatedAPI(w, r, ident)
			return

		default:
			s.handleRootOrStatic(w, r)
			return
		}
	})
}

func (s *Server) authenticateStudioAPI(r *http.Request) (cloud.TenantIdentity, *cloud.CloudError) {
	if authHdr := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(authHdr, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
		if s.cfg.IdentityManager != nil && tok != "" {
			ident, err := s.cfg.IdentityManager.VerifySessionToken(tok, time.Now().UTC())
			if err != nil {
				var ce *cloud.CloudError
				if errors.As(err, &ce) {
					return cloud.TenantIdentity{}, ce
				}
				return cloud.TenantIdentity{}, &cloud.CloudError{Code: ErrCodeUnauthorized, HTTPStatus: http.StatusUnauthorized, Message: err.Error()}
			}
			return ident, nil
		}
		return cloud.TenantIdentity{}, &cloud.CloudError{Code: ErrCodeUnauthorized, HTTPStatus: http.StatusUnauthorized, Message: "Bearer token rejected"}
	}
	_, ident, ok := s.auth.ValidateSessionIdentity(r)
	if !ok {
		return cloud.TenantIdentity{}, &cloud.CloudError{
			Code:       ErrCodeUnauthorized,
			HTTPStatus: http.StatusUnauthorized,
			Message:    "valid Studio session cookie required",
		}
	}
	// If SCIM-backed IdentityManager is configured, verify live directory status on every call.
	if s.cfg.IdentityManager != nil && ident.UserID != "" {
		if u, found := s.cfg.IdentityManager.SCIM().ResolveSubject(ident.TenantID, ident.UserID); found {
			if !u.Active {
				return cloud.TenantIdentity{}, &cloud.CloudError{
					Code:       cloud.ErrCodeRoleDenied,
					HTTPStatus: http.StatusForbidden,
					Message:    "Studio user deprovisioned via SCIM",
				}
			}
			if u.Role != "" {
				ident.Role = u.Role
			}
		}
	}
	return ident, nil
}

func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token        string `json:"token"`
		JWT          string `json:"jwt,omitempty"`
		SAMLResponse string `json:"samlResponse,omitempty"`
		OIDCIDToken  string `json:"oidcIdToken,omitempty"`
		TenantID     string `json:"tenantId,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, ErrCodeUnauthorized, "invalid JSON request body")
		return
	}
	if s.cfg.IdentityManager != nil {
		tid := strings.TrimSpace(body.TenantID)
		if tid == "" {
			tid = s.cfg.DefaultTenantID
		}
		switch {
		case strings.TrimSpace(body.SAMLResponse) != "":
			res, err := s.cfg.IdentityManager.VerifySAMLResponse(tid, body.SAMLResponse, time.Now().UTC())
			if err != nil {
				writeJSONError(w, http.StatusUnauthorized, cloud.ErrCodeSSOInvalid, err.Error())
				return
			}
			sid, sErr := s.auth.CreateSessionWithIdentity(res.Identity)
			if sErr != nil {
				writeJSONError(w, http.StatusInternalServerError, ErrCodeUnauthorized, "create session failed")
				return
			}
			setSessionCookie(w, sid)
			writeJSONResponse(w, http.StatusOK, map[string]any{"authenticated": true, "role": res.Identity.Role, "actor": res.Identity.Actor})
			return
		case strings.TrimSpace(body.OIDCIDToken) != "":
			res, err := s.cfg.IdentityManager.VerifyOIDCIDToken(tid, body.OIDCIDToken, time.Now().UTC())
			if err != nil {
				writeJSONError(w, http.StatusUnauthorized, cloud.ErrCodeSSOInvalid, err.Error())
				return
			}
			sid, sErr := s.auth.CreateSessionWithIdentity(res.Identity)
			if sErr != nil {
				writeJSONError(w, http.StatusInternalServerError, ErrCodeUnauthorized, "create session failed")
				return
			}
			setSessionCookie(w, sid)
			writeJSONResponse(w, http.StatusOK, map[string]any{"authenticated": true, "role": res.Identity.Role, "actor": res.Identity.Actor})
			return
		case strings.TrimSpace(body.JWT) != "":
			ident, err := s.cfg.IdentityManager.VerifySessionToken(body.JWT, time.Now().UTC())
			if err != nil {
				writeJSONError(w, http.StatusUnauthorized, ErrCodeUnauthorized, err.Error())
				return
			}
			sid, sErr := s.auth.CreateSessionWithIdentity(ident)
			if sErr != nil {
				writeJSONError(w, http.StatusInternalServerError, ErrCodeUnauthorized, "create session failed")
				return
			}
			setSessionCookie(w, sid)
			writeJSONResponse(w, http.StatusOK, map[string]any{"authenticated": true, "role": ident.Role, "actor": ident.Actor})
			return
		}
	}

	if !s.auth.VerifyLaunchToken(strings.TrimSpace(body.Token)) {
		writeJSONError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "invalid launch token")
		return
	}
	sid, err := s.auth.CreateSession()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, ErrCodeUnauthorized, "create session failed")
		return
	}
	setSessionCookie(w, sid)
	writeJSONResponse(w, http.StatusOK, map[string]any{"authenticated": true, "role": s.auth.defaultIdentity.Role})
}

func (s *Server) handleIssueWSTicket(w http.ResponseWriter, r *http.Request) {
	sid, ok := s.auth.ValidateSession(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "valid Studio session cookie required")
		return
	}
	ticket, err := s.auth.IssueWSTicket(sid)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, ErrCodeTicketInvalid, "issue ticket failed")
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"ticket": ticket,
		"wsUrl":  "ws://" + s.expectedHost() + "/ws/studio/stream?ticket=" + ticket,
	})
}

func (s *Server) handleRootOrStatic(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
			if !s.auth.VerifyLaunchToken(tok) {
				writeJSONError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "invalid launch token")
				return
			}
			sid, err := s.auth.CreateSession()
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, ErrCodeUnauthorized, "create session failed")
				return
			}
			setSessionCookie(w, sid)
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
	}

	if s.cfg.StaticFS != nil {
		clean := strings.TrimPrefix(filepath.ToSlash(r.URL.Path), "/")
		if clean == "" {
			clean = "index.html"
		}
		if f, err := s.cfg.StaticFS.Open(clean); err == nil {
			_ = f.Close()
			http.FileServer(http.FS(s.cfg.StaticFS)).ServeHTTP(w, r)
			return
		}
		// SPA history fallback when non-asset path requested.
		if !strings.Contains(clean, ".") {
			if idx, err := s.cfg.StaticFS.Open("index.html"); err == nil {
				_ = idx.Close()
				r2 := r.Clone(r.Context())
				r2.URL.Path = "/index.html"
				http.FileServer(http.FS(s.cfg.StaticFS)).ServeHTTP(w, r2)
				return
			}
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>Assay Studio (%s)</title></head>
<body>
  <h1>Assay Authoring Studio Gateway</h1>
  <p>Bound loopback address: <code>%s</code></p>
  <p>Environment: <code>%s</code></p>
  <p>Authenticated WebSocket endpoint: <code>ws://%s/ws/studio/stream</code></p>
</body>
</html>
`, s.cfg.EnvName, s.expectedHost(), s.cfg.EnvName, s.expectedHost())
}
