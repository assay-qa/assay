package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/integrations"
)

type coverageCLIReport struct {
	coverage.Matrix
	PushReport *integrations.CoveragePushReport `json:"pushReport,omitempty"`
}

func runCoverage(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("coverage", flag.ContinueOnError)
	fs.SetOutput(stderr)
	acFile := fs.String("ac-file", "", "Optional local JSON/Markdown/text Acceptance Criteria file path")
	specDir := fs.String("dir", ".", "Workspace directory holding *.assay.json specs")
	flakeStore := fs.String("flake-store", "", "Rolling FlakeRecord JSON or SQLite store path (.json/.db; defaults to <dir>/.assay/history.db if present, else flakes.json)")
	configPath := fs.String("config", "", "Optional assay.config.json path for ROLE-07 semantic gap mapping")
	syncRemote := fs.Bool("sync", false, "Sync remote Jira/Linear acceptance criteria via env credentials")
	pushRemote := fs.Bool("push", false, "Push computed AC coverage summary comments back to Jira/Linear tickets (non-fatal on outage)")
	pushProvider := fs.String("push-provider", "", "Target tracker for --push (jira|linear; auto-detected from env if omitted)")
	failUncovered := fs.Bool("fail-uncovered", false, "Exit non-zero (1) if any acceptance criteria are UNCOVERED")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "Usage: assay coverage [--ac-file <path>] [--dir <path>] [--flake-store <path>] [--config <path>] [--sync] [--push] [--push-provider jira|linear] [--fail-uncovered] [--json]")
		return ExitConfigOrInfra
	}

	router := deps.CoverageRouter
	if router == nil && strings.TrimSpace(*configPath) != "" {
		built, bErr := buildRouterFromConfigPath(*configPath)
		if bErr != nil {
			fmt.Fprintf(stderr, "coverage: %v\n", bErr)
			return ExitConfigOrInfra
		}
		router = built
	}

	var syncedACs []coverage.AcceptanceCriterion
	if *syncRemote {
		syncFn := deps.CoverageSync
		if syncFn == nil {
			syncFn = func(ctx context.Context) ([]coverage.AcceptanceCriterion, error) {
				return coverage.SyncFromEnv(ctx, nil)
			}
		}
		items, sErr := syncFn(context.Background())
		if sErr != nil {
			fmt.Fprintf(stderr, "coverage: sync: %v\n", sErr)
			return ExitConfigOrInfra
		}
		syncedACs = items
	}

	resolvedFlake := strings.TrimSpace(*flakeStore)
	if resolvedFlake == "" {
		dbCand := filepath.Join(strings.TrimSpace(*specDir), ".assay", "history.db")
		if _, err := os.Stat(dbCand); err == nil {
			resolvedFlake = dbCand
		} else {
			resolvedFlake = filepath.Join(strings.TrimSpace(*specDir), ".assay", "flakes.json")
		}
	}

	var acFiles []string
	if strings.TrimSpace(*acFile) != "" {
		acFiles = append(acFiles, strings.TrimSpace(*acFile))
	}

	eng := coverage.NewEngine(router)
	matrix, err := eng.Compute(context.Background(), coverage.Options{
		SpecDir:        strings.TrimSpace(*specDir),
		ACFiles:        acFiles,
		ACs:            syncedACs,
		FlakeStorePath: resolvedFlake,
	})
	if err != nil {
		fmt.Fprintf(stderr, "coverage: %v\n", err)
		return ExitConfigOrInfra
	}

	var pushRep *integrations.CoveragePushReport
	if *pushRemote {
		var rep integrations.CoveragePushReport
		if deps.CoveragePush != nil {
			rep = deps.CoveragePush(context.Background(), matrix, strings.TrimSpace(*pushProvider))
		} else {
			cfg := integrations.LoadTrackerConfigFromEnv()
			rep = integrations.PushCoverageToTracker(context.Background(), matrix, strings.TrimSpace(*pushProvider), cfg, deps.BugHTTPClient)
		}
		pushRep = &rep
		if len(rep.Warnings) > 0 {
			matrix.Warnings = append(matrix.Warnings, rep.Warnings...)
		}
	}

	if *jsonOut {
		if pushRep != nil {
			if code := writeJSON(stdout, coverageCLIReport{Matrix: matrix, PushReport: pushRep}); code != ExitOK {
				return code
			}
		} else if code := writeJSON(stdout, matrix); code != ExitOK {
			return code
		}
	} else {
		s := matrix.Summary
		fmt.Fprintf(stdout, "COVERAGE total=%d passing=%d failing=%d quarantined=%d partial=%d uncovered=%d coverage=%.1f%% meanFlake=%.1f%% mapper=%s cost=$%.4f\n",
			s.TotalACs, s.CoveredPassing, s.CoveredFailing, s.CoveredFlakyQuarantined, s.Partial, s.Uncovered,
			s.CoveragePct, s.MeanFlakeScore, matrix.MapperSource, matrix.CostUSD)
		for _, entry := range matrix.Entries {
			tests := "(none)"
			if len(entry.LinkedTests) > 0 {
				names := make([]string, 0, len(entry.LinkedTests))
				for _, lt := range entry.LinkedTests {
					names = append(names, lt.TestID)
				}
				tests = strings.Join(names, ", ")
			}
			fmt.Fprintf(stdout, "  %-16s %-26s run=%-11s flake=%5.1f%%  tests=%s\n",
				entry.ACID, entry.Status, entry.LastRunStatus, entry.MaxFlakeScore, tests)
		}
		if pushRep != nil {
			fmt.Fprintf(stdout, "  push (%s): created=%d updated=%d failed=%d\n", pushRep.Provider, pushRep.Pushed, pushRep.Updated, pushRep.Failed)
		}
		for _, w := range matrix.Warnings {
			fmt.Fprintf(stdout, "  warning: %s\n", w)
		}
	}

	if *failUncovered && matrix.Summary.Uncovered > 0 {
		return ExitTestFail
	}
	return ExitOK
}
