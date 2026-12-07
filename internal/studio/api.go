package studio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/cloud"
	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/explore"
	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

func (s *Server) studioAuthorize(w http.ResponseWriter, ident cloud.TenantIdentity, perm cloud.Permission) bool {
	if cErr := cloud.Authorize(ident, perm); cErr != nil {
		writeJSONError(w, cErr.HTTPStatus, cErr.Code, cErr.Message)
		return false
	}
	return true
}

func (s *Server) studioRecordAudit(ctx context.Context, w http.ResponseWriter, ident cloud.TenantIdentity, action, resourceType, resourceID, outcome, errCode string, meta map[string]any) bool {
	if s.audit == nil {
		return true
	}
	normRole, _ := cloud.NormalizeRole(ident.Role)
	actor := firstNonEmptyStr(ident.Actor, ident.Email, ident.UserID, normRole, "local-studio")
	_, err := s.audit.Record(ctx, cloud.AuditEvent{
		TenantID:     firstNonEmptyStr(ident.TenantID, s.cfg.DefaultTenantID, "local"),
		Actor:        actor,
		ActorRole:    normRole,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Outcome:      outcome,
		ErrorCode:    errCode,
		Metadata:     meta,
		RecordedAt:   time.Now().UTC(),
	})
	if err != nil && s.audit.StrictCompliance() {
		var ce *cloud.CloudError
		if errors.As(err, &ce) {
			writeJSONError(w, ce.HTTPStatus, ce.Code, ce.Message)
		} else {
			writeJSONError(w, http.StatusServiceUnavailable, cloud.ErrCodeAuditUnavailable, err.Error())
		}
		return false
	}
	return true
}

func (s *Server) routeAuthenticatedAPI(w http.ResponseWriter, r *http.Request, ident cloud.TenantIdentity) {
	path := r.URL.Path
	switch {
	case path == "/api/v1/runs" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermRead) {
			return
		}
		s.handleListRuns(w, r)
	case path == "/api/v1/runs" && r.Method == http.MethodPost:
		if !s.studioAuthorize(w, ident, cloud.PermRunsWrite) {
			return
		}
		s.handleCreateRun(w, r, ident)
	case strings.HasPrefix(path, "/api/v1/runs/"):
		if !s.studioAuthorize(w, ident, cloud.PermRead) {
			return
		}
		s.handleRunSubroute(w, r)
	case path == "/api/v1/approvals/lead-queue" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermRead) {
			return
		}
		s.handleLeadQueue(w, r, ident)
	case path == "/api/v1/approvals" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermRead) {
			return
		}
		s.handleListApprovals(w, r)
	case strings.HasPrefix(path, "/api/v1/approvals/") && strings.HasSuffix(path, "/escalate") && r.Method == http.MethodPost:
		if !s.studioAuthorize(w, ident, cloud.PermHealEscalate) {
			return
		}
		s.handleEscalateApproval(w, r, ident)
	case strings.HasPrefix(path, "/api/v1/approvals/") && strings.HasSuffix(path, "/decide") && r.Method == http.MethodPost:
		if !s.studioAuthorize(w, ident, cloud.PermHealApproveLocator) {
			return
		}
		s.handleDecideApproval(w, r, ident)
	case path == "/api/v1/recorder/steps" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermRead) {
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"recording": s.tap.Recording(),
			"steps":     s.tap.Steps(),
		})
	case path == "/api/v1/recorder/steps" && r.Method == http.MethodDelete:
		if !s.studioAuthorize(w, ident, cloud.PermTestsWrite) {
			return
		}
		s.tap.Reset()
		writeJSONResponse(w, http.StatusOK, map[string]any{"cleared": true})
	case path == "/api/v1/recorder/recording" && r.Method == http.MethodPost:
		if !s.studioAuthorize(w, ident, cloud.PermTestsWrite) {
			return
		}
		s.handleToggleRecording(w, r)
	case path == "/api/v1/specs" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermRead) {
			return
		}
		s.handleSpecsGet(w, r)
	case path == "/api/v1/specs" && r.Method == http.MethodPut:
		if !s.studioAuthorize(w, ident, cloud.PermTestsWrite) {
			return
		}
		s.handleSpecsPut(w, r, ident)
	case path == "/api/v1/generate" && r.Method == http.MethodPost:
		if !s.studioAuthorize(w, ident, cloud.PermTestsWrite) {
			return
		}
		s.handleGenerate(w, r)
	case path == "/api/v1/explore" && r.Method == http.MethodPost:
		if !s.studioAuthorize(w, ident, cloud.PermTestsWrite) {
			return
		}
		s.handleExplore(w, r)
	case path == "/api/v1/integrations/bugs" && r.Method == http.MethodPost:
		if !s.studioAuthorize(w, ident, cloud.PermIntegrationsWrite) {
			return
		}
		s.handleCreateBug(w, r)
	case path == "/api/v1/coverage" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermRead) {
			return
		}
		s.handleCoverage(w, r)
	case path == "/api/v1/analytics/trends" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermRead) {
			return
		}
		s.handleAnalyticsTrends(w, r, ident)
	case path == "/api/v1/audit/events" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermAuditRead) {
			return
		}
		events, err := s.audit.ListTenant(r.Context(), firstNonEmptyStr(ident.TenantID, s.cfg.DefaultTenantID, "local"))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "ASY-AUD-ERR", err.Error())
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]any{"events": events, "strictCompliance": s.audit.StrictCompliance()})
	case path == "/api/v1/audit/verify" && r.Method == http.MethodGet:
		if !s.studioAuthorize(w, ident, cloud.PermAuditRead) {
			return
		}
		rep, err := s.audit.Verify(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "ASY-AUD-ERR", err.Error())
			return
		}
		writeJSONResponse(w, http.StatusOK, rep)
	case path == "/api/v1/release-signoff" && r.Method == http.MethodPost:
		if !s.studioAuthorize(w, ident, cloud.PermSignOffExport) {
			_ = s.studioRecordAudit(r.Context(), w, ident, "RELEASE_SIGNOFF_DENIED", "release_signoff", "", "DENIED", cloud.ErrCodeRoleDenied, nil)
			return
		}
		s.handleReleaseSignOff(w, r, ident)
	default:
		writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", "unknown Studio API route")
	}
}

