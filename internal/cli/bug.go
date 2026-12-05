package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/triage"
)

func runBug(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("bug", flag.ContinueOnError)
	fs.SetOutput(stderr)
	provider := fs.String("provider", "", "Issue tracker provider (jira|linear; auto-detected from env if omitted)")
	evidenceDir := fs.String("evidence-dir", filepath.Join(".assay", "evidence"), "Base evidence directory when resolving <run-id>")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI ROLE-05 triage")
	dryRun := fs.Bool("dry-run", false, "Preview scrubbed bug payload without creating a remote ticket")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: assay bug [--provider jira|linear] [--evidence-dir <dir>] [--config <path>] [--dry-run] [--json] <run-id-or-bundle-dir>")
		return ExitConfigOrInfra
	}
	target := strings.TrimSpace(fs.Arg(0))

	bundleDirs, err := resolveTriageBundles(*evidenceDir, target)
	if err != nil {
		fmt.Fprintf(stderr, "bug: %v\n", err)
		return ExitConfigOrInfra
	}
	bundleDir := bundleDirs[0]

	bctx, _, loadErr := triage.LoadBundleContext(bundleDir)
	if loadErr != nil {
		fmt.Fprintf(stderr, "bug: load bundle %s: %v\n", bundleDir, loadErr)
		return ExitConfigOrInfra
	}
	meta, _ := loadRunBundleMeta(bundleDir)

	var triageReport *triage.Report
	if draft, dErr := heal.LoadDraft(bundleDir); dErr == nil && draft.Triage != nil {
		trCopy := *draft.Triage
		triageReport = &trCopy
	} else {
		router := deps.TriageRouter
		if router == nil && strings.TrimSpace(*configPath) != "" {
			built, bErr := buildRouterFromConfigPath(*configPath)
			if bErr != nil {
				fmt.Fprintf(stderr, "bug: %v\n", bErr)
				return ExitConfigOrInfra
			}
			router = built
		}
		triager := triage.NewTriager(router)
		outcome, tErr := triager.Triage(context.Background(), triage.TriageRequest{
			RunID:        bctx.RunID,
			TestID:       bctx.TestID,
			ErrorCode:    firstNonEmpty(bctx.ErrorCode, meta.ErrorCode),
			ErrorMessage: firstNonEmpty(bctx.ErrorMessage, meta.Error),
			Origin:       meta.BaseURL,
			BundleDir:    bundleDir,
			Context:      &bctx,
		})
		if tErr == nil {
			trCopy := outcome.Report
			triageReport = &trCopy
		}
	}

	cfg := integrations.LoadTrackerConfigFromEnv()
	res, fileErr := integrations.FileBug(context.Background(), integrations.BugFilingRequest{
		Provider:      strings.TrimSpace(*provider),
		RunID:         firstNonEmpty(bctx.RunID, meta.RunID),
		TestID:        firstNonEmpty(bctx.TestID, meta.TestID),
		SpecFile:      meta.SpecFile,
		BaseURL:       meta.BaseURL,
		FailingStepID: meta.FailingStepID,
		ErrorCode:     firstNonEmpty(bctx.ErrorCode, meta.ErrorCode),
		ErrorMessage:  firstNonEmpty(bctx.ErrorMessage, meta.Error),
		Triage:        triageReport,
		Bundle:        &bctx,
		BundleDir:     bundleDir,
		DryRun:        *dryRun,
	}, cfg, deps.BugHTTPClient)
	if fileErr != nil {
		fmt.Fprintf(stderr, "bug: %v\n", fileErr)
		return ExitConfigOrInfra
	}

	if *jsonOut {
		return writeJSON(stdout, res)
	}
	if res.DryRun {
		fmt.Fprintf(stdout, "DRY-RUN BUG [%s] %s\nRepro: %s\n", strings.ToUpper(res.Provider), res.Draft.Title, res.Draft.ReproCommand)
		return ExitOK
	}
	fmt.Fprintf(stdout, "CREATED %s [%s] %s (%s)\n", res.IssueKey, strings.ToUpper(res.Provider), res.Draft.Title, res.IssueURL)
	return ExitOK
}

func collectSlackEvents(report RunReport, env, baseURL string, newlyQuarantined map[string]float64) []integrations.SlackAlertEvent {
	var events []integrations.SlackAlertEvent
	for _, res := range report.Results {
		stepID := findFailingStepID(res)
		repro := "assay run " + firstNonEmpty(res.SpecFile, res.TestID+".assay.json")
		if baseURL != "" {
			repro += " --base-url " + baseURL
		}
		if stepID != "" {
			repro += " --step " + stepID
		}

		if !res.Passed {
			cat := ""
			sum := res.Error
			if tr, ok := report.TriageResults[res.TestID]; ok {
				cat = string(tr.Report.Category)
				if strings.TrimSpace(tr.Report.Summary) != "" {
					sum = tr.Report.Summary
				}
			}
			events = append(events, integrations.SlackAlertEvent{
				Kind:         integrations.AlertKindFailure,
				TestID:       res.TestID,
				RunID:        res.RunID,
				StepID:       stepID,
				ErrorCode:    res.ErrorCode,
				Category:     cat,
				Summary:      sum,
				Env:          env,
				ReproCommand: repro,
			})
		}

		if score, ok := newlyQuarantined[res.TestID]; ok {
			events = append(events, integrations.SlackAlertEvent{
				Kind:       integrations.AlertKindQuarantine,
				TestID:     res.TestID,
				RunID:      res.RunID,
				ErrorCode:  res.ErrorCode,
				Summary:    fmt.Sprintf("Test %s crossed quarantine threshold (flakeScore=%.1f%%)", res.TestID, score),
				Env:        env,
				FlakeScore: score,
			})
		}
	}

	var draftIDs []string
	for testID, hd := range report.HealDrafts {
		if hd.Risk != nil && hd.Risk.RequiresLeadApproval {
			draftIDs = append(draftIDs, testID)
		}
	}
	sort.Strings(draftIDs)
	for _, testID := range draftIDs {
		hd := report.HealDrafts[testID]
		events = append(events, integrations.SlackAlertEvent{
			Kind:       integrations.AlertKindLeadApproval,
			TestID:     hd.TestID,
			RunID:      hd.RunID,
			StepID:     hd.FailingStepID,
			Category:   string(hd.Risk.EffectivePatchType),
			Summary:    firstNonEmpty(hd.Risk.Reason, "Self-heal expectation patch requires Lead approval"),
			Env:        env,
			ApprovalID: hd.RunID + "/" + hd.TestID,
		})
	}
	return events
}
