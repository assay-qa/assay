package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
	"github.com/assay-qa/assay/internal/verifier"
)

// RunConfig carries per-spec runtime options passed to RunnerFactory.
type RunConfig struct {
	BaseURL       string
	Headed        bool
	Timeout       time.Duration
	SessionID     string
	SpecFile      string
	SkipSoft      bool
	EvidenceDir   string
	BrowserBinary string
}

// RunReport aggregates deterministic execution results across one or more specs.
type RunReport struct {
	AllPassed        bool                 `json:"allPassed"`
	TotalSpecs       int                  `json:"totalSpecs"`
	PassedSpecs      int                  `json:"passedSpecs"`
	FailedSpecs      int                  `json:"failedSpecs"`
	AbortedSpecs     int                  `json:"abortedSpecs"`
	TotalLLMCalls    int                  `json:"totalLlmCalls"`
	TotalCostUSD     float64              `json:"totalCostUsd"`
	DurationMS       int64                `json:"durationMs"`
	Results          []runner.RunResult             `json:"results"`
	TriageResults    map[string]triage.TriageOutcome `json:"triageResults,omitempty"`
	ValidationErrors []ValidateFileResult           `json:"validationErrors,omitempty"`
}

func runSpecs(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("base-url", "", "Override base URL ({{BASE_URL}}) for specs")
	headed := fs.Bool("headed", false, "Run browser in headed mode")
	timeoutMS := fs.Int("timeout", 25000, "Default per-step timeout in milliseconds")
	session := fs.String("session", "", "Session ID prefix for browser isolation")
	skipSoft := fs.Bool("skip-soft", false, "Skip soft assertions during deterministic replay")
	evidenceDir := fs.String("evidence-dir", "", "Directory to write scrubbed Evidence Bundles (default disabled when empty)")
	triageOnFail := fs.Bool("triage", false, "Run ROLE-05 failure triage (with deterministic fallback) on failed specs")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI routing")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}

	patterns := fs.Args()
	if len(patterns) == 0 {
		fmt.Fprintln(stderr, "Usage: assay run [--base-url <url>] [--headed] [--timeout <ms>] [--session <id>] [--skip-soft] [--evidence-dir <dir>] [--triage] [--config <path>] [--json] <spec-or-glob...>")
		return ExitConfigOrInfra
	}

	files, err := expandSpecPaths(patterns)
	if err != nil {
		fmt.Fprintf(stderr, "expand spec paths: %v\n", err)
		return ExitConfigOrInfra
	}

	var browserBin string
	if deps.RunnerFactory == nil {
		resolved, lookErr := deps.LookPath("agent-browser")
		if lookErr != nil || resolved == "" {
			if *jsonOut {
				rep := RunReport{AllPassed: false}
				_ = writeJSON(stdout, rep)
			}
			fmt.Fprintln(stderr, "missing required driver: agent-browser not found on PATH (install: npm install -g agent-browser)")
			return ExitConfigOrInfra
		}
		browserBin = resolved
	}

	type loadedSpec struct {
		path string
		spec *spec.TestSpec
	}

	loaded := make([]loadedSpec, 0, len(files))
	var valErrs []ValidateFileResult

	for _, path := range files {
		s, loadErr := spec.LoadFile(path)
		if loadErr != nil {
			valErrs = append(valErrs, ValidateFileResult{
				File:   path,
				Valid:  false,
				Code:   "ASY-SCHEMA-001",
				Errors: []spec.ValidationError{{Path: "/", Message: loadErr.Error()}},
			})
			continue
		}
		if verrs := spec.Validate(s); len(verrs) > 0 {
			valErrs = append(valErrs, ValidateFileResult{
				File:   path,
				Valid:  false,
				Code:   "ASY-SCHEMA-001",
				Errors: verrs,
			})
			continue
		}
		loaded = append(loaded, loadedSpec{path: path, spec: s})
	}

	if len(valErrs) > 0 {
		rep := RunReport{
			AllPassed:        false,
			TotalSpecs:       len(files),
			ValidationErrors: valErrs,
		}
		if *jsonOut {
			_ = writeJSON(stdout, rep)
		} else {
			for _, vf := range valErrs {
				fmt.Fprintf(stderr, "FAIL  %s [%s]\n", vf.File, vf.Code)
				for _, e := range vf.Errors {
					fmt.Fprintf(stderr, "  - %s\n", e.Error())
				}
			}
		}
		return ExitConfigOrInfra
	}

	started := time.Now()
	report := RunReport{
		AllPassed:  true,
		TotalSpecs: len(loaded),
		Results:    make([]runner.RunResult, 0, len(loaded)),
	}

	factory := deps.RunnerFactory
	if factory == nil {
		factory = defaultBrowserRunnerFactory
	}

	stepTimeout := time.Duration(*timeoutMS) * time.Millisecond
	if stepTimeout <= 0 {
		stepTimeout = 25 * time.Second
	}

	for idx, item := range loaded {
		sid := buildSessionID(*session, idx, len(loaded))
		cfg := RunConfig{
			BaseURL:       strings.TrimSpace(*baseURL),
			Headed:        *headed,
			Timeout:       stepTimeout,
			SessionID:     sid,
			SpecFile:      item.path,
			SkipSoft:      *skipSoft,
			EvidenceDir:   strings.TrimSpace(*evidenceDir),
			BrowserBinary: browserBin,
		}
		r, rErr := factory(cfg)
		if rErr != nil {
			report.AllPassed = false
			report.AbortedSpecs++
			report.Results = append(report.Results, runner.RunResult{
				TestID:     item.spec.ID,
				SpecFile:   item.path,
				SessionID:  sid,
				FinalState: runner.StateAborted,
				ErrorCode:  "ASY-DRV-INFRA",
				Error:      rErr.Error(),
			})
			continue
		}

		res, execErr := r.Execute(context.Background(), item.spec)
		if res.SpecFile == "" {
			res.SpecFile = item.path
		}
		if execErr != nil && res.FinalState == "" {
			res.FinalState = runner.StateAborted
			res.Error = execErr.Error()
		}

		report.Results = append(report.Results, res)
		report.TotalLLMCalls += res.LLMCalls
		report.TotalCostUSD += res.LLMCostUSD

		if res.Passed {
			report.PassedSpecs++
		} else {
			report.AllPassed = false
			if res.FinalState == runner.StateAborted {
				report.AbortedSpecs++
			} else {
				report.FailedSpecs++
			}
		}
	}

	var triager *triage.Triager
	if *triageOnFail {
		router := deps.TriageRouter
		if router == nil && strings.TrimSpace(*configPath) != "" {
			cfg, cfgErr := model.LoadConfig(strings.TrimSpace(*configPath))
			if cfgErr != nil {
				fmt.Fprintf(stderr, "run: load model config: %v\n", cfgErr)
				return ExitConfigOrInfra
			}
			built, bErr := model.BuildRouterFromConfig(cfg)
			if bErr != nil {
				fmt.Fprintf(stderr, "run: build model router: %v\n", bErr)
				return ExitConfigOrInfra
			}
			router = built
		}
		triager = triage.NewTriager(router)
	}

	report.DurationMS = time.Since(started).Milliseconds()

	if triager != nil {
		for _, res := range report.Results {
			if res.Passed || res.FinalState != runner.StateFailRecord {
				continue
			}
			tReq := triage.TriageRequest{
				RunID:        res.RunID,
				TestID:       res.TestID,
				ErrorCode:    res.ErrorCode,
				ErrorMessage: res.Error,
				Origin:       strings.TrimSpace(*baseURL),
			}
			if res.EvidenceManifestPath != "" {
				tReq.BundleDir = filepath.Dir(res.EvidenceManifestPath)
			} else {
				tReq.Context = &triage.BundleContext{
					RunID:        res.RunID,
					TestID:       res.TestID,
					ErrorCode:    res.ErrorCode,
					ErrorMessage: res.Error,
				}
			}
			outcome, tErr := triager.Triage(context.Background(), tReq)
			if tErr != nil {
				continue
			}
			if report.TriageResults == nil {
				report.TriageResults = make(map[string]triage.TriageOutcome)
			}
			report.TriageResults[res.TestID] = outcome
			report.TotalCostUSD += outcome.CostUSD
			if outcome.TokensIn > 0 || outcome.TokensOut > 0 {
				report.TotalLLMCalls++
			}
		}
	}

	if *jsonOut {
		if code := writeJSON(stdout, report); code != ExitOK {
			return code
		}
	} else {
		for _, res := range report.Results {
			status := "PASS"
			outW := stdout
			if !res.Passed {
				status = "FAIL"
				if res.FinalState == runner.StateAborted {
					status = "ABORT"
				}
				outW = stderr
			}
			fmt.Fprintf(outW, "%-5s %s (%s) steps=%d/%d llm=%d cost=$%.4f (%dms)\n",
				status, res.TestID, res.SpecFile, res.StepsPassed, res.StepsTotal, res.LLMCalls, res.LLMCostUSD, res.DurationMS)
			if res.Error != "" {
				fmt.Fprintf(outW, "      [%s] %s\n", res.ErrorCode, res.Error)
			}
			if tr, ok := report.TriageResults[res.TestID]; ok {
				fmt.Fprintf(outW, "      triage=%s (conf=%.2f, %s): %s\n",
					tr.Report.Category, tr.Report.Confidence, tr.Source, tr.Report.Summary)
			}
		}
	}

	if report.AbortedSpecs > 0 {
		return ExitConfigOrInfra
	}
	if !report.AllPassed {
		return ExitTestFail
	}
	return ExitOK
}

