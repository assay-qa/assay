package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/triage"
)

// TriageBundleResult pairs one Evidence Bundle path with its TriageOutcome.
type TriageBundleResult struct {
	BundleDir string               `json:"bundleDir"`
	RunID     string               `json:"runId"`
	TestID    string               `json:"testId"`
	Outcome   triage.TriageOutcome `json:"outcome"`
}

// TriageCLIReport summarizes `assay triage` results across one or more bundles.
type TriageCLIReport struct {
	Target  string               `json:"target"`
	Results []TriageBundleResult `json:"results"`
}

func runTriage(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("triage", flag.ContinueOnError)
	fs.SetOutput(stderr)
	evidenceDir := fs.String("evidence-dir", filepath.Join(".assay", "evidence"), "Base evidence directory when resolving <run-id>")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI ROLE-05 routing")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: assay triage [--evidence-dir <dir>] [--config <path>] [--json] <run-id-or-bundle-dir>")
		return ExitConfigOrInfra
	}
	target := strings.TrimSpace(fs.Arg(0))

	bundleDirs, err := resolveTriageBundles(*evidenceDir, target)
	if err != nil {
		fmt.Fprintf(stderr, "triage: %v\n", err)
		return ExitConfigOrInfra
	}

	router := deps.TriageRouter
	if router == nil && strings.TrimSpace(*configPath) != "" {
		cfg, cfgErr := model.LoadConfig(strings.TrimSpace(*configPath))
		if cfgErr != nil {
			fmt.Fprintf(stderr, "triage: %v\n", cfgErr)
			return ExitConfigOrInfra
		}
		built, bErr := model.BuildRouterFromConfig(cfg)
		if bErr != nil {
			fmt.Fprintf(stderr, "triage: %v\n", bErr)
			return ExitConfigOrInfra
		}
		router = built
	}

	triager := triage.NewTriager(router)
	report := TriageCLIReport{
		Target:  target,
		Results: make([]TriageBundleResult, 0, len(bundleDirs)),
	}

	for _, dir := range bundleDirs {
		bctx, _, loadErr := triage.LoadBundleContext(dir)
		if loadErr != nil {
			fmt.Fprintf(stderr, "triage: load bundle %s: %v\n", dir, loadErr)
			return ExitConfigOrInfra
		}
		outcome, tErr := triager.Triage(context.Background(), triage.TriageRequest{
			RunID:     bctx.RunID,
			TestID:    bctx.TestID,
			BundleDir: dir,
			Context:   &bctx,
		})
		if tErr != nil {
			fmt.Fprintf(stderr, "triage: %v\n", tErr)
			return ExitConfigOrInfra
		}
		report.Results = append(report.Results, TriageBundleResult{
			BundleDir: dir,
			RunID:     bctx.RunID,
			TestID:    bctx.TestID,
			Outcome:   outcome,
		})
	}

	if *jsonOut {
		return writeJSON(stdout, report)
	}
	for _, r := range report.Results {
		fmt.Fprintf(stdout, "TRIAGE %s/%s [%s] category=%s conf=%.2f source=%s\n",
			r.RunID, r.TestID, r.BundleDir, r.Outcome.Report.Category, r.Outcome.Report.Confidence, r.Outcome.Source)
		fmt.Fprintf(stdout, "  summary: %s\n", r.Outcome.Report.Summary)
		fmt.Fprintf(stdout, "  cited:   %s\n", strings.Join(r.Outcome.Report.CitedEvidenceIDs, ", "))
		fmt.Fprintf(stdout, "  next:    %s\n", r.Outcome.Report.RecommendedNextAction)
	}
	return ExitOK
}

func resolveTriageBundles(evidenceDir, target string) ([]string, error) {
	if _, err := os.Stat(filepath.Join(target, "evidence.manifest.json")); err == nil {
		return []string{target}, nil
	}

	runRoot := filepath.Join(evidenceDir, target)
	if _, err := os.Stat(filepath.Join(runRoot, "evidence.manifest.json")); err == nil {
		return []string{runRoot}, nil
	}

	matches, err := filepath.Glob(filepath.Join(runRoot, "*", "evidence.manifest.json"))
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no evidence.manifest.json found for %q (checked %s)", target, runRoot)
	}
	dirs := make([]string, 0, len(matches))
	for _, m := range matches {
		dirs = append(dirs, filepath.Dir(m))
	}
	sort.Strings(dirs)
	return dirs, nil
}
