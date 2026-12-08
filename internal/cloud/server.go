package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/heal"
)

// ServerConfig configures the multi-tenant Team Cloud & Enterprise Governance Control Plane HTTP API.
type ServerConfig struct {
	Store              Store
	Scheduler          *Scheduler
	SyncQueue          *CoverageSyncQueue
	AIGateway          *AIGateway
	Pipeline           *ArtifactPipeline
	ObjectStore        ObjectStore
	StorageConfig      ObjectStorageConfig
	TenantTokens       map[string]TenantIdentity
	IdentityManager    *IdentityManager
	AuditLogger        *AuditLogger
	AuditSink          AuditSink
	StrictCompliance   bool
	EscalationQueue    *LeadEscalationQueue
	EscalationWebhooks EscalationWebhookConfig
	SignOffService     *SignOffService
	ResidencyRouter    *RegionalStorageRouter
	WebhookSecret      string
	RetentionNowFn     func() time.Time
}

// Server exposes authenticated, tenant-isolated REST endpoints for SRS §5 Control Plane entities,
// SAML/OIDC/SCIM 4-role RBAC (SRS-026), immutable hash-chained audit logs, QA Lead approval escalation
// queues, Ed25519 Release Sign-Off exports (SRS-016, SRS-027), and EU/US regional WORM pinning (SRS-028).
type Server struct {
	cfg        ServerConfig
	store      Store
	scheduler  *Scheduler
	syncQueue  *CoverageSyncQueue
	aiGateway  *AIGateway
	objStore   ObjectStore
	pipeline   *ArtifactPipeline
	residency  *RegionalStorageRouter
	identity   *IdentityManager
	audit      *AuditLogger
	escalation *LeadEscalationQueue
	signOff    *SignOffService
}

// NewServer constructs a Control Plane HTTP Server with safe defaults.
func NewServer(cfg ServerConfig) (*Server, error) {
	store := cfg.Store
	if store == nil {
		store = NewMemoryStore(0)
	}
	scheduler := cfg.Scheduler
	if scheduler == nil {
		scheduler = NewScheduler(store, SchedulerConfig{NowFn: cfg.RetentionNowFn})
	}
	syncQueue := cfg.SyncQueue
	if syncQueue == nil {
		syncQueue = NewCoverageSyncQueue(nil, 0, 0, cfg.RetentionNowFn)
	}
	aiGateway := cfg.AIGateway
	if aiGateway == nil {
		aiGateway = NewAIGateway(store, nil)
	}
	objStore := cfg.ObjectStore
	if objStore == nil {
		if strings.TrimSpace(cfg.StorageConfig.LocalRoot) != "" {
			objStore = NewLocalObjectStore(cfg.StorageConfig.LocalRoot)
		} else {
			objStore = NewMemoryObjectStore()
		}
	}
	pipeline := cfg.Pipeline
	if pipeline == nil {
		pipeline = NewArtifactPipeline(cfg.StorageConfig, store, objStore)
	}
	identity := cfg.IdentityManager
	if identity == nil {
		identity = NewIdentityManager(nil, nil, cfg.RetentionNowFn)
	}
	audit := cfg.AuditLogger
	if audit == nil {
		var err error
		audit, err = NewAuditLogger(cfg.AuditSink, cfg.StrictCompliance, cfg.RetentionNowFn)
		if err != nil {
			return nil, fmt.Errorf("init audit logger: %w", err)
		}
	}
	escalation := cfg.EscalationQueue
	if escalation == nil {
		escalation = NewLeadEscalationQueue(cfg.EscalationWebhooks, cfg.RetentionNowFn)
	}
	signOff := cfg.SignOffService
	if signOff == nil {
		var err error
		signOff, err = NewSignOffService("", nil, cfg.RetentionNowFn)
		if err != nil {
			return nil, fmt.Errorf("init signoff service: %w", err)
		}
	}

	residency := cfg.ResidencyRouter
	if residency == nil {
		residency = NewRegionalStorageRouter(nil)
	}
	pipeline.SetResidencyRouter(residency)

	return &Server{
		cfg:        cfg,
		store:      store,
		scheduler:  scheduler,
		syncQueue:  syncQueue,
		aiGateway:  aiGateway,
		objStore:   objStore,
		pipeline:   pipeline,
		residency:  residency,
		identity:   identity,
		audit:      audit,
		escalation: escalation,
		signOff:    signOff,
	}, nil
}

// Residency returns the server's EU/US regional data residency router.
func (s *Server) Residency() *RegionalStorageRouter { return s.residency }

// Identity returns the configured enterprise IdentityManager (SSO/SAML/OIDC/SCIM/JWT).
func (s *Server) Identity() *IdentityManager { return s.identity }

// Audit returns the immutable hash-chained AuditLogger.
func (s *Server) Audit() *AuditLogger { return s.audit }

// Escalation returns the QA Lead expectation approval escalation queue.
func (s *Server) Escalation() *LeadEscalationQueue { return s.escalation }

