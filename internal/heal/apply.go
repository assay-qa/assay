package heal

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
)

const (
	// DraftFileName stores the persisted HealDraft inside an Evidence Bundle directory.
	DraftFileName = "heal-draft.json"
	// DiffFileName stores the unified Git diff preview alongside heal-draft.json.
	DiffFileName = "heal.diff"
)

// ApplyRequest configures ADR-007 approval verification, mandatory Dry-Run replay, and atomic spec commit.
type ApplyRequest struct {
	SpecPath     string
	Proposal     Proposal
	ApproverRole string
	AuditReason  string
	Runner       runner.Runner
}

// ApplyResult records the risk assessment, human approval decision, Dry-Run verdict, and atomic write status.
type ApplyResult struct {
	Risk        RiskAssessment   `json:"risk"`
	Approval    ApprovalDecision `json:"approval"`
	DryRun      DryRunResult     `json:"dryRun"`
	UnifiedDiff string           `json:"unifiedDiff"`
	Applied     bool             `json:"applied"`
	SpecPath    string           `json:"specPath"`
}

// DryRunReplay executes patchedSpec deterministically ($0 LLM) and requires exit 0 with 0 LLM calls.
func DryRunReplay(ctx context.Context, patchedSpec *spec.TestSpec, r runner.Runner) (DryRunResult, error) {
	if patchedSpec == nil {
		return DryRunResult{ExitCode: 2, Error: "patched spec cannot be nil"}, &DryRunError{
			Code:    ErrCodeDryRunFailed,
			Message: "patched spec cannot be nil",
		}
	}
	if verrs := spec.Validate(patchedSpec); len(verrs) > 0 {
		msg := fmt.Sprintf("patched spec validation failed: %s", verrs[0].Error())
		return DryRunResult{ExitCode: 2, Error: msg}, &DryRunError{
			Code:    ErrCodeDryRunFailed,
			Message: msg,
		}
	}
	if r == nil {
		msg := "dry-run replay runner cannot be nil"
		return DryRunResult{ExitCode: 2, Error: msg}, &DryRunError{
			Code:    ErrCodeDryRunFailed,
			Message: msg,
		}
	}

	res, err := r.Execute(ctx, patchedSpec)
	if err != nil {
		msg := fmt.Sprintf("dry-run execution error: %v", err)
		return DryRunResult{
			Passed:    false,
			ExitCode:  1,
			LLMCalls:  res.LLMCalls,
			RunResult: res,
			Error:     msg,
		}, &DryRunError{Code: ErrCodeDryRunFailed, Message: msg, RunResult: res}
	}
	if res.LLMCalls > 0 {
		msg := fmt.Sprintf("dry-run replay invoked %d LLM call(s); $0-LLM deterministic replay required", res.LLMCalls)
		return DryRunResult{
			Passed:    false,
			ExitCode:  1,
			LLMCalls:  res.LLMCalls,
			RunResult: res,
			Error:     msg,
		}, &DryRunError{Code: ErrCodeDryRunFailed, Message: msg, RunResult: res}
	}
	if !res.Passed || res.FinalState != runner.StatePassRecord {
		msg := res.Error
		if msg == "" {
			msg = fmt.Sprintf("dry-run replay ended in state %s", res.FinalState)
		}
		return DryRunResult{
			Passed:    false,
			ExitCode:  1,
			LLMCalls:  res.LLMCalls,
			RunResult: res,
			Error:     msg,
		}, &DryRunError{Code: ErrCodeDryRunFailed, Message: msg, RunResult: res}
	}

	return DryRunResult{
		Passed:    true,
		ExitCode:  0,
		LLMCalls:  0,
		RunResult: res,
	}, nil
}