func defaultBrowserRunnerFactory(cfg RunConfig) (runner.Runner, error) {
	drv := driver.NewBrowserDriver(
		driver.WithBinary(cfg.BrowserBinary),
		driver.WithHeaded(cfg.Headed),
		driver.WithDefaultTimeout(cfg.Timeout),
	)
	ver := verifier.NewHardVerifier(drv, verifier.HardOptions{})
	r := runner.NewDeterministicRunner(drv, ver, runner.Options{
		SessionID:      cfg.SessionID,
		SpecFile:       cfg.SpecFile,
		BaseURL:        cfg.BaseURL,
		Headed:         cfg.Headed,
		SkipSoft:       cfg.SkipSoft,
		EvidenceDir:    cfg.EvidenceDir,
		DefaultTimeout: cfg.Timeout,
	})
	return r, nil
}

func expandSpecPaths(patterns []string) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	for _, pat := range patterns {
		matches, err := filepath.Glob(pat)
		if err != nil {
			return nil, fmt.Errorf("invalid glob %q: %w", pat, err)
		}
		if len(matches) == 0 {
			if !seen[pat] {
				seen[pat] = true
				out = append(out, pat)
			}
			continue
		}
		sort.Strings(matches)
		for _, m := range matches {
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	return out, nil
}

func buildSessionID(prefix string, idx, total int) string {
	if prefix != "" {
		if total == 1 {
			return prefix
		}
		return fmt.Sprintf("%s_%d", prefix, idx+1)
	}
	return fmt.Sprintf("assay_%d_%d", time.Now().UnixNano(), idx+1)
}