func (s *Server) handleListRuns(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	runs := make([]*RunRecord, 0, len(s.runOrder))
	for i := len(s.runOrder) - 1; i >= 0; i-- {
		if rec, ok := s.runs[s.runOrder[i]]; ok {
			runs = append(runs, rec)
		}
	}
	s.mu.RUnlock()
	writeJSONResponse(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request, ident cloud.TenantIdentity) {
	var body struct {
		SpecPath  string `json:"specPath"`
		BaseURL   string `json:"baseUrl"`
		SkipSoft  bool   `json:"skipSoft"`
		Triage    bool   `json:"triage"`
		HealDraft bool   `json:"healDraft"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "invalid run request JSON")
		return
	}
	if strings.TrimSpace(body.SpecPath) == "" {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "specPath is required")
		return
	}
	if s.cfg.RunnerFactory == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "ASY-DRV-INFRA", "runner factory not configured")
		return
	}

	resolvedPath, ok := s.resolveSafeWorkPath(body.SpecPath)
	if !ok {
		writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "specPath escapes workspace directory")
		return
	}

	sp, err := spec.LoadFile(resolvedPath)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-SCHEMA-001", err.Error())
		return
	}
	if verrs := spec.Validate(sp); len(verrs) > 0 {
		writeJSONError(w, http.StatusBadRequest, "ASY-SCHEMA-001", verrs[0].Error())
		return
	}

	baseURL := strings.TrimSpace(body.BaseURL)
	if baseURL == "" {
		baseURL = s.cfg.BaseURL
	}
	runCfg := RunConfig{
		Driver:      sp.Driver,
		BaseURL:     baseURL,
		Timeout:     25 * time.Second,
		SessionID:   fmt.Sprintf("studio_%d", time.Now().UnixNano()),
		SpecFile:    resolvedPath,
		SkipSoft:    body.SkipSoft,
		EvidenceDir: s.cfg.EvidenceDir,
	}
	rnr, rErr := s.cfg.RunnerFactory(runCfg)
	if rErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "ASY-DRV-INFRA", rErr.Error())
		return
	}

	res, execErr := rnr.Execute(r.Context(), sp)
	if execErr != nil && res.FinalState == "" {
		res.FinalState = runner.StateAborted
		res.Error = execErr.Error()
	}
	if res.SpecFile == "" {
		res.SpecFile = resolvedPath
	}
	if res.TestID == "" {
		res.TestID = sp.ID
	}
	if res.RunID == "" {
		res.RunID = fmt.Sprintf("run_%d", time.Now().UnixNano())
	}

	var manifest *evidence.Manifest
	bundleDir := ""
	if res.EvidenceManifestPath != "" {
		bundleDir = filepath.Dir(res.EvidenceManifestPath)
		manifest, _ = evidence.LoadManifest(res.EvidenceManifestPath)
	} else {
		candidateDir := filepath.Join(s.cfg.EvidenceDir, res.RunID, res.TestID)
		if loaded, lErr := evidence.LoadManifest(filepath.Join(candidateDir, "evidence.manifest.json")); lErr == nil {
			bundleDir = candidateDir
			manifest = loaded
		}
	}

	rec := &RunRecord{
		RunID:         res.RunID,
		SpecFile:      resolvedPath,
		TestID:        res.TestID,
		BaseURL:       baseURL,
		BundleDir:     bundleDir,
		Result:        res,
		Manifest:      manifest,
		RecordedAtUTC: time.Now().UTC().Format(time.RFC3339),
	}

	if !res.Passed && res.FinalState == runner.StateFailRecord && (body.Triage || body.HealDraft) {
		tr := triage.NewTriager(s.cfg.TriageRouter)
		tReq := triage.TriageRequest{
			RunID:        res.RunID,
			TestID:       res.TestID,
			ErrorCode:    res.ErrorCode,
			ErrorMessage: res.Error,
			Origin:       baseURL,
			BundleDir:    bundleDir,
		}
		if bundleDir == "" {
			tReq.Context = &triage.BundleContext{
				RunID:        res.RunID,
				TestID:       res.TestID,
				ErrorCode:    res.ErrorCode,
				ErrorMessage: res.Error,
			}
		}
		if outcome, tErr := tr.Triage(r.Context(), tReq); tErr == nil {
			rec.Triage = map[string]triage.TriageOutcome{res.TestID: outcome}

			if body.HealDraft {
				healer := heal.NewHealer(s.cfg.HealRouter)
				propReq := heal.ProposeRequest{
					Spec:          sp,
					SpecFile:      resolvedPath,
					Origin:        baseURL,
					FailingStepID: findFailingStep(res),
					TriageReport:  outcome.Report,
					BundleDir:     bundleDir,
					BundleContext: tReq.Context,
				}
				draft := heal.HealDraft{
					SchemaVersion: heal.SchemaVersionDraftV1,
					RunID:         res.RunID,
					TestID:        res.TestID,
					SpecFile:      resolvedPath,
					BaseURL:       baseURL,
					FailingStepID: propReq.FailingStepID,
					Triage:        &outcome.Report,
					UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
				}
				propOut, hErr := healer.Propose(r.Context(), propReq)
				if hErr != nil {
					draft.Status = heal.StatusBlocked
					draft.BlockedReason = hErr.Error()
				} else {
					draft.Status = heal.StatusDraft
					draft.Proposal = &propOut.Proposal
					draft.Risk = &propOut.Risk
					draft.UnifiedDiff = propOut.UnifiedDiff
					draft.Source = propOut.Source
					draft.Provider = propOut.Provider
					draft.Model = propOut.Model
					draft.TokensIn = propOut.TokensIn
					draft.TokensOut = propOut.TokensOut
					draft.CostUSD = propOut.CostUSD
					draft.RetriesUsed = propOut.RetriesUsed
					if bundleDir != "" {
						_, _ = heal.SaveDraft(bundleDir, &draft)
					}
					appID := res.RunID + ":" + res.TestID
					rec.ApprovalID = appID
					s.RegisterApproval(&ApprovalItem{
						ID:        appID,
						RunID:     res.RunID,
						TestID:    res.TestID,
						BundleDir: bundleDir,
						Draft:     draft,
					})
				}
			}
		}
	}

	if !s.studioRecordAudit(r.Context(), w, ident, "RUN_VERDICT", "run", res.RunID, "ALLOWED", "", map[string]any{
		"testId":     res.TestID,
		"finalState": res.FinalState,
		"passed":     res.Passed,
	}) {
		return
	}
	s.RegisterRun(rec)
	writeJSONResponse(w, http.StatusOK, rec)
}

func (s *Server) handleRunSubroute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/runs/")
	parts := strings.SplitN(rest, "/", 3)
	runID := strings.TrimSpace(parts[0])
	if runID == "" {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "run id is required")
		return
	}

	rec := s.lookupRun(runID)

	if len(parts) == 1 && r.Method == http.MethodGet {
		if rec == nil {
			writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", "run not found")
			return
		}
		writeJSONResponse(w, http.StatusOK, rec)
		return
	}

	if len(parts) == 2 && parts[1] == "triage" && r.Method == http.MethodGet {
		if rec == nil {
			writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", "run not found")
			return
		}
		if len(rec.Triage) > 0 {
			writeJSONResponse(w, http.StatusOK, map[string]any{"runId": runID, "triage": rec.Triage})
			return
		}
		tr := triage.NewTriager(s.cfg.TriageRouter)
		tReq := triage.TriageRequest{
			RunID:        rec.RunID,
			TestID:       rec.TestID,
			ErrorCode:    rec.Result.ErrorCode,
			ErrorMessage: rec.Result.Error,
			Origin:       rec.BaseURL,
			BundleDir:    rec.BundleDir,
		}
		if rec.BundleDir == "" {
			tReq.Context = &triage.BundleContext{
				RunID:        rec.RunID,
				TestID:       rec.TestID,
				ErrorCode:    rec.Result.ErrorCode,
				ErrorMessage: rec.Result.Error,
			}
		}
		outcome, err := tr.Triage(r.Context(), tReq)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "ASY-TRIAGE-ERR", err.Error())
			return
		}
		s.mu.Lock()
		rec.Triage = map[string]triage.TriageOutcome{rec.TestID: outcome}
		s.mu.Unlock()
		writeJSONResponse(w, http.StatusOK, map[string]any{"runId": runID, "triage": rec.Triage})
		return
	}

	if len(parts) >= 3 && parts[1] == "evidence" && r.Method == http.MethodGet {
		if rec == nil || rec.BundleDir == "" {
			writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", "evidence bundle not found")
			return
		}
		rel := filepath.Clean(filepath.FromSlash(parts[2]))
		if rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "invalid evidence artifact path")
			return
		}
		full := filepath.Join(rec.BundleDir, rel)
		absBase, _ := filepath.Abs(rec.BundleDir)
		absTarget, _ := filepath.Abs(full)
		if absTarget != absBase && !strings.HasPrefix(absTarget, absBase+string(filepath.Separator)) {
			writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "evidence path escapes bundle root")
			return
		}
		http.ServeFile(w, r, full)
		return
	}

	writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", "unsupported run subroute")
}

func (s *Server) handleListApprovals(w http.ResponseWriter, _ *http.Request) {
	s.syncApprovalsFromEvidenceDir()
	s.mu.RLock()
	items := make([]ApprovalItem, 0, len(s.approval))
	for _, item := range s.approval {
		items = append(items, *item)
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	writeJSONResponse(w, http.StatusOK, map[string]any{"approvals": items})
}

func (s *Server) handleDecideApproval(w http.ResponseWriter, r *http.Request, ident cloud.TenantIdentity) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/approvals/")
	approvalID := strings.TrimSuffix(trimmed, "/decide")
	approvalID = strings.TrimSpace(approvalID)
	if approvalID == "" {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "approval id is required")
		return
	}

	var body struct {
		Decision   string `json:"decision"`
		Role       string `json:"role"`
		Comment    string `json:"comment"`
		OpenPR     bool   `json:"openPr,omitempty"`
		PRDryRun   bool   `json:"prDryRun,omitempty"`
		Repo       string `json:"repo,omitempty"`
		BaseBranch string `json:"baseBranch,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "invalid decision JSON body")
		return
	}
	decision := strings.ToUpper(strings.TrimSpace(body.Decision))
	if decision != "APPROVE" && decision != "REJECT" {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "decision must be APPROVE or REJECT")
		return
	}
	effectiveRole, okRole := cloud.ClampRole(ident.Role, body.Role)
	if !okRole {
		writeJSONError(w, http.StatusForbidden, heal.ErrCodeInvalidRole, fmt.Sprintf("invalid approver role %q", body.Role))
		return
	}
	if strings.TrimSpace(body.Role) == "" && strings.EqualFold(ident.Role, cloud.RoleAdmin) {
		effectiveRole = cloud.RoleAdmin
	}

	item := s.lookupApproval(approvalID)
	if item == nil || item.Draft.Proposal == nil {
		writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", "approval proposal not found")
		return
	}

	if decision == "REJECT" {
		if !s.studioRecordAudit(r.Context(), w, ident, "APPROVAL_REJECTED", "approval", approvalID, "ALLOWED", "", map[string]any{
			"role":    effectiveRole,
			"comment": strings.TrimSpace(body.Comment),
		}) {
			return
		}
		s.mu.Lock()
		item.Draft.Status = heal.StatusRejected
		item.Draft.Approval = &heal.ApprovalDecision{
			Approved:       false,
			HTTPStatus:     http.StatusOK,
			ApprovedByRole: effectiveRole,
			AuditReason:    strings.TrimSpace(body.Comment),
			Reason:         "rejected via Studio UI",
		}
		item.Draft.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if item.BundleDir != "" {
			_, _ = heal.SaveDraft(item.BundleDir, &item.Draft)
		}
		snapshot := *item
		s.mu.Unlock()
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"applied":  false,
			"decision": "REJECT",
			"approval": snapshot,
		})
		return
	}

	// Enforce ADR-007 & audit-log failed non-Lead EXPECTATION_CHANGE attempts BEFORE mutating spec/dry-run.
	preliminaryRisk := item.Draft.Risk
	requiresLead := item.Draft.Proposal.RequiresLeadApproval || item.Draft.Proposal.PatchType == heal.PatchExpectationChange
	if preliminaryRisk != nil && (preliminaryRisk.RequiresLeadApproval || preliminaryRisk.EffectivePatchType == heal.PatchExpectationChange) {
		requiresLead = true
	}
	if requiresLead && effectiveRole != cloud.RoleLead && effectiveRole != cloud.RoleAdmin {
		if !s.studioRecordAudit(r.Context(), w, ident, "APPROVAL_DENIED_LEAD_REQ", "approval", approvalID, "DENIED", heal.ErrCodeLeadRequired, map[string]any{
			"patchType":     item.Draft.Proposal.PatchType,
			"effectiveRole": effectiveRole,
			"comment":       strings.TrimSpace(body.Comment),
		}) {
			return
		}
		s.escalation.TrackAndNotify(r.Context(), firstNonEmptyStr(ident.TenantID, s.cfg.DefaultTenantID, "local"), cloud.ApprovalRecord{
			TenantID:             firstNonEmptyStr(ident.TenantID, s.cfg.DefaultTenantID, "local"),
			ApprovalID:           item.ID,
			RunID:                item.RunID,
			TestID:               item.TestID,
			SpecFile:             item.Draft.SpecFile,
			PatchType:            item.Draft.Proposal.PatchType,
			RequiresLeadApproval: true,
			Status:               item.Draft.Status,
			Draft:                item.Draft,
		}, firstNonEmptyStr(ident.Actor, effectiveRole), "Non-Lead approval blocked; escalated to QA Lead queue", nil)
		writeJSONResponse(w, http.StatusForbidden, map[string]any{
			"applied":   false,
			"errorCode": heal.ErrCodeLeadRequired,
			"error":     "EXPECTATION_CHANGE requires QA Lead approval; non-Lead rejected (ASY-AUTH-LEAD_REQ)",
			"approval":  *item,
		})
		return
	}

	if s.cfg.RunnerFactory == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "ASY-DRV-INFRA", "runner factory not configured for mandatory Dry-Run replay")
		return
	}
	dryDriver := ""
	if loadedSpec, lErr := spec.LoadFile(item.Draft.SpecFile); lErr == nil && loadedSpec != nil {
		dryDriver = loadedSpec.Driver
	}
	dryRunner, rErr := s.cfg.RunnerFactory(RunConfig{
		Driver:    dryDriver,
		BaseURL:   firstNonEmptyStr(item.Draft.BaseURL, s.cfg.BaseURL),
		Timeout:   25 * time.Second,
		SessionID: fmt.Sprintf("studio_dry_%d", time.Now().UnixNano()),
		SpecFile:  item.Draft.SpecFile,
		SkipSoft:  true,
	})
	if rErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "ASY-DRV-INFRA", rErr.Error())
		return
	}
	if s.audit != nil && s.audit.StrictCompliance() {
		if !s.studioRecordAudit(r.Context(), w, ident, "APPROVAL_APPLY_ATTEMPT", "approval", approvalID, "ALLOWED", "", map[string]any{
			"role":      effectiveRole,
			"patchType": item.Draft.Proposal.PatchType,
		}) {
			return
		}
	}

	applyRes, applyErr := heal.ApproveAndApply(r.Context(), heal.ApplyRequest{
		SpecPath:     item.Draft.SpecFile,
		Proposal:     *item.Draft.Proposal,
		ApproverRole: effectiveRole,
		AuditReason:  body.Comment,
		Runner:       dryRunner,
	})

	s.mu.Lock()
	item.Draft.Risk = &applyRes.Risk
	item.Draft.Approval = &applyRes.Approval
	if applyRes.DryRun.RunResult.TestID != "" || applyRes.DryRun.Error != "" {
		dr := applyRes.DryRun
		item.Draft.DryRun = &dr
	}
	if applyRes.UnifiedDiff != "" {
		item.Draft.UnifiedDiff = applyRes.UnifiedDiff
	}
	item.Draft.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	if applyErr != nil {
		var appErr *heal.ApprovalError
		var dryErr *heal.DryRunError
		switch {
		case errors.As(applyErr, &appErr):
			if item.BundleDir != "" {
				_, _ = heal.SaveDraft(item.BundleDir, &item.Draft)
			}
			snapshot := *item
			s.mu.Unlock()
			_ = s.studioRecordAudit(r.Context(), w, ident, "APPROVAL_DENIED_LEAD_REQ", "approval", approvalID, "DENIED", appErr.Code, map[string]any{"role": effectiveRole})
			writeJSONResponse(w, appErr.HTTPStatus, map[string]any{
				"applied":   false,
				"errorCode": appErr.Code,
				"error":     appErr.Message,
				"approval":  snapshot,
			})
			return
		case errors.As(applyErr, &dryErr):
			item.Draft.Status = heal.StatusDryRunFailed
			if item.BundleDir != "" {
				_, _ = heal.SaveDraft(item.BundleDir, &item.Draft)
			}
			snapshot := *item
			s.mu.Unlock()
			writeJSONResponse(w, http.StatusConflict, map[string]any{
				"applied":   false,
				"errorCode": dryErr.Code,
				"error":     dryErr.Message,
				"approval":  snapshot,
			})
			return
		default:
			s.mu.Unlock()
			writeJSONError(w, http.StatusInternalServerError, "ASY-HEAL-ERR", applyErr.Error())
			return
		}
	}

	item.Draft.Status = heal.StatusApplied
	if item.BundleDir != "" {
		_, _ = heal.SaveDraft(item.BundleDir, &item.Draft)
	}
	snapshot := *item
	s.mu.Unlock()

	if !(s.audit != nil && s.audit.StrictCompliance()) {
		_ = s.studioRecordAudit(r.Context(), w, ident, "APPROVAL_APPROVED", "approval", approvalID, "ALLOWED", "", map[string]any{
			"role":      effectiveRole,
			"patchType": applyRes.Risk.EffectivePatchType,
			"comment":   strings.TrimSpace(body.Comment),
		})
	}

	respPayload := map[string]any{
		"applied":  true,
		"decision": "APPROVE",
		"result":   applyRes,
		"approval": snapshot,
	}

	if body.OpenPR || body.PRDryRun {
		patchedJSON, rErr := os.ReadFile(snapshot.Draft.SpecFile)
		if rErr != nil {
			writeJSONResponse(w, http.StatusInternalServerError, map[string]any{
				"applied":   true,
				"decision":  "APPROVE",
				"result":    applyRes,
				"approval":  snapshot,
				"errorCode": integrations.ErrCodeGitHubPR,
				"error":     fmt.Sprintf("read applied spec for PR: %v", rErr),
			})
			return
		}
		ghCfg := integrations.LoadGitHubPRConfigFromEnv(s.cfg.WorkDir, "")
		if s.cfg.GitHubPRConfig != nil {
			ghCfg = *s.cfg.GitHubPRConfig
		}
		if strings.TrimSpace(body.Repo) != "" {
			ghCfg.Repo = strings.TrimSpace(body.Repo)
		}
		if strings.TrimSpace(body.BaseBranch) != "" {
			ghCfg.BaseBranch = strings.TrimSpace(body.BaseBranch)
		}
		repoFilePath := snapshot.Draft.SpecFile
		if absWork, err1 := filepath.Abs(s.cfg.WorkDir); err1 == nil {
			if absSpec, err2 := filepath.Abs(snapshot.Draft.SpecFile); err2 == nil {
				if rel, err3 := filepath.Rel(absWork, absSpec); err3 == nil && !strings.HasPrefix(rel, "..") {
					repoFilePath = filepath.ToSlash(rel)
				}
			}
		}
		crops := integrations.CollectEvidenceCropPaths(snapshot.BundleDir, snapshot.Draft.FailingStepID)
		ghClient := integrations.NewGitHubPRClient(ghCfg, s.cfg.IntegrationsHTTPClient)
		prRes, prErr := ghClient.CreateHealPR(r.Context(), integrations.HealPRRequest{
			Draft:                 snapshot.Draft,
			PatchedSpecJSON:       patchedJSON,
			RepoFilePath:          repoFilePath,
			ApproverRole:          effectiveRole,
			AuditReason:           body.Comment,
			BaseBranch:            ghCfg.BaseBranch,
			EvidenceArtifactPaths: crops,
			DryRun:                body.PRDryRun,
		})
		if prErr != nil {
			status := http.StatusBadGateway
			errCode := integrations.ErrCodeGitHubPR
			var cfgErr *integrations.ConfigError
			var appErr *heal.ApprovalError
			switch {
			case errors.As(prErr, &appErr):
				status = appErr.HTTPStatus
				errCode = appErr.Code
			case errors.As(prErr, &cfgErr):
				status = http.StatusBadRequest
				errCode = cfgErr.Code
			}
			writeJSONResponse(w, status, map[string]any{
				"applied":   true,
				"decision":  "APPROVE",
				"result":    applyRes,
				"approval":  snapshot,
				"errorCode": errCode,
				"error":     prErr.Error(),
			})
			return
		}
		respPayload["pr"] = prRes
	}

	writeJSONResponse(w, http.StatusOK, respPayload)
}

