package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

const runMetaFileName = "run-meta.json"

// RunBundleMeta stores originating spec/run metadata inside an Evidence Bundle for downstream `assay heal`.
type RunBundleMeta struct {
	RunID         string `json:"runId"`
	TestID        string `json:"testId"`
	SpecFile      string `json:"specFile,omitempty"`
	BaseURL       string `json:"baseUrl,omitempty"`
	ErrorCode     string `json:"errorCode,omitempty"`
	Error         string `json:"error,omitempty"`
	FailingStepID string `json:"failingStepId,omitempty"`
}

// HealBundleResult captures the self-heal proposal, dry-run verdict, and approval/commit outcome for one bundle.
type HealBundleResult struct {
	BundleDir string         `json:"bundleDir"`
	Draft     heal.HealDraft `json:"draft"`
	Applied   bool           `json:"applied"`
	ErrorCode string         `json:"errorCode,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// HealCLIReport aggregates `assay heal` results across one or more Evidence Bundles.
type HealCLIReport struct {
	Target  string             `json:"target"`
	Results []HealBundleResult `json:"results"`
}

func runHeal(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("heal", flag.ContinueOnError)
	fs.SetOutput(stderr)
	evidenceDir := fs.String("evidence-dir", filepath.Join(".assay", "evidence"), "Base evidence directory when resolving <run-id>")
	specOverride := fs.String("spec", "", "Optional *.assay.json path overriding bundle metadata")
	baseURLOverride := fs.String("base-url", "", "Override base URL ({{BASE_URL}}) during Dry-Run deterministic replay")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI ROLE-05/ROLE-06 routing")
	dryRun := fs.Bool("dry-run", false, "Run mandatory $0-LLM Dry-Run deterministic replay without writing .assay.json")
	applyApproved := fs.Bool("apply-approved", false, "Enforce ADR-007 approval gate + Dry-Run replay, then write .assay.json atomically")
	approver := fs.String("approver", heal.ApproverAnalyst, "Human approver role (analyst|lead) when using --apply-approved")
	reason := fs.String("reason", "", "Optional audit reason recorded on approval")
	headed := fs.Bool("headed", false, "Run Dry-Run replay browser in headed mode")
	timeoutMS := fs.Int("timeout", 25000, "Default per-step timeout in milliseconds for Dry-Run replay")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: assay heal [--evidence-dir <dir>] [--spec <path>] [--base-url <url>] [--config <path>] [--dry-run] [--apply-approved] [--approver analyst|lead] [--reason <text>] [--headed] [--timeout <ms>] [--json] <run-id-or-bundle-dir>")
		return ExitConfigOrInfra
	}
	target := strings.TrimSpace(fs.Arg(0))

	bundleDirs, err := resolveTriageBundles(*evidenceDir, target)
	if err != nil {
		fmt.Fprintf(stderr, "heal: %v\n", err)
		return ExitConfigOrInfra
	}

	var sharedRouter *model.RoleRouter
	if strings.TrimSpace(*configPath) != "" && (deps.TriageRouter == nil || deps.HealRouter == nil) {
		built, bErr := buildRouterFromConfigPath(*configPath)
		if bErr != nil {
			fmt.Fprintf(stderr, "heal: %v\n", bErr)
			return ExitConfigOrInfra
		}
		sharedRouter = built
	}
	triageRouter := deps.TriageRouter
	if triageRouter == nil {
		triageRouter = sharedRouter
	}
	healRouter := deps.HealRouter
	if healRouter == nil {
		healRouter = sharedRouter
	}

	triager := triage.NewTriager(triageRouter)
	healer := heal.NewHealer(healRouter)

	factory := deps.RunnerFactory
	if factory == nil {
		factory = defaultRunnerFactory
	}

	stepTimeout := time.Duration(*timeoutMS) * time.Millisecond
	if stepTimeout <= 0 {
		stepTimeout = 25 * time.Second
	}

	report := HealCLIReport{
		Target:  target,
		Results: make([]HealBundleResult, 0, len(bundleDirs)),
	}
	exitCode := ExitOK
	escalate := func(code int) {
		if code == ExitConfigOrInfra || exitCode == ExitOK {
			exitCode = code
		}
	}

	for idx, dir := range bundleDirs {
		meta, _ := loadRunBundleMeta(dir)
		draft, _ := heal.LoadDraft(dir)

		specPath := firstNonEmpty(*specOverride, func() string {
			if draft != nil {
				return draft.SpecFile
			}
			return ""
		}(), meta.SpecFile)
		baseURL := firstNonEmpty(*baseURLOverride, func() string {
			if draft != nil {
				return draft.BaseURL
			}
			return ""
		}(), meta.BaseURL)

		if specPath == "" {
			fmt.Fprintf(stderr, "heal: unable to determine spec path for bundle %s (pass --spec)\n", dir)
			return ExitConfigOrInfra
		}
		origSpec, specErr := spec.LoadFile(specPath)
		if specErr != nil {
			fmt.Fprintf(stderr, "heal: %v\n", specErr)
			return ExitConfigOrInfra
		}

		var curDraft heal.HealDraft
		if draft != nil && draft.Proposal != nil {
			curDraft = *draft
			curDraft.SpecFile = specPath
			if baseURL != "" {
				curDraft.BaseURL = baseURL
			}
			patchedSpec, _, diff, patchErr := heal.ApplyJSONPatchToSpec(origSpec, curDraft.Proposal.JSONPatchOps, filepath.Base(specPath))
			if patchErr == nil {
				risk := heal.ClassifyPatchRisk(curDraft.Proposal.JSONPatchOps, curDraft.Proposal.PatchType, origSpec, patchedSpec)
				curDraft.Proposal.PatchType = risk.EffectivePatchType
				curDraft.Proposal.RequiresLeadApproval = risk.RequiresLeadApproval
				curDraft.Risk = &risk
				curDraft.UnifiedDiff = diff
			}
		} else {
			bctx, _, loadErr := triage.LoadBundleContext(dir)
			if loadErr != nil {
				fmt.Fprintf(stderr, "heal: load bundle %s: %v\n", dir, loadErr)
				return ExitConfigOrInfra
			}
			if bctx.ErrorCode == "" {
				bctx.ErrorCode = meta.ErrorCode
			}
			if bctx.ErrorMessage == "" {
				bctx.ErrorMessage = meta.Error
			}

			var triageRep triage.Report
			if draft != nil && draft.Triage != nil {
				triageRep = *draft.Triage
			} else {
				trOutcome, tErr := triager.Triage(context.Background(), triage.TriageRequest{
					RunID:        bctx.RunID,
					TestID:       bctx.TestID,
					ErrorCode:    bctx.ErrorCode,
					ErrorMessage: bctx.ErrorMessage,
					Origin:       baseURL,
					BundleDir:    dir,
					Context:      &bctx,
				})
				if tErr != nil {
					fmt.Fprintf(stderr, "heal: triage %s: %v\n", dir, tErr)
					return ExitConfigOrInfra
				}
				triageRep = trOutcome.Report
			}

			curDraft = heal.HealDraft{
				SchemaVersion: heal.SchemaVersionDraftV1,
				RunID:         bctx.RunID,
				TestID:        bctx.TestID,
				SpecFile:      specPath,
				BaseURL:       baseURL,
				FailingStepID: meta.FailingStepID,
				Triage:        &triageRep,
				UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
			}

			propOut, hErr := healer.Propose(context.Background(), heal.ProposeRequest{
				Spec:          origSpec,
				SpecFile:      specPath,
				Origin:        baseURL,
				FailingStepID: meta.FailingStepID,
				TriageReport:  triageRep,
				BundleDir:     dir,
				BundleContext: &bctx,
			})
			if hErr != nil {
				curDraft.Status = heal.StatusBlocked
				curDraft.BlockedReason = hErr.Error()
				_, _ = heal.SaveDraft(dir, &curDraft)
				code := heal.ErrCodeHealBlocked
				var blocked *heal.BlockedError
				if errors.As(hErr, &blocked) {
					code = blocked.Code
					escalate(ExitTestFail)
				} else {
					escalate(ExitConfigOrInfra)
				}
				report.Results = append(report.Results, HealBundleResult{
					BundleDir: dir,
					Draft:     curDraft,
					ErrorCode: code,
					Error:     hErr.Error(),
				})
				continue
			}

			curDraft.Status = heal.StatusDraft
			curDraft.FailingStepID = propOut.Proposal.StepID
			curDraft.Proposal = &propOut.Proposal
			curDraft.Risk = &propOut.Risk
			curDraft.UnifiedDiff = propOut.UnifiedDiff
			curDraft.Source = propOut.Source
			curDraft.Provider = propOut.Provider
			curDraft.Model = propOut.Model
			curDraft.TokensIn = propOut.TokensIn
			curDraft.TokensOut = propOut.TokensOut
			curDraft.CostUSD = propOut.CostUSD
			curDraft.RetriesUsed = propOut.RetriesUsed
		}

		resEntry := HealBundleResult{
			BundleDir: dir,
		}

		if *applyApproved {
			r, rErr := buildHealDryRunRunner(deps, factory, origSpec.Driver, RunConfig{
				Driver:    origSpec.Driver,
				BaseURL:   baseURL,
				Headed:    *headed,
				Timeout:   stepTimeout,
				SessionID: fmt.Sprintf("assay_heal_%d_%d", time.Now().UnixNano(), idx+1),
				SpecFile:  specPath,
			})
			if rErr != nil {
				fmt.Fprintf(stderr, "heal: construct dry-run runner: %v\n", rErr)
				return ExitConfigOrInfra
			}

			applyRes, applyErr := heal.ApproveAndApply(context.Background(), heal.ApplyRequest{
				SpecPath:     specPath,
				Proposal:     *curDraft.Proposal,
				ApproverRole: *approver,
				AuditReason:  *reason,
				Runner:       r,
			})
			curDraft.Risk = &applyRes.Risk
			curDraft.Approval = &applyRes.Approval
			if applyRes.DryRun.RunResult.TestID != "" || applyRes.DryRun.Error != "" {
				dr := applyRes.DryRun
				curDraft.DryRun = &dr
			}
			curDraft.UnifiedDiff = applyRes.UnifiedDiff
			curDraft.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

			if applyErr != nil {
				var appErr *heal.ApprovalError
				var dryErr *heal.DryRunError
				switch {
				case errors.As(applyErr, &appErr):
					curDraft.Status = heal.StatusRejected
					resEntry.ErrorCode = appErr.Code
					escalate(ExitConfigOrInfra)
				case errors.As(applyErr, &dryErr):
					curDraft.Status = heal.StatusDryRunFailed
					resEntry.ErrorCode = dryErr.Code
					escalate(ExitTestFail)
				default:
					escalate(ExitConfigOrInfra)
				}
				resEntry.Error = applyErr.Error()
			} else {
				curDraft.Status = heal.StatusApplied
				resEntry.Applied = true
			}
		} else if *dryRun {
			patchedSpec, _, diff, patchErr := heal.ApplyJSONPatchToSpec(origSpec, curDraft.Proposal.JSONPatchOps, filepath.Base(specPath))
			if patchErr != nil {
				resEntry.Error = patchErr.Error()
				escalate(ExitConfigOrInfra)
			} else {
				curDraft.UnifiedDiff = diff
				r, rErr := buildHealDryRunRunner(deps, factory, origSpec.Driver, RunConfig{
					Driver:    origSpec.Driver,
					BaseURL:   baseURL,
					Headed:    *headed,
					Timeout:   stepTimeout,
					SessionID: fmt.Sprintf("assay_heal_dry_%d_%d", time.Now().UnixNano(), idx+1),
					SpecFile:  specPath,
				})
				if rErr != nil {
					fmt.Fprintf(stderr, "heal: construct dry-run runner: %v\n", rErr)
					return ExitConfigOrInfra
				}
				dryRes, dryErr := heal.DryRunReplay(context.Background(), patchedSpec, r)
				curDraft.DryRun = &dryRes
				curDraft.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
				if dryErr != nil {
					curDraft.Status = heal.StatusDryRunFailed
					resEntry.ErrorCode = heal.ErrCodeDryRunFailed
					resEntry.Error = dryErr.Error()
					escalate(ExitTestFail)
				} else {
					curDraft.Status = heal.StatusDryRunPassed
				}
			}
		}

		_, _ = heal.SaveDraft(dir, &curDraft)
		resEntry.Draft = curDraft
		report.Results = append(report.Results, resEntry)
	}

	if *jsonOut {
		if code := writeJSON(stdout, report); code != ExitOK {
			return code
		}
		return exitCode
	}

	for _, r := range report.Results {
		outW := stdout
		if r.Error != "" {
			outW = stderr
		}
		fmt.Fprintf(outW, "HEAL %s/%s status=%s applied=%t\n", r.Draft.RunID, r.Draft.TestID, r.Draft.Status, r.Applied)
		if r.Draft.Risk != nil {
			fmt.Fprintf(outW, "  patchType=%s requiredApprover=%s\n", r.Draft.Risk.EffectivePatchType, r.Draft.Risk.RequiredRole)
		}
		if r.Error != "" {
			fmt.Fprintf(outW, "  error [%s]: %s\n", r.ErrorCode, r.Error)
		}
		if strings.TrimSpace(r.Draft.UnifiedDiff) != "" {
			fmt.Fprintf(stdout, "%s\n", strings.TrimRight(r.Draft.UnifiedDiff, "\n"))
		}
	}
	return exitCode
}

func buildHealDryRunRunner(deps Dependencies, factory RunnerFactory, drvKind string, cfg RunConfig) (runner.Runner, error) {
	if deps.RunnerFactory == nil {
		needsWeb, needsDesktop := driverRequirements(drvKind)
		browserBin, desktopBin, err := resolveDriverBinaries(deps.LookPath, needsWeb, needsDesktop)
		if err != nil {
			return nil, err
		}
		cfg.BrowserBinary = browserBin
		cfg.DesktopBinary = desktopBin
	}
	return buildDryRunRunner(factory, cfg)
}

func buildDryRunRunner(factory RunnerFactory, cfg RunConfig) (runner.Runner, error) {
	cfg.SkipSoft = true
	return factory(cfg)
}

func buildRouterFromConfigPath(configPath string) (*model.RoleRouter, error) {
	cfg, err := model.LoadConfig(strings.TrimSpace(configPath))
	if err != nil {
		return nil, err
	}
	return model.BuildRouterFromConfig(cfg)
}

func saveRunBundleMeta(bundleDir string, meta RunBundleMeta) error {
	if strings.TrimSpace(bundleDir) == "" {
		return nil
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(bundleDir, runMetaFileName), data, 0o600)
}

func loadRunBundleMeta(bundleDir string) (RunBundleMeta, error) {
	raw, err := os.ReadFile(filepath.Join(bundleDir, runMetaFileName))
	if err != nil {
		return RunBundleMeta{}, err
	}
	var meta RunBundleMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return RunBundleMeta{}, err
	}
	return meta, nil
}

func findFailingStepID(res runner.RunResult) string {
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