// ApproveAndApply enforces ADR-007 two-tier RBAC approval and mandatory $0-LLM Dry-Run replay
// before atomically writing any changes to req.SpecPath.
func ApproveAndApply(ctx context.Context, req ApplyRequest) (ApplyResult, error) {
	if strings.TrimSpace(req.SpecPath) == "" {
		return ApplyResult{}, fmt.Errorf("spec path cannot be empty")
	}

	origSpec, err := spec.LoadFile(req.SpecPath)
	if err != nil {
		return ApplyResult{}, err
	}

	patchedSpec, patchedJSON, diff, err := ApplyJSONPatchToSpec(origSpec, req.Proposal.JSONPatchOps, filepath.Base(req.SpecPath))
	if err != nil {
		return ApplyResult{}, err
	}

	risk := ClassifyPatchRisk(req.Proposal.JSONPatchOps, req.Proposal.PatchType, origSpec, patchedSpec)
	decision := EvaluateApproval(req.ApproverRole, risk, req.AuditReason)
	if !decision.Approved {
		return ApplyResult{
			Risk:        risk,
			Approval:    decision,
			UnifiedDiff: diff,
			Applied:     false,
			SpecPath:    req.SpecPath,
		}, &ApprovalError{
			Code:       decision.ErrorCode,
			HTTPStatus: decision.HTTPStatus,
			Message:    decision.Reason,
		}
	}

	dryRes, dryErr := DryRunReplay(ctx, patchedSpec, req.Runner)
	if dryErr != nil {
		return ApplyResult{
			Risk:        risk,
			Approval:    decision,
			DryRun:      dryRes,
			UnifiedDiff: diff,
			Applied:     false,
			SpecPath:    req.SpecPath,
		}, dryErr
	}

	perm := os.FileMode(0o644)
	if info, statErr := os.Stat(req.SpecPath); statErr == nil {
		perm = info.Mode().Perm()
	}
	if writeErr := writeFileAtomic(req.SpecPath, patchedJSON, perm); writeErr != nil {
		return ApplyResult{
			Risk:        risk,
			Approval:    decision,
			DryRun:      dryRes,
			UnifiedDiff: diff,
			Applied:     false,
			SpecPath:    req.SpecPath,
		}, writeErr
	}

	return ApplyResult{
		Risk:        risk,
		Approval:    decision,
		DryRun:      dryRes,
		UnifiedDiff: diff,
		Applied:     true,
		SpecPath:    req.SpecPath,
	}, nil
}

// SaveDraft atomically persists draft (heal-draft.json) and unified diff (heal.diff) into bundleDir.
func SaveDraft(bundleDir string, draft *HealDraft) (string, error) {
	if strings.TrimSpace(bundleDir) == "" {
		return "", fmt.Errorf("bundleDir cannot be empty")
	}
	if draft == nil {
		return "", fmt.Errorf("draft cannot be nil")
	}
	if draft.SchemaVersion == "" {
		draft.SchemaVersion = SchemaVersionDraftV1
	}

	data, err := json.MarshalIndent(draft, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal heal draft: %w", err)
	}
	data = append(data, '\n')

	draftPath := filepath.Join(bundleDir, DraftFileName)
	if err := writeFileAtomic(draftPath, data, 0o600); err != nil {
		return "", err
	}
	if strings.TrimSpace(draft.UnifiedDiff) != "" {
		diffText := draft.UnifiedDiff
		if !strings.HasSuffix(diffText, "\n") {
			diffText += "\n"
		}
		_ = writeFileAtomic(filepath.Join(bundleDir, DiffFileName), []byte(diffText), 0o600)
	}
	return draftPath, nil
}

// LoadDraft reads and decodes heal-draft.json from bundleDir.
func LoadDraft(bundleDir string) (*HealDraft, error) {
	draftPath := filepath.Join(bundleDir, DraftFileName)
	data, err := os.ReadFile(draftPath)
	if err != nil {
		return nil, err
	}
	var draft HealDraft
	if err := json.Unmarshal(data, &draft); err != nil {
		return nil, fmt.Errorf("decode %s: %w", draftPath, err)
	}
	return &draft, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-heal-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