func (s *Server) handleToggleRecording(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Recording bool `json:"recording"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "invalid recording JSON body")
		return
	}
	s.tap.SetRecording(body.Recording)
	writeJSONResponse(w, http.StatusOK, map[string]any{"recording": s.tap.Recording()})
}

func (s *Server) handleSpecsGet(w http.ResponseWriter, r *http.Request) {
	if p := strings.TrimSpace(r.URL.Query().Get("path")); p != "" {
		full, ok := s.resolveSafeWorkPath(p)
		if !ok {
			writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "spec path escapes workspace directory")
			return
		}
		raw, err := os.ReadFile(full)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", err.Error())
			return
		}
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"path":    p,
			"content": string(raw),
		})
		return
	}

	var files []string
	absWork, _ := filepath.Abs(s.cfg.WorkDir)
	_ = filepath.WalkDir(absWork, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == ".assay" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".assay.json") {
			if rel, relErr := filepath.Rel(absWork, path); relErr == nil {
				files = append(files, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	sort.Strings(files)
	writeJSONResponse(w, http.StatusOK, map[string]any{"specs": files})
}

func (s *Server) handleSpecsPut(w http.ResponseWriter, r *http.Request, ident cloud.TenantIdentity) {
	var body struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", err.Error())
		return
	}
	if err := json.Unmarshal(rawBody, &body); err != nil || strings.TrimSpace(body.Path) == "" {
		writeJSONError(w, http.StatusBadRequest, "ASY-SCHEMA-001", "path and content are required")
		return
	}
	full, ok := s.resolveSafeWorkPath(body.Path)
	if !ok {
		writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "spec path escapes workspace directory")
		return
	}

	var parsed spec.TestSpec
	if err := json.Unmarshal([]byte(body.Content), &parsed); err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-SCHEMA-001", err.Error())
		return
	}
	if verrs := spec.Validate(&parsed); len(verrs) > 0 {
		writeJSONResponse(w, http.StatusBadRequest, map[string]any{
			"errorCode": "ASY-SCHEMA-001",
			"error":     verrs[0].Error(),
			"errors":    verrs,
		})
		return
	}
	if !s.studioRecordAudit(r.Context(), w, ident, "TEST_MUTATION", "spec", body.Path, "ALLOWED", "", map[string]any{"testId": parsed.ID}) {
		return
	}

	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "ASY-STUDIO-IO", err.Error())
		return
	}
	formatted, _ := json.MarshalIndent(&parsed, "", "  ")
	formatted = append(formatted, '\n')
	if err := os.WriteFile(full, formatted, 0o644); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "ASY-STUDIO-IO", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"saved": true,
		"path":  body.Path,
		"id":    parsed.ID,
	})
}

type tapSnapshotAdapter struct {
	prov SnapshotProvider
}

func (a tapSnapshotAdapter) CaptureSnapshot(ctx context.Context, _ string) (string, []generate.SnapshotNode, error) {
	axNodes, err := a.prov.InteractiveSnapshot(ctx)
	if err != nil {
		return "", nil, err
	}
	out := make([]generate.SnapshotNode, 0, len(axNodes))
	for _, n := range axNodes {
		out = append(out, generate.SnapshotNode{
			Ref:         n.Ref,
			Role:        n.Role,
			Name:        n.Name,
			TestID:      n.TestID,
			Label:       n.Label,
			Placeholder: n.Placeholder,
			CSS:         n.CSS,
			Hint:        n.Hint,
			IsSecret:    n.IsSecret,
		})
	}
	return "", out, nil
}

func (s *Server) handleGenerate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		generate.Request
		SavePath   string   `json:"savePath,omitempty"`
		ImagePaths []string `json:"imagePaths,omitempty"`
		FigmaURL   string   `json:"figmaUrl,omitempty"`
		FigmaURLs  []string `json:"figmaUrls,omitempty"`
	}
	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 12<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, generate.ErrCodeInvalidImage, err.Error())
		return
	}
	if err := json.Unmarshal(rawBody, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "invalid generate request JSON")
		return
	}

	for _, imgPath := range body.ImagePaths {
		trimmed := strings.TrimSpace(imgPath)
		if trimmed == "" {
			continue
		}
		resolvedImg, ok := s.resolveSafeWorkPath(trimmed)
		if !ok {
			writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "imagePath escapes workspace directory")
			return
		}
		att, imgErr := model.LoadImageAttachment(resolvedImg, filepath.Base(resolvedImg), false)
		if imgErr != nil {
			writeJSONError(w, http.StatusBadRequest, generate.ErrCodeInvalidImage, imgErr.Error())
			return
		}
		body.Images = append(body.Images, att)
	}

	var figmaURLs []string
	if u := strings.TrimSpace(body.FigmaURL); u != "" {
		figmaURLs = append(figmaURLs, u)
	}
	for _, u := range body.FigmaURLs {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			figmaURLs = append(figmaURLs, trimmed)
		}
	}
	if len(figmaURLs) > 0 {
		figmaCfg := integrations.LoadFigmaConfigFromEnv("")
		if s.cfg.FigmaConfig != nil {
			figmaCfg = *s.cfg.FigmaConfig
		}
		figmaClient := integrations.NewFigmaClient(figmaCfg, s.cfg.IntegrationsHTTPClient)
		for _, rawFigmaURL := range figmaURLs {
			remaining := model.MaxImageAttachments - len(body.Images)
			if remaining <= 0 {
				writeJSONError(w, http.StatusBadRequest, generate.ErrCodeInvalidImage, fmt.Sprintf("exceeded max %d design image attachments", model.MaxImageAttachments))
				return
			}
			atts, _, fErr := figmaClient.FetchDesignAttachments(r.Context(), rawFigmaURL, remaining)
			if fErr != nil {
				var cfgErr *integrations.ConfigError
				if errors.As(fErr, &cfgErr) {
					writeJSONError(w, http.StatusBadRequest, cfgErr.Code, cfgErr.Message)
					return
				}
				writeJSONError(w, http.StatusBadGateway, integrations.ErrCodeGitHubPR, fErr.Error())
				return
			}
			body.Images = append(body.Images, atts...)
		}
	}

	savePath := strings.TrimSpace(body.SavePath)
	var absSavePath string
	if savePath != "" && !body.DraftOnly {
		resolved, ok := s.resolveSafeWorkPath(savePath)
		if !ok {
			writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "savePath escapes workspace directory")
			return
		}
		absSavePath = resolved
	}

	if strings.TrimSpace(body.URL) == "" {
		body.URL = s.cfg.BaseURL
	}

	var snapSource generate.SnapshotSource
	if len(body.SnapshotNodes) == 0 && strings.TrimSpace(body.RawSnapshot) == "" {
		if s.cfg.GenerateSnapshotSource != nil {
			snapSource = s.cfg.GenerateSnapshotSource
		} else if s.cfg.SnapshotProvider != nil {
			snapSource = tapSnapshotAdapter{prov: s.cfg.SnapshotProvider}
		}
	}

	gen := generate.NewGenerator(s.cfg.GenerateRouter, snapSource)
	res, genErr := gen.Generate(r.Context(), body.Request)
	if genErr != nil {
		var gErr *generate.Error
		if errors.As(genErr, &gErr) {
			status := http.StatusUnprocessableEntity
			if gErr.Code == generate.ErrCodeEmptyInput || gErr.Code == generate.ErrCodeInvalidImage {
				status = http.StatusBadRequest
			}
			writeJSONError(w, status, gErr.Code, gErr.Message)
			return
		}
		var capErr *model.CostCapError
		if errors.As(genErr, &capErr) {
			writeJSONError(w, http.StatusTooManyRequests, model.ErrCodeCostCap, capErr.Message)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "ASY-GEN-ERR", genErr.Error())
		return
	}

	type generateHTTPResponse struct {
		generate.Result
		Saved     bool   `json:"saved,omitempty"`
		SavedPath string `json:"savedPath,omitempty"`
	}
	resp := generateHTTPResponse{Result: res}

	if absSavePath != "" && !body.DraftOnly && res.Spec != nil {
		if err := os.MkdirAll(filepath.Dir(absSavePath), 0o755); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "ASY-STUDIO-IO", err.Error())
			return
		}
		if err := os.WriteFile(absSavePath, []byte(res.SpecJSON), 0o644); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "ASY-STUDIO-IO", err.Error())
			return
		}
		resp.Saved = true
		resp.SavedPath = savePath
	}

	writeJSONResponse(w, http.StatusOK, resp)
}

func (s *Server) handleExplore(w http.ResponseWriter, r *http.Request) {
	var body explore.Request
	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", err.Error())
		return
	}
	if err := json.Unmarshal(rawBody, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "invalid explore request JSON")
		return
	}

	if strings.TrimSpace(body.OutDir) != "" {
		resolvedOut, ok := s.resolveSafeWorkPath(body.OutDir)
		if !ok {
			writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "outDir escapes workspace directory")
			return
		}
		body.OutDir = resolvedOut
	}

	if strings.TrimSpace(body.StartURL) == "" {
		body.StartURL = s.cfg.BaseURL
	}
	body.CompileDrafts = true

	var drv explore.ExploreDriver
	if s.cfg.ExploreDriverFactory != nil {
		created, drvErr := s.cfg.ExploreDriverFactory()
		if drvErr != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "ASY-DRV-INFRA", drvErr.Error())
			return
		}
		drv = created
	} else {
		drv = driver.NewBrowserDriver()
	}

	exp := explore.NewExplorer(drv, s.cfg.ExploreRouter)
	res, expErr := exp.Explore(r.Context(), body)
	if expErr != nil {
		var pErr *driver.PolicyError
		if errors.As(expErr, &pErr) {
			code := pErr.Code
			if code == "" {
				code = driver.ErrCodeDriverPolicy
			}
			writeJSONError(w, http.StatusBadRequest, code, pErr.Message)
			return
		}
		var eErr *explore.Error
		if errors.As(expErr, &eErr) {
			writeJSONError(w, http.StatusBadRequest, eErr.Code, eErr.Message)
			return
		}
		var capErr *model.CostCapError
		if errors.As(expErr, &capErr) {
			writeJSONError(w, http.StatusTooManyRequests, model.ErrCodeCostCap, capErr.Message)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "ASY-EXPLORE-ERR", expErr.Error())
		return
	}

	writeJSONResponse(w, http.StatusOK, res)
}

func (s *Server) handleCreateBug(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RunID    string   `json:"runId"`
		Provider string   `json:"provider,omitempty"`
		DryRun   bool     `json:"dryRun,omitempty"`
		Labels   []string `json:"labels,omitempty"`
	}
	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", err.Error())
		return
	}
	if err := json.Unmarshal(rawBody, &body); err != nil || strings.TrimSpace(body.RunID) == "" {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "runId is required")
		return
	}

	rec := s.lookupRun(strings.TrimSpace(body.RunID))
	if rec == nil {
		writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", fmt.Sprintf("unknown runId %q", body.RunID))
		return
	}

	var triageRep *triage.Report
	if len(rec.Triage) > 0 {
		for _, outcome := range rec.Triage {
			cp := outcome.Report
			triageRep = &cp
			break
		}
	}

	failingStepID := ""
	for _, st := range rec.Result.Steps {
		if !st.Passed {
			failingStepID = st.StepID
			break
		}
	}

	cfg := integrations.LoadTrackerConfigFromEnv()
	if s.cfg.TrackerConfig != nil {
		cfg = *s.cfg.TrackerConfig
	}

	res, fileErr := integrations.FileBug(r.Context(), integrations.BugFilingRequest{
		Provider:      strings.TrimSpace(body.Provider),
		RunID:         rec.RunID,
		TestID:        rec.TestID,
		SpecFile:      rec.SpecFile,
		BaseURL:       rec.BaseURL,
		FailingStepID: failingStepID,
		ErrorCode:     rec.Result.ErrorCode,
		ErrorMessage:  rec.Result.Error,
		Triage:        triageRep,
		BundleDir:     rec.BundleDir,
		Labels:        body.Labels,
		DryRun:        body.DryRun,
	}, cfg, s.cfg.IntegrationsHTTPClient)
	if fileErr != nil {
		var cErr *integrations.ConfigError
		if errors.As(fileErr, &cErr) {
			writeJSONError(w, http.StatusBadRequest, cErr.Code, cErr.Message)
			return
		}
		writeJSONError(w, http.StatusBadGateway, "ASY-INT-ERR", fileErr.Error())
		return
	}

	writeJSONResponse(w, http.StatusOK, res)
}

func (s *Server) handleCoverage(w http.ResponseWriter, r *http.Request) {
	acFileParam := strings.TrimSpace(r.URL.Query().Get("acFile"))
	if acFileParam == "" {
		acFileParam = strings.TrimSpace(s.cfg.DefaultACFile)
	}

	var acFiles []string
	if acFileParam != "" {
		resolved, ok := s.resolveSafeWorkPath(acFileParam)
		if !ok {
			writeJSONError(w, http.StatusForbidden, "ASY-STUDIO-PATH", "acFile escapes workspace directory")
			return
		}
		acFiles = append(acFiles, resolved)
	}

	latestRuns := make(map[string]coverage.RunOutcome)
	s.mu.RLock()
	for _, runID := range s.runOrder {
		rec := s.runs[runID]
		if rec == nil || rec.TestID == "" {
			continue
		}
		recTime, _ := time.Parse(time.RFC3339, rec.RecordedAtUTC)
		latestRuns[rec.TestID] = coverage.RunOutcome{
			TestID:     rec.TestID,
			RunID:      rec.RunID,
			Passed:     rec.Result.Passed,
			RecordedAt: recTime,
		}
	}
	s.mu.RUnlock()

	eng := coverage.NewEngine(s.cfg.CoverageRouter)
	matrix, err := eng.Compute(r.Context(), coverage.Options{
		SpecDir:        s.cfg.WorkDir,
		ACFiles:        acFiles,
		FlakeStorePath: s.cfg.FlakeStorePath,
		LatestRuns:     latestRuns,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-COV-ERR", err.Error())
		return
	}

	s.syncApprovalsFromEvidenceDir()
	pendingApprovals := 0
	s.mu.RLock()
	for _, item := range s.approval {
		if item.Draft.Status == heal.StatusDraft || item.Draft.Status == heal.StatusDryRunPassed || item.Draft.Status == heal.StatusDryRunFailed {
			pendingApprovals++
		}
	}
	s.mu.RUnlock()

	type coverageHTTPResponse struct {
		coverage.Matrix
		Env              string `json:"env"`
		PendingApprovals int    `json:"pendingApprovals"`
		ACFile           string `json:"acFile,omitempty"`
	}
	writeJSONResponse(w, http.StatusOK, coverageHTTPResponse{
		Matrix:           matrix,
		Env:              s.cfg.EnvName,
		PendingApprovals: pendingApprovals,
		ACFile:           acFileParam,
	})
}

func (s *Server) resolveSafeWorkPath(p string) (string, bool) {
	absWork, err := filepath.Abs(s.cfg.WorkDir)
	if err != nil {
		return "", false
	}
	clean := filepath.Clean(p)
	candidate := clean
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(absWork, clean)
	}
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		return "", false
	}
	if absCand != absWork && !strings.HasPrefix(absCand, absWork+string(filepath.Separator)) {
		return "", false
	}
	return absCand, true
}

func (s *Server) lookupRun(runID string) *RunRecord {
	s.mu.RLock()
	rec := s.runs[runID]
	s.mu.RUnlock()
	if rec != nil {
		return rec
	}

	// Fall back to EvidenceDir/<runID>/*/evidence.manifest.json.
	matches, _ := filepath.Glob(filepath.Join(s.cfg.EvidenceDir, runID, "*", "evidence.manifest.json"))
	if len(matches) == 0 {
		return nil
	}
	m, err := evidence.LoadManifest(matches[0])
	if err != nil {
		return nil
	}
	loaded := &RunRecord{
		RunID:     m.RunID,
		TestID:    m.TestID,
		BundleDir: filepath.Dir(matches[0]),
		Manifest:  m,
		Result: runner.RunResult{
			RunID:                m.RunID,
			TestID:               m.TestID,
			EvidenceManifestPath: matches[0],
		},
	}
	s.RegisterRun(loaded)
	return loaded
}

func (s *Server) lookupApproval(id string) *ApprovalItem {
	s.mu.RLock()
	item := s.approval[id]
	s.mu.RUnlock()
	if item != nil {
		return item
	}
	s.syncApprovalsFromEvidenceDir()
	s.mu.RLock()
	item = s.approval[id]
	if item == nil {
		for _, candidate := range s.approval {
			if candidate.RunID == id {
				item = candidate
				break
			}
		}
	}
	s.mu.RUnlock()
	return item
}

func (s *Server) syncApprovalsFromEvidenceDir() {
	matches, _ := filepath.Glob(filepath.Join(s.cfg.EvidenceDir, "*", "*", heal.DraftFileName))
	for _, m := range matches {
		bundleDir := filepath.Dir(m)
		draft, err := heal.LoadDraft(bundleDir)
		if err != nil || draft == nil || draft.Proposal == nil {
			continue
		}
		id := draft.RunID + ":" + draft.TestID
		s.mu.Lock()
		if _, exists := s.approval[id]; !exists {
			s.approval[id] = &ApprovalItem{
				ID:        id,
				RunID:     draft.RunID,
				TestID:    draft.TestID,
				BundleDir: bundleDir,
				Draft:     *draft,
			}
		}
		s.mu.Unlock()
	}
}

func findFailingStep(res runner.RunResult) string {
	for _, st := range res.Steps {
		if !st.Passed {
			return st.StepID
		}
	}
	if len(res.Steps) > 0 {
		return res.Steps[len(res.Steps)-1].StepID
	}
	return ""
}

func (s *Server) handleAnalyticsTrends(w http.ResponseWriter, r *http.Request, ident cloud.TenantIdentity) {
	store := s.buildCloudAnalyticsStore(r.Context())
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	analyticsIdent := cloud.TenantIdentity{
		TenantID: firstNonEmptyStr(ident.TenantID, s.cfg.DefaultTenantID, "local"),
		Role:     firstNonEmptyStr(ident.Role, cloud.RoleAdmin),
		Actor:    firstNonEmptyStr(ident.Actor, "local-studio"),
	}
	rep, err := cloud.ComputeTrendAnalytics(r.Context(), store, analyticsIdent, r.URL.Query().Get("suiteId"), days, time.Now().UTC())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "ASY-STUDIO-ERR", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, rep)
}

func (s *Server) buildCloudAnalyticsStore(ctx context.Context) *cloud.MemoryStore {
	store := cloud.NewMemoryStore(triage.DefaultFlakeWindow)
	tenantID := firstNonEmptyStr(s.cfg.DefaultTenantID, "local")
	suiteID := "local-workspace"
	_, _ = store.UpsertSuite(ctx, cloud.SuiteRecord{
		TenantID: tenantID,
		SuiteID:  suiteID,
		Name:     firstNonEmptyStr(s.cfg.EnvName, "Local Workspace"),
		Env:      s.cfg.EnvName,
	})

	s.mu.RLock()
	for _, runID := range s.runOrder {
		rec := s.runs[runID]
		if rec == nil || rec.TestID == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339, rec.RecordedAtUTC)
		if err != nil {
			ts = time.Now().UTC()
		}
		_, _, _ = store.RecordRun(ctx, cloud.RunRecord{
			TenantID:   tenantID,
			RunID:      rec.RunID,
			SuiteID:    suiteID,
			TestID:     rec.TestID,
			SpecFile:   rec.SpecFile,
			Env:        s.cfg.EnvName,
			FinalState: string(rec.Result.FinalState),
			Passed:     rec.Result.Passed,
			LLMCalls:   rec.Result.LLMCalls,
			LLMCostUSD: rec.Result.LLMCostUSD,
			ErrorCode:  rec.Result.ErrorCode,
			DurationMS: rec.Result.DurationMS,
			RecordedAt: ts,
		})
	}
	for _, item := range s.approval {
		if item == nil || item.Draft.Proposal == nil {
			continue
		}
		role := ""
		actor := ""
		reason := ""
		if item.Draft.Approval != nil {
			role = item.Draft.Approval.ApprovedByRole
			reason = item.Draft.Approval.AuditReason
		}
		reqLead := item.Draft.Proposal.RequiresLeadApproval || item.Draft.Proposal.PatchType == heal.PatchExpectationChange
		if item.Draft.Risk != nil && (item.Draft.Risk.RequiresLeadApproval || item.Draft.Risk.EffectivePatchType == heal.PatchExpectationChange) {
			reqLead = true
		}
		_, _ = store.UpsertApproval(ctx, cloud.ApprovalRecord{
			TenantID:             tenantID,
			ApprovalID:           item.ID,
			RunID:                item.RunID,
			TestID:               item.TestID,
			SpecFile:             item.Draft.SpecFile,
			PatchType:            item.Draft.Proposal.PatchType,
			RequiresLeadApproval: reqLead,
			Status:               item.Draft.Status,
			ApprovedByRole:       role,
			ApprovedByActor:      actor,
			AuditReason:          reason,
			Draft:                item.Draft,
		})
	}
	s.mu.RUnlock()

	var acFiles []string
	if strings.TrimSpace(s.cfg.DefaultACFile) != "" {
		if resolved, ok := s.resolveSafeWorkPath(s.cfg.DefaultACFile); ok {
			acFiles = append(acFiles, resolved)
		}
	}
	eng := coverage.NewEngine(s.cfg.CoverageRouter)
	if mat, cErr := eng.Compute(ctx, coverage.Options{
		SpecDir:        s.cfg.WorkDir,
		ACFiles:        acFiles,
		FlakeStorePath: s.cfg.FlakeStorePath,
	}); cErr == nil {
		for _, ent := range mat.Entries {
			_, _ = store.UpsertAcceptanceCriterion(ctx, cloud.AcceptanceCriterionRecord{
				TenantID: tenantID,
				ACID:     ent.ACID,
				SuiteID:  suiteID,
				Title:    ent.Text,
				Status:   string(ent.Status),
			})
		}
	}
	return store
}

func (s *Server) handleLeadQueue(w http.ResponseWriter, _ *http.Request, ident cloud.TenantIdentity) {
	s.syncApprovalsFromEvidenceDir()
	tenantID := firstNonEmptyStr(ident.TenantID, s.cfg.DefaultTenantID, "local")
	var records []cloud.ApprovalRecord
	s.mu.RLock()
	for _, item := range s.approval {
		if item == nil || item.Draft.Proposal == nil {
			continue
		}
		reqLead := item.Draft.Proposal.RequiresLeadApproval || item.Draft.Proposal.PatchType == heal.PatchExpectationChange
		if item.Draft.Risk != nil && (item.Draft.Risk.RequiresLeadApproval || item.Draft.Risk.EffectivePatchType == heal.PatchExpectationChange) {
			reqLead = true
		}
		records = append(records, cloud.ApprovalRecord{
			TenantID:             tenantID,
			ApprovalID:           item.ID,
			RunID:                item.RunID,
			TestID:               item.TestID,
			SpecFile:             item.Draft.SpecFile,
			PatchType:            item.Draft.Proposal.PatchType,
			RequiresLeadApproval: reqLead,
			Status:               item.Draft.Status,
			Draft:                item.Draft,
		})
	}
	s.mu.RUnlock()
	queue := s.escalation.BuildQueue(tenantID, records)
	writeJSONResponse(w, http.StatusOK, map[string]any{"leadQueue": queue, "count": len(queue)})
}

func (s *Server) handleEscalateApproval(w http.ResponseWriter, r *http.Request, ident cloud.TenantIdentity) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/approvals/")
	approvalID := strings.TrimSpace(strings.TrimSuffix(trimmed, "/escalate"))
	item := s.lookupApproval(approvalID)
	if item == nil || item.Draft.Proposal == nil {
		writeJSONError(w, http.StatusNotFound, "ASY-STUDIO-NOT_FOUND", "approval proposal not found")
		return
	}
	var body struct {
		Reason          string `json:"reason"`
		SlackWebhookURL string `json:"slackWebhookUrl,omitempty"`
		TeamsWebhookURL string `json:"teamsWebhookUrl,omitempty"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body)
	}
	if !s.studioRecordAudit(r.Context(), w, ident, "APPROVAL_ESCALATED", "approval", approvalID, "ALLOWED", "", map[string]any{"reason": body.Reason}) {
		return
	}
	tenantID := firstNonEmptyStr(ident.TenantID, s.cfg.DefaultTenantID, "local")
	var override *cloud.EscalationWebhookConfig
	if body.SlackWebhookURL != "" || body.TeamsWebhookURL != "" {
		override = &cloud.EscalationWebhookConfig{
			SlackWebhookURL: body.SlackWebhookURL,
			TeamsWebhookURL: body.TeamsWebhookURL,
		}
	}
	esc := s.escalation.TrackAndNotify(r.Context(), tenantID, cloud.ApprovalRecord{
		TenantID:             tenantID,
		ApprovalID:           item.ID,
		RunID:                item.RunID,
		TestID:               item.TestID,
		SpecFile:             item.Draft.SpecFile,
		PatchType:            item.Draft.Proposal.PatchType,
		RequiresLeadApproval: true,
		Status:               item.Draft.Status,
		Draft:                item.Draft,
	}, firstNonEmptyStr(ident.Actor, ident.Role, "studio-user"), body.Reason, override)
	writeJSONResponse(w, http.StatusOK, map[string]any{"escalated": true, "escalation": esc})
}