func (s *Server) nowUTC() time.Time {
	if s.cfg.RetentionNowFn != nil {
		return s.cfg.RetentionNowFn().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) recordAudit(ctx context.Context, ident TenantIdentity, action, resourceType, resourceID, outcome, errCode string, meta map[string]any) error {
	if s.audit == nil {
		return nil
	}
	normRole, _ := NormalizeRole(ident.Role)
	actor := firstNonEmpty(ident.Actor, ident.Email, ident.UserID, normRole, "anonymous")
	_, err := s.audit.Record(ctx, AuditEvent{
		TenantID:     ident.TenantID,
		Actor:        actor,
		ActorRole:    normRole,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Outcome:      outcome,
		ErrorCode:    errCode,
		Metadata:     meta,
		RecordedAt:   s.nowUTC(),
	})
	if err != nil && s.audit.StrictCompliance() {
		return err
	}
	return nil
}

// Handler returns the http.Handler enforcing Bearer tenant/SSO authentication, 4-role RBAC, and audit logging.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" && r.Method == http.MethodGet {
			writeCloudJSON(w, http.StatusOK, map[string]any{
				"ok":               true,
				"service":          "assay-cloud-control-plane",
				"strictCompliance": s.audit != nil && s.audit.StrictCompliance(),
			})
			return
		}

		// Public SP metadata and SSO Assertion Consumer / OIDC callback endpoints (SRS-026).
		if p == "/api/v1/auth/saml/metadata" && r.Method == http.MethodGet {
			tid := firstNonEmpty(r.URL.Query().Get("tenantId"), r.Header.Get("X-Assay-Tenant"), "default")
			w.Header().Set("Content-Type", "application/samlmetadata+xml")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, s.identity.SPMetadataXML(tid))
			return
		}
		if p == "/api/v1/auth/saml/authn-request" && r.Method == http.MethodGet {
			tid := firstNonEmpty(r.URL.Query().Get("tenantId"), r.Header.Get("X-Assay-Tenant"))
			redir, reqID, err := s.identity.BuildSAMLAuthnRequest(tid, r.URL.Query().Get("acsUrl"), r.URL.Query().Get("relayState"))
			handleStoreResult(w, map[string]any{"redirectUrl": redir, "requestId": reqID}, err)
			return
		}
		if p == "/api/v1/auth/saml/acs" && r.Method == http.MethodPost {
			s.handleSAMLACS(w, r)
			return
		}
		if p == "/api/v1/auth/oidc/callback" && r.Method == http.MethodPost {
			s.handleOIDCCallback(w, r)
			return
		}

		// Bidirectional Jira/Linear inbound webhook handlers verify HMAC signatures when configured.
		if (p == "/api/v1/webhooks/jira" || p == "/api/v1/webhooks/linear") && r.Method == http.MethodPost {
			s.handleTrackerWebhook(w, r, p == "/api/v1/webhooks/linear")
			return
		}

		ident, authErr := s.authenticateRequest(r)
		if authErr != nil {
			writeCloudError(w, authErr)
			return
		}

		// Require valid RBAC permission upfront for read endpoints; write endpoints check fine-grained permissions too.
		switch {
		case p == "/api/v1/sso/saml/config" && r.Method == http.MethodPut:
			if cErr := Authorize(ident, PermSSOAdmin); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var cfg SAMLProviderConfig
			if !decodeJSONBody(w, r, 512<<10, &cfg) {
				return
			}
			cfg.TenantID = ident.TenantID
			if strings.TrimSpace(cfg.CertPEM) == "" && strings.TrimSpace(cfg.SSOURL) == "" {
				writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "certPem is required"})
				return
			}
			if _, certErr := parseAndValidateX509CertPEM(cfg.CertPEM, s.nowUTC()); certErr != nil {
				_ = s.recordAudit(r.Context(), ident, "SSO_CONFIG_UPDATED", "sso_saml", cfg.EntityID, "DENIED", ErrCodeCertExpired, nil)
				writeCloudError(w, certErr)
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "SSO_CONFIG_UPDATED", "sso_saml", cfg.EntityID, "ALLOWED", "", nil); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			err := s.identity.ConfigureSAML(cfg)
			handleStoreResult(w, map[string]any{"configured": true, "entityId": cfg.EntityID, "tenantId": ident.TenantID}, err)

		case p == "/api/v1/sso/oidc/config" && r.Method == http.MethodPut:
			if cErr := Authorize(ident, PermSSOAdmin); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var cfg OIDCProviderConfig
			if !decodeJSONBody(w, r, 512<<10, &cfg) {
				return
			}
			cfg.TenantID = ident.TenantID
			if aErr := s.recordAudit(r.Context(), ident, "SSO_CONFIG_UPDATED", "sso_oidc", cfg.Issuer, "ALLOWED", "", nil); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			err := s.identity.ConfigureOIDC(cfg)
			handleStoreResult(w, map[string]any{"configured": true, "issuer": cfg.Issuer, "tenantId": ident.TenantID}, err)

		case p == "/api/v1/rbac/tokens" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermRBACAdmin); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var req ScopedTokenRequest
			if !decodeJSONBody(w, r, 64<<10, &req) {
				return
			}
			res, err := s.identity.IssueScopedToken(ident.TenantID, req)
			if err != nil {
				writeCloudError(w, err)
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "RBAC_TOKEN_ISSUED", "rbac_token", res.Identity.Actor, "ALLOWED", "", map[string]any{
				"issuedRole":   res.Identity.Role,
				"issuedScopes": res.Identity.Scopes,
			}); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			writeCloudJSON(w, http.StatusCreated, res)

		case strings.HasPrefix(p, "/scim/v2/Users"):
			s.handleSCIMUsers(w, r, ident)
		case strings.HasPrefix(p, "/scim/v2/Groups"):
			s.handleSCIMGroups(w, r, ident)

		case p == "/api/v1/audit/events" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermAuditRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			events, err := s.audit.ListTenant(r.Context(), ident.TenantID)
			handleStoreResult(w, map[string]any{"events": events, "strictCompliance": s.audit.StrictCompliance()}, err)

		case p == "/api/v1/audit/verify" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermAuditRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			rep, err := s.audit.Verify(r.Context())
			handleStoreResult(w, rep, err)

		case p == "/api/v1/release-signoff" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermSignOffExport); cErr != nil {
				_ = s.recordAudit(r.Context(), ident, "RELEASE_SIGNOFF_DENIED", "release_signoff", "", "DENIED", cErr.Code, nil)
				writeCloudError(w, cErr)
				return
			}
			var req ReleaseSignOffRequest
			if !decodeJSONBody(w, r, 64<<10, &req) {
				return
			}
			pack, err := s.signOff.GeneratePack(r.Context(), s.store, s.audit, ident, req)
			if err != nil {
				writeCloudError(w, err)
				return
			}
			if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "pdf") {
				pdfBytes := RenderReleaseSignOffPDF(pack)
				w.Header().Set("Content-Type", "application/pdf")
				w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="assay-signoff-%s.pdf"`, sanitizeSegment(pack.ReleaseTag)))
				w.Header().Set("X-Assay-Signoff-Id", pack.SignOffID)
				w.Header().Set("X-Assay-Signoff-SHA256", pack.ContentSHA256)
				w.Header().Set("X-Assay-Signoff-Signature", pack.Signature.SignatureB64)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(pdfBytes)
				return
			}
			writeCloudJSON(w, http.StatusOK, pack)

		case p == "/api/v1/release-signoff/verify" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var pack ReleaseSignOffPack
			if !decodeJSONBody(w, r, 4<<20, &pack) {
				return
			}
			valid, vErr := VerifyReleaseSignOffPack(pack)
			resp := map[string]any{
				"valid":         valid,
				"signOffId":     pack.SignOffID,
				"releaseTag":    pack.ReleaseTag,
				"buildSha":      pack.BuildSHA,
				"contentSha256": pack.ContentSHA256,
			}
			if vErr != nil {
				resp["error"] = vErr.Error()
			}
			writeCloudJSON(w, http.StatusOK, resp)

		case p == "/api/v1/suites" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			items, err := s.store.ListSuites(r.Context(), ident.TenantID)
			handleStoreResult(w, map[string]any{"suites": items}, err)
		case p == "/api/v1/suites" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermSuitesWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var rec SuiteRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			if strings.TrimSpace(rec.SuiteID) == "" || strings.TrimSpace(rec.Name) == "" {
				writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "suiteId and name are required"})
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "TEST_MUTATION", "suite", rec.SuiteID, "ALLOWED", "", map[string]any{"name": rec.Name}); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			saved, err := s.store.UpsertSuite(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)

		case p == "/api/v1/tests" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			items, err := s.store.ListTests(r.Context(), ident.TenantID, r.URL.Query().Get("suiteId"))
			handleStoreResult(w, map[string]any{"tests": items}, err)
		case p == "/api/v1/tests" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermTestsWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var rec TestRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			if strings.TrimSpace(rec.TestID) == "" || strings.TrimSpace(rec.Title) == "" {
				writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "testId and title are required"})
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "TEST_MUTATION", "test", rec.TestID, "ALLOWED", "", map[string]any{"specPath": rec.SpecPath}); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			saved, err := s.store.UpsertTest(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)

		case p == "/api/v1/runs" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			items, err := s.store.ListRuns(r.Context(), ident.TenantID, r.URL.Query().Get("testId"), limit)
			handleStoreResult(w, map[string]any{"runs": items}, err)
		case p == "/api/v1/runs" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermRunsWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var rec RunRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			if strings.TrimSpace(rec.RunID) == "" || strings.TrimSpace(rec.TestID) == "" {
				writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "runId and testId are required"})
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "RUN_VERDICT", "run", rec.RunID, "ALLOWED", "", map[string]any{"testId": rec.TestID, "passed": rec.Passed, "finalState": rec.FinalState}); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			savedRun, flake, err := s.store.RecordRun(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, map[string]any{"run": savedRun, "flake": flake}, err)

		case p == "/api/v1/flakes" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			items, err := s.store.ListFlakeRecords(r.Context(), ident.TenantID)
			handleStoreResult(w, map[string]any{"flakes": items}, err)

		case p == "/api/v1/residency/policy" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			pol, found := s.residency.GetPolicy(ident.TenantID)
			writeCloudJSON(w, http.StatusOK, map[string]any{"configured": found, "policy": pol})
		case p == "/api/v1/residency/policy" && r.Method == http.MethodPut:
			if cErr := Authorize(ident, PermRBACAdmin); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var pol DataResidencyPolicy
			if !decodeJSONBody(w, r, 64<<10, &pol) {
				return
			}
			pol.TenantID = ident.TenantID
			if aErr := s.recordAudit(r.Context(), ident, "POLICY_CHANGE", "data_residency", pol.Region, "ALLOWED", "", map[string]any{
				"region":            pol.Region,
				"wormLocked":        pol.WORMLocked,
				"wormRetentionDays": pol.WORMRetentionDays,
			}); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			saved, err := s.residency.SetPolicy(pol)
			handleStoreResult(w, saved, err)
		case strings.HasPrefix(p, "/api/v1/evidence/") && r.Method == http.MethodDelete:
			if cErr := Authorize(ident, PermEvidencePurge); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			evidenceID := strings.TrimSpace(strings.TrimPrefix(p, "/api/v1/evidence/"))
			if err := s.pipeline.AttemptEarlyDelete(r.Context(), ident.TenantID, evidenceID, s.nowUTC()); err != nil {
				writeCloudError(w, err)
				return
			}
			writeCloudJSON(w, http.StatusOK, map[string]any{"deleted": true, "evidenceId": evidenceID})
		case p == "/api/v1/evidence/presign" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermEvidenceWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var req PresignUploadRequest
			if !decodeJSONBody(w, r, 4<<20, &req) {
				return
			}
			if !req.Manifest.RedactionSummary.RedactionVerified {
				writeCloudError(w, &CloudError{
					Code:       ErrCodeRedactionRequired,
					HTTPStatus: http.StatusUnprocessableEntity,
					Message:    "evidence bundle redactionVerified=true is required before presigned cloud upload (SRS-013)",
				})
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "EVIDENCE_PRESIGN", "evidence", req.Manifest.RunID, "ALLOWED", "", nil); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			res, err := s.pipeline.PresignUpload(r.Context(), ident.TenantID, req)
			handleStoreResultCode(w, http.StatusCreated, res, err)
		case p == "/api/v1/evidence/purge-expired" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermEvidencePurge); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "POLICY_CHANGE", "evidence_retention", "purge-expired", "ALLOWED", "", nil); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			rep, err := s.pipeline.PurgeExpired(r.Context(), s.nowUTC())
			handleStoreResult(w, rep, err)
		case p == "/api/v1/evidence" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			items, err := s.store.ListEvidence(r.Context(), ident.TenantID, r.URL.Query().Get("runId"))
			handleStoreResult(w, map[string]any{"evidence": items}, err)
		case strings.HasPrefix(p, "/api/v1/evidence/") && strings.HasSuffix(p, "/complete") && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermEvidenceWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			evidenceID := strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/evidence/"), "/complete")
			rec, err := s.pipeline.CompleteUpload(r.Context(), ident.TenantID, strings.TrimSpace(evidenceID))
			handleStoreResult(w, rec, err)
		case strings.HasPrefix(p, "/api/v1/evidence/") && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			evidenceID := strings.TrimSpace(strings.TrimPrefix(p, "/api/v1/evidence/"))
			rec, found, err := s.store.GetEvidence(r.Context(), ident.TenantID, evidenceID)
			if err != nil {
				writeCloudError(w, err)
				return
			}
			if !found {
				writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "evidence bundle not found"})
				return
			}
			writeCloudJSON(w, http.StatusOK, rec)
		case strings.HasPrefix(p, "/api/v1/storage/objects/") && r.Method == http.MethodPut:
			if cErr := Authorize(ident, PermEvidenceWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			objKey := strings.TrimPrefix(p, "/api/v1/storage/objects/")
			if !strings.HasPrefix(cleanObjectKey(objKey), "tenants/"+sanitizeSegment(ident.TenantID)+"/") {
				writeCloudError(w, &CloudError{Code: ErrCodeUnauthorized, HTTPStatus: http.StatusForbidden, Message: "cross-tenant object upload forbidden"})
				return
			}
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
			if err != nil {
				writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: err.Error()})
				return
			}
			if err := s.objStore.PutObject(r.Context(), objKey, r.Header.Get("Content-Type"), raw); err != nil {
				writeCloudError(w, err)
				return
			}
			writeCloudJSON(w, http.StatusOK, map[string]any{"stored": true, "objectKey": objKey, "bytes": len(raw)})

		case p == "/api/v1/approvals/lead-queue" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			approvals, err := s.store.ListApprovals(r.Context(), ident.TenantID, "")
			if err != nil {
				writeCloudError(w, err)
				return
			}
			items := s.escalation.BuildQueue(ident.TenantID, approvals)
			writeCloudJSON(w, http.StatusOK, map[string]any{"leadQueue": items, "count": len(items)})

		case p == "/api/v1/approvals" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			items, err := s.store.ListApprovals(r.Context(), ident.TenantID, r.URL.Query().Get("status"))
			handleStoreResult(w, map[string]any{"approvals": items}, err)
		case p == "/api/v1/approvals" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermHealApproveLocator); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var rec ApprovalRecord
			if !decodeJSONBody(w, r, 2<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			if strings.TrimSpace(rec.ApprovalID) == "" || strings.TrimSpace(rec.RunID) == "" || strings.TrimSpace(rec.TestID) == "" {
				writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "approvalId, runId, and testId are required"})
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "APPROVAL_CREATED", "approval", rec.ApprovalID, "ALLOWED", "", map[string]any{"patchType": rec.PatchType}); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			saved, err := s.store.UpsertApproval(r.Context(), rec)
			if err != nil {
				writeCloudError(w, err)
				return
			}
			if saved.RequiresLeadApproval || saved.PatchType == heal.PatchExpectationChange {
				esc := s.escalation.TrackAndNotify(r.Context(), ident.TenantID, saved, firstNonEmpty(ident.Actor, ident.Role), "EXPECTATION_CHANGE routed to QA Lead queue", nil)
				_ = s.recordAudit(r.Context(), ident, "APPROVAL_ESCALATED", "approval", saved.ApprovalID, "ALLOWED", "", map[string]any{"slack": esc.SlackDispatched, "teams": esc.TeamsDispatched})
			}
			writeCloudJSON(w, http.StatusCreated, saved)

		case strings.HasPrefix(p, "/api/v1/approvals/") && strings.HasSuffix(p, "/escalate") && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermHealEscalate); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			approvalID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/approvals/"), "/escalate"))
			var body struct {
				Reason          string `json:"reason"`
				SlackWebhookURL string `json:"slackWebhookUrl,omitempty"`
				TeamsWebhookURL string `json:"teamsWebhookUrl,omitempty"`
			}
			if r.Body != nil {
				_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body)
			}
			target, ok, err := s.findTenantApproval(r.Context(), ident.TenantID, approvalID)
			if err != nil {
				writeCloudError(w, err)
				return
			}
			if !ok {
				writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("approval %q not found for tenant", approvalID)})
				return
			}
			if aErr := s.recordAudit(r.Context(), ident, "APPROVAL_ESCALATED", "approval", approvalID, "ALLOWED", "", map[string]any{"reason": body.Reason}); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			var override *EscalationWebhookConfig
			if body.SlackWebhookURL != "" || body.TeamsWebhookURL != "" {
				override = &EscalationWebhookConfig{
					SlackWebhookURL: body.SlackWebhookURL,
					TeamsWebhookURL: body.TeamsWebhookURL,
				}
			}
			esc := s.escalation.TrackAndNotify(r.Context(), ident.TenantID, target, firstNonEmpty(ident.Actor, ident.Role), body.Reason, override)
			writeCloudJSON(w, http.StatusOK, map[string]any{"escalated": true, "escalation": esc})

		case strings.HasPrefix(p, "/api/v1/approvals/") && strings.HasSuffix(p, "/decide") && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermHealApproveLocator); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			s.handleDecideApproval(w, r, ident)

		case p == "/api/v1/acceptance-criteria" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			items, err := s.store.ListAcceptanceCriteria(r.Context(), ident.TenantID, r.URL.Query().Get("suiteId"))
			handleStoreResult(w, map[string]any{"acceptanceCriteria": items}, err)
		case p == "/api/v1/acceptance-criteria" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermTestsWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var rec AcceptanceCriterionRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			if aErr := s.recordAudit(r.Context(), ident, "AC_UPDATED", "acceptance_criterion", rec.ACID, "ALLOWED", "", nil); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			saved, err := s.store.UpsertAcceptanceCriterion(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)

		case p == "/api/v1/model-invocations" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			items, err := s.store.ListModelInvocations(r.Context(), ident.TenantID, r.URL.Query().Get("runId"))
			handleStoreResult(w, map[string]any{"modelInvocations": items}, err)
		case p == "/api/v1/model-invocations" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermAIInvoke); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var rec ModelInvocationRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			saved, err := s.store.RecordModelInvocation(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)

		case p == "/api/v1/workers/register" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermWorkersWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var req WorkerRegistrationRequest
			if !decodeJSONBody(w, r, 256<<10, &req) {
				return
			}
			node, err := s.scheduler.RegisterWorker(req)
			handleStoreResultCode(w, http.StatusCreated, node, err)
		case p == "/api/v1/workers" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			writeCloudJSON(w, http.StatusOK, map[string]any{"workers": s.scheduler.ListWorkers(ident.TenantID)})
		case strings.HasPrefix(p, "/api/v1/workers/") && strings.HasSuffix(p, "/heartbeat") && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermWorkersWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			workerID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/workers/"), "/heartbeat"))
			var body struct {
				LeaseTokens []string `json:"leaseTokens"`
			}
			if !decodeJSONBody(w, r, 256<<10, &body) {
				return
			}
			renewed, err := s.scheduler.Heartbeat(workerID, body.LeaseTokens)
			handleStoreResult(w, map[string]any{"renewed": renewed}, err)

		case p == "/api/v1/shards/enqueue" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermShardsWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var req EnqueueBatchRequest
			if !decodeJSONBody(w, r, 4<<20, &req) {
				return
			}
			st, err := s.scheduler.EnqueueBatch(ident.TenantID, req)
			handleStoreResultCode(w, http.StatusCreated, st, err)
		case p == "/api/v1/shards/claim" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermWorkersWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var req ClaimRequest
			if !decodeJSONBody(w, r, 64<<10, &req) {
				return
			}
			shards, err := s.scheduler.ClaimShards(req.WorkerID, req.MaxCount)
			handleStoreResult(w, map[string]any{"shards": shards}, err)
		case p == "/api/v1/shards/reap" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermWorkersWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			writeCloudJSON(w, http.StatusOK, s.scheduler.ReapStaleWorkers(s.nowUTC()))
		case strings.HasPrefix(p, "/api/v1/shards/batches/") && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			batchID := strings.TrimSpace(strings.TrimPrefix(p, "/api/v1/shards/batches/"))
			st, err := s.scheduler.GetBatchStatus(ident.TenantID, batchID)
			handleStoreResult(w, st, err)
		case strings.HasPrefix(p, "/api/v1/shards/") && strings.HasSuffix(p, "/complete") && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermWorkersWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			jobID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/shards/"), "/complete"))
			var req CompleteShardRequest
			if !decodeJSONBody(w, r, 2<<20, &req) {
				return
			}
			if req.JobID == "" {
				req.JobID = jobID
			}
			job, err := s.scheduler.CompleteShard(r.Context(), req)
			handleStoreResult(w, map[string]any{"shard": job}, err)

		case p == "/api/v1/analytics/trends" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			days, _ := strconv.Atoi(r.URL.Query().Get("days"))
			rep, err := ComputeTrendAnalytics(r.Context(), s.store, ident, r.URL.Query().Get("suiteId"), days, s.nowUTC())
			handleStoreResult(w, rep, err)

		case p == "/api/v1/integrations/push-coverage" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermIntegrationsWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var body struct {
				Provider string          `json:"provider"`
				Matrix   coverage.Matrix `json:"matrix"`
			}
			if !decodeJSONBody(w, r, 2<<20, &body) {
				return
			}
			job := s.syncQueue.Enqueue(ident.TenantID, body.Provider, body.Matrix)
			writeCloudJSON(w, http.StatusAccepted, job)
		case p == "/api/v1/integrations/push-queue" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			writeCloudJSON(w, http.StatusOK, map[string]any{"jobs": s.syncQueue.ListJobs(ident.TenantID)})

		case p == "/api/v1/ai/budget" && r.Method == http.MethodGet:
			if cErr := Authorize(ident, PermRead); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			usage, err := s.aiGateway.GetUsage(r.Context(), ident.TenantID)
			handleStoreResult(w, usage, err)
		case p == "/api/v1/ai/budget" && (r.Method == http.MethodPut || r.Method == http.MethodPost):
			if cErr := Authorize(ident, PermAIBudgetWrite); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var pol OrgAIBudgetPolicy
			if !decodeJSONBody(w, r, 64<<10, &pol) {
				return
			}
			pol.TenantID = ident.TenantID
			if aErr := s.recordAudit(r.Context(), ident, "POLICY_CHANGE", "ai_budget", pol.TenantID, "ALLOWED", "", map[string]any{
				"mode":               pol.Mode,
				"monthlySpendCapUsd": pol.MonthlySpendCapUSD,
			}); aErr != nil {
				writeCloudError(w, aErr)
				return
			}
			saved, err := s.aiGateway.SetPolicy(pol)
			handleStoreResult(w, saved, err)
		case p == "/api/v1/ai/invoke" && r.Method == http.MethodPost:
			if cErr := Authorize(ident, PermAIInvoke); cErr != nil {
				writeCloudError(w, cErr)
				return
			}
			var req AIGatewayRequest
			if !decodeJSONBody(w, r, 2<<20, &req) {
				return
			}
			res, err := s.aiGateway.Invoke(r.Context(), ident.TenantID, req)
			handleStoreResult(w, res, err)

		default:
			writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "unknown control plane endpoint"})
		}
	})
}

func (s *Server) handleSAMLACS(w http.ResponseWriter, r *http.Request) {
	var tenantID, samlResponse string
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/x-www-form-urlencoded") {
		_ = r.ParseForm()
		tenantID = r.FormValue("tenantId")
		if tenantID == "" {
			tenantID = r.FormValue("RelayState")
		}
		samlResponse = r.FormValue("SAMLResponse")
	} else {
		var body struct {
			TenantID     string `json:"tenantId"`
			SAMLResponse string `json:"samlResponse"`
		}
		if !decodeJSONBody(w, r, 2<<20, &body) {
			return
		}
		tenantID = body.TenantID
		samlResponse = body.SAMLResponse
	}
	if strings.TrimSpace(tenantID) == "" {
		tenantID = r.URL.Query().Get("tenantId")
	}
	res, err := s.identity.VerifySAMLResponse(tenantID, samlResponse, s.nowUTC())
	if err != nil {
		var ce *CloudError
		code := ErrCodeSSOInvalid
		if errors.As(err, &ce) {
			code = ce.Code
		}
		if aErr := s.recordAudit(r.Context(), TenantIdentity{TenantID: tenantID, Actor: "saml-sso"}, "SSO_LOGIN_DENIED", "sso_saml", "", "DENIED", code, nil); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		writeCloudError(w, err)
		return
	}
	if aErr := s.recordAudit(r.Context(), res.Identity, "SSO_LOGIN", "sso_saml", res.AssertionID, "ALLOWED", "", map[string]any{"groups": res.Identity.Groups}); aErr != nil {
		writeCloudError(w, aErr)
		return
	}
	writeCloudJSON(w, http.StatusOK, res)
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TenantID string `json:"tenantId"`
		IDToken  string `json:"idToken"`
	}
	if !decodeJSONBody(w, r, 512<<10, &body) {
		return
	}
	tenantID := firstNonEmpty(body.TenantID, r.URL.Query().Get("tenantId"))
	res, err := s.identity.VerifyOIDCIDToken(tenantID, body.IDToken, s.nowUTC())
	if err != nil {
		var ce *CloudError
		code := ErrCodeSSOInvalid
		if errors.As(err, &ce) {
			code = ce.Code
		}
		if aErr := s.recordAudit(r.Context(), TenantIdentity{TenantID: tenantID, Actor: "oidc-sso"}, "SSO_LOGIN_DENIED", "sso_oidc", "", "DENIED", code, nil); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		writeCloudError(w, err)
		return
	}
	if aErr := s.recordAudit(r.Context(), res.Identity, "SSO_LOGIN", "sso_oidc", res.AssertionID, "ALLOWED", "", map[string]any{"groups": res.Identity.Groups}); aErr != nil {
		writeCloudError(w, aErr)
		return
	}
	writeCloudJSON(w, http.StatusOK, res)
}

func (s *Server) handleSCIMUsers(w http.ResponseWriter, r *http.Request, ident TenantIdentity) {
	if cErr := Authorize(ident, PermSCIMAdmin); cErr != nil {
		writeCloudError(w, cErr)
		return
	}
	dir := s.identity.SCIM()
	rest := strings.TrimPrefix(r.URL.Path, "/scim/v2/Users")
	id := strings.TrimSpace(strings.TrimPrefix(rest, "/"))

	switch {
	case id == "" && r.Method == http.MethodGet:
		users := dir.ListUsers(ident.TenantID)
		writeCloudJSON(w, http.StatusOK, SCIMListResponse{
			Schemas:      []string{SCIMSchemaListResponse},
			TotalResults: len(users),
			StartIndex:   1,
			ItemsPerPage: len(users),
			Resources:    users,
		})
	case id == "" && r.Method == http.MethodPost:
		var in SCIMUser
		if !decodeJSONBody(w, r, 256<<10, &in) {
			return
		}
		if strings.TrimSpace(in.UserName) == "" && strings.TrimSpace(in.Email) == "" {
			writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "SCIM userName or email is required"})
			return
		}
		if aErr := s.recordAudit(r.Context(), ident, "SCIM_USER_PROVISIONED", "scim_user", firstNonEmpty(in.UserName, in.Email), "ALLOWED", "", map[string]any{"active": in.Active, "role": in.Role}); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		created, err := dir.CreateUser(ident.TenantID, in)
		handleStoreResultCode(w, http.StatusCreated, created, err)
	case id != "" && r.Method == http.MethodGet:
		u, ok := dir.GetUser(ident.TenantID, id)
		if !ok {
			writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "SCIM user not found"})
			return
		}
		writeCloudJSON(w, http.StatusOK, u)
	case id != "" && r.Method == http.MethodPut:
		var in SCIMUser
		if !decodeJSONBody(w, r, 256<<10, &in) {
			return
		}
		action := "SCIM_USER_UPDATED"
		if !in.Active {
			action = "SCIM_USER_DEPROVISIONED"
		}
		if aErr := s.recordAudit(r.Context(), ident, action, "scim_user", id, "ALLOWED", "", map[string]any{"active": in.Active, "role": in.Role}); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		updated, err := dir.ReplaceUser(ident.TenantID, id, in)
		handleStoreResult(w, updated, err)
	case id != "" && r.Method == http.MethodPatch:
		var patch SCIMPatchRequest
		if !decodeJSONBody(w, r, 256<<10, &patch) {
			return
		}
		if aErr := s.recordAudit(r.Context(), ident, "SCIM_USER_DEPROVISIONED", "scim_user", id, "ALLOWED", "", map[string]any{"operations": len(patch.Operations)}); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		updated, err := dir.PatchUser(ident.TenantID, id, patch)
		handleStoreResult(w, updated, err)
	case id != "" && r.Method == http.MethodDelete:
		if aErr := s.recordAudit(r.Context(), ident, "SCIM_USER_DEPROVISIONED", "scim_user", id, "ALLOWED", "", nil); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		if err := dir.DeleteUser(ident.TenantID, id); err != nil {
			writeCloudError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "unsupported SCIM Users endpoint"})
	}
}

func (s *Server) handleSCIMGroups(w http.ResponseWriter, r *http.Request, ident TenantIdentity) {
	if cErr := Authorize(ident, PermSCIMAdmin); cErr != nil {
		writeCloudError(w, cErr)
		return
	}
	dir := s.identity.SCIM()
	rest := strings.TrimPrefix(r.URL.Path, "/scim/v2/Groups")
	id := strings.TrimSpace(strings.TrimPrefix(rest, "/"))

	switch {
	case id == "" && r.Method == http.MethodGet:
		groups := dir.ListGroups(ident.TenantID)
		writeCloudJSON(w, http.StatusOK, SCIMListResponse{
			Schemas:      []string{SCIMSchemaListResponse},
			TotalResults: len(groups),
			StartIndex:   1,
			ItemsPerPage: len(groups),
			Resources:    groups,
		})
	case id == "" && r.Method == http.MethodPost:
		var in SCIMGroup
		if !decodeJSONBody(w, r, 256<<10, &in) {
			return
		}
		if strings.TrimSpace(in.DisplayName) == "" {
			writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "SCIM group displayName is required"})
			return
		}
		if aErr := s.recordAudit(r.Context(), ident, "SCIM_GROUP_UPDATED", "scim_group", in.DisplayName, "ALLOWED", "", map[string]any{"mappedRole": in.MappedRole}); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		created, err := dir.CreateGroup(ident.TenantID, in)
		handleStoreResultCode(w, http.StatusCreated, created, err)
	case id != "" && r.Method == http.MethodGet:
		g, ok := dir.GetGroup(ident.TenantID, id)
		if !ok {
			writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "SCIM group not found"})
			return
		}
		writeCloudJSON(w, http.StatusOK, g)
	case id != "" && r.Method == http.MethodPatch:
		var patch SCIMPatchRequest
		if !decodeJSONBody(w, r, 256<<10, &patch) {
			return
		}
		if aErr := s.recordAudit(r.Context(), ident, "SCIM_GROUP_UPDATED", "scim_group", id, "ALLOWED", "", map[string]any{"operations": len(patch.Operations)}); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		updated, err := dir.PatchGroup(ident.TenantID, id, patch)
		handleStoreResult(w, updated, err)
	case id != "" && r.Method == http.MethodDelete:
		if aErr := s.recordAudit(r.Context(), ident, "SCIM_GROUP_UPDATED", "scim_group", id, "ALLOWED", "", map[string]any{"deleted": true}); aErr != nil {
			writeCloudError(w, aErr)
			return
		}
		if err := dir.DeleteGroup(ident.TenantID, id); err != nil {
			writeCloudError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "unsupported SCIM Groups endpoint"})
	}
}

func (s *Server) findTenantApproval(ctx context.Context, tenantID, approvalID string) (ApprovalRecord, bool, error) {
	items, err := s.store.ListApprovals(ctx, tenantID, "")
	if err != nil {
		return ApprovalRecord{}, false, err
	}
	for _, it := range items {
		if it.ApprovalID == approvalID {
			return it, true, nil
		}
	}
	return ApprovalRecord{}, false, nil
}

func (s *Server) handleDecideApproval(w http.ResponseWriter, r *http.Request, ident TenantIdentity) {
	approvalID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/approvals/"), "/decide"))
	var body struct {
		Decision string `json:"decision"`
		Role     string `json:"role"`
		Comment  string `json:"comment"`
	}
	if !decodeJSONBody(w, r, 64<<10, &body) {
		return
	}
	normDecision := strings.ToUpper(strings.TrimSpace(body.Decision))
	if normDecision != "APPROVE" && normDecision != "REJECT" {
		writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "decision must be APPROVE or REJECT"})
		return
	}

	target, found, err := s.findTenantApproval(r.Context(), ident.TenantID, approvalID)
	if err != nil {
		writeCloudError(w, err)
		return
	}
	if !found {
		writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("approval %q not found for tenant", approvalID)})
		return
	}

	effectiveRole, okRole := ClampRole(ident.Role, body.Role)
	if !okRole {
		writeCloudError(w, &CloudError{Code: ErrCodeRoleDenied, HTTPStatus: http.StatusForbidden, Message: fmt.Sprintf("invalid approver role %q", body.Role)})
		return
	}

	if normDecision == "APPROVE" {
		requiresLead := target.RequiresLeadApproval || target.PatchType == heal.PatchExpectationChange
		if target.Draft.Risk != nil && (target.Draft.Risk.RequiresLeadApproval || target.Draft.Risk.EffectivePatchType == heal.PatchExpectationChange) {
			requiresLead = true
		}
		if requiresLead {
			if cErr := Authorize(ident, PermHealApproveExpectation); cErr != nil {
				if aErr := s.recordAudit(r.Context(), ident, "APPROVAL_DENIED_LEAD_REQ", "approval", approvalID, "DENIED", heal.ErrCodeLeadRequired, map[string]any{
					"patchType": target.PatchType,
					"comment":   body.Comment,
				}); aErr != nil {
					writeCloudError(w, aErr)
					return
				}
				_ = s.escalation.TrackAndNotify(r.Context(), ident.TenantID, target, firstNonEmpty(ident.Actor, ident.Role), "Non-Lead approval attempt blocked; requires QA Lead review", nil)
				writeCloudError(w, cErr)
				return
			}
			if effectiveRole != RoleLead && effectiveRole != RoleAdmin {
				if aErr := s.recordAudit(r.Context(), ident, "APPROVAL_DENIED_LEAD_REQ", "approval", approvalID, "DENIED", heal.ErrCodeLeadRequired, map[string]any{
					"patchType":     target.PatchType,
					"effectiveRole": effectiveRole,
				}); aErr != nil {
					writeCloudError(w, aErr)
					return
				}
				_ = s.escalation.TrackAndNotify(r.Context(), ident.TenantID, target, firstNonEmpty(ident.Actor, ident.Role), "Non-Lead approval attempt blocked; requires QA Lead review", nil)
				writeCloudError(w, &CloudError{
					Code:       heal.ErrCodeLeadRequired,
					HTTPStatus: http.StatusForbidden,
					Message:    "EXPECTATION_CHANGE requires QA Lead approval (ASY-AUTH-LEAD_REQ)",
				})
				return
			}
		}
	}

	auditAction := "APPROVAL_APPROVED"
	if normDecision == "REJECT" {
		auditAction = "APPROVAL_REJECTED"
	}
	if aErr := s.recordAudit(r.Context(), ident, auditAction, "approval", approvalID, "ALLOWED", "", map[string]any{
		"patchType": target.PatchType,
		"role":      effectiveRole,
		"comment":   strings.TrimSpace(body.Comment),
	}); aErr != nil {
		writeCloudError(w, aErr)
		return
	}

	saved, err := s.store.DecideApproval(r.Context(), ident.TenantID, approvalID, normDecision, effectiveRole, ident.Actor, body.Comment, s.nowUTC())
	handleStoreResult(w, map[string]any{"approval": saved}, err)
}

func (s *Server) handleTrackerWebhook(w http.ResponseWriter, r *http.Request, isLinear bool) {
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: err.Error()})
		return
	}
	sig := r.Header.Get("X-Hub-Signature-256")
	if isLinear && r.Header.Get("Linear-Signature") != "" {
		sig = r.Header.Get("Linear-Signature")
	}
	if !VerifyWebhookHMAC(s.cfg.WebhookSecret, sig, bodyBytes) {
		writeCloudError(w, &CloudError{Code: ErrCodeUnauthorized, HTTPStatus: http.StatusUnauthorized, Message: "invalid webhook HMAC signature"})
		return
	}

	tenantID := ""
	actor := "tracker-webhook"
	if ident, authErr := s.authenticateRequest(r); authErr == nil {
		if cErr := Authorize(ident, PermTestsWrite); cErr != nil {
			writeCloudError(w, cErr)
			return
		}
		tenantID = ident.TenantID
		actor = firstNonEmpty(ident.Actor, actor)
	} else {
		tenantID = strings.TrimSpace(r.Header.Get("X-Assay-Tenant"))
		if tenantID == "" {
			tenantID = strings.TrimSpace(r.URL.Query().Get("tenantId"))
		}
	}
	if tenantID == "" {
		writeCloudError(w, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required for webhook sync"})
		return
	}

	var parsed []AcceptanceCriterionRecord
	if isLinear {
		parsed, err = ParseLinearWebhookACs(tenantID, bodyBytes)
	} else {
		parsed, err = ParseJiraWebhookACs(tenantID, bodyBytes)
	}
	if err != nil {
		writeCloudError(w, err)
		return
	}
	if aErr := s.recordAudit(r.Context(), TenantIdentity{TenantID: tenantID, Role: RoleAdmin, Actor: actor}, "AC_WEBHOOK_SYNC", "acceptance_criterion", "", "ALLOWED", "", map[string]any{"count": len(parsed)}); aErr != nil {
		writeCloudError(w, aErr)
		return
	}
	for _, ac := range parsed {
		if _, uErr := s.store.UpsertAcceptanceCriterion(r.Context(), ac); uErr != nil {
			writeCloudError(w, uErr)
			return
		}
	}
	writeCloudJSON(w, http.StatusOK, map[string]any{"synced": len(parsed), "acceptanceCriteria": parsed})
}

func (s *Server) authenticateRequest(r *http.Request) (TenantIdentity, *CloudError) {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return TenantIdentity{}, &CloudError{
			Code:       ErrCodeUnauthorized,
			HTTPStatus: http.StatusUnauthorized,
			Message:    "missing or invalid Bearer tenant token",
		}
	}
	token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	if token == "" {
		return TenantIdentity{}, &CloudError{
			Code:       ErrCodeUnauthorized,
			HTTPStatus: http.StatusUnauthorized,
			Message:    "missing Bearer tenant token",
		}
	}
	if ident, ok := s.cfg.TenantTokens[token]; ok && strings.TrimSpace(ident.TenantID) != "" {
		return ident, nil
	}
	if s.identity != nil && strings.Count(token, ".") == 2 {
		ident, err := s.identity.VerifySessionToken(token, s.nowUTC())
		if err == nil {
			return ident, nil
		}
		var ce *CloudError
		if errors.As(err, &ce) {
			return TenantIdentity{}, ce
		}
		return TenantIdentity{}, &CloudError{
			Code:       ErrCodeUnauthorized,
			HTTPStatus: http.StatusUnauthorized,
			Message:    err.Error(),
		}
	}
	return TenantIdentity{}, &CloudError{
		Code:       ErrCodeUnauthorized,
		HTTPStatus: http.StatusUnauthorized,
		Message:    "missing or invalid Bearer tenant token",
	}
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(dst); err != nil {
		writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "invalid JSON body: " + err.Error()})
		return false
	}
	return true
}

func handleStoreResult(w http.ResponseWriter, payload any, err error) {
	handleStoreResultCode(w, http.StatusOK, payload, err)
}

func handleStoreResultCode(w http.ResponseWriter, status int, payload any, err error) {
	if err != nil {
		writeCloudError(w, err)
		return
	}
	writeCloudJSON(w, status, payload)
}

func writeCloudError(w http.ResponseWriter, err error) {
	var ce *CloudError
	if errors.As(err, &ce) {
		status := ce.HTTPStatus
		if status <= 0 {
			status = http.StatusBadRequest
		}
		writeCloudJSON(w, status, ce)
		return
	}
	writeCloudJSON(w, http.StatusInternalServerError, CloudError{
		Code:       "ASY-CLOUD-ERR",
		HTTPStatus: http.StatusInternalServerError,
		Message:    err.Error(),
	})
}

func writeCloudJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