func (s *Server) handleReleaseSignOff(w http.ResponseWriter, r *http.Request, ident cloud.TenantIdentity) {
	var req cloud.ReleaseSignOffRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "ASY-STUDIO-BAD_REQ", "invalid Release Sign-Off request JSON")
		return
	}
	store := s.buildCloudAnalyticsStore(r.Context())
	signIdent := ident
	signIdent.TenantID = firstNonEmptyStr(ident.TenantID, s.cfg.DefaultTenantID, "local")
	pack, err := s.signOff.GeneratePack(r.Context(), store, s.audit, signIdent, req)
	if err != nil {
		var ce *cloud.CloudError
		if errors.As(err, &ce) {
			writeJSONError(w, ce.HTTPStatus, ce.Code, ce.Message)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "ASY-STUDIO-ERR", err.Error())
		return
	}
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "pdf") {
		pdfBytes := cloud.RenderReleaseSignOffPDF(pack)
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="assay-signoff-%s.pdf"`, strings.ReplaceAll(pack.ReleaseTag, " ", "_")))
		w.Header().Set("X-Assay-Signoff-Id", pack.SignOffID)
		w.Header().Set("X-Assay-Signoff-SHA256", pack.ContentSHA256)
		w.Header().Set("X-Assay-Signoff-Signature", pack.Signature.SignatureB64)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pdfBytes)
		return
	}
	writeJSONResponse(w, http.StatusOK, pack)
}
