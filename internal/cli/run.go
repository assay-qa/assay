package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/telemetry"
	"github.com/assay-qa/assay/internal/triage"
	"github.com/assay-qa/assay/internal/verifier"
	"github.com/assay-qa/assay/internal/version"
)

// SafeParallelCap is the recommended concurrency ceiling for 4-vCPU / 8 GB CI runners (UNV-02).
const SafeParallelCap = 4

// RunConfig carries per-spec runtime options passed to RunnerFactory.
type RunConfig struct {
	Driver         string
	Env            string
	BaseURL        string
	AllowedDomains []string
	ActionPolicy   *driver.ActionPolicy
	AuthStatePath  string
	BrowserProfile string
	AuthMode       string
	Headed         bool
	Timeout        time.Duration
	SessionID      string
	SpecFile       string
	SkipSoft       bool
	StrictSoft     bool
	EvidenceDir    string
	BrowserBinary    string
	DesktopBinary    string
	BrowserTransport string
	DesktopTransport string
	StopAtStep       string
	VerifierRouter *model.RoleRouter
	Tracer         *telemetry.Tracer
}

// RunReport aggregates deterministic execution results across one or more specs.
type RunReport struct {
	AllPassed              bool                            `json:"allPassed"`
	TotalSpecs             int                             `json:"totalSpecs"`
	PassedSpecs            int                             `json:"passedSpecs"`
	FlakyPassedSpecs       int                             `json:"flakyPassedSpecs,omitempty"`
	FailedSpecs            int                             `json:"failedSpecs"`
	NeedsReviewSpecs       int                             `json:"needsReviewSpecs,omitempty"`
	AbortedSpecs           int                             `json:"abortedSpecs"`
	QuarantinedFailedSpecs int                             `json:"quarantinedFailedSpecs,omitempty"`
	QuarantinedTests       []string                        `json:"quarantinedTests,omitempty"`
	ACCoveragePct          *float64                        `json:"acCoveragePct,omitempty"`
	ACCoveredCount         int                             `json:"acCoveredCount,omitempty"`
	ACTotalCount           int                             `json:"acTotalCount,omitempty"`
	TotalLLMCalls          int                             `json:"totalLlmCalls"`
	TotalCostUSD           float64                         `json:"totalCostUsd"`
	DurationMS             int64                           `json:"durationMs"`
	Warnings               []string                        `json:"warnings,omitempty"`
	Results          []runner.RunResult                `json:"results"`
	TriageResults    map[string]triage.TriageOutcome   `json:"triageResults,omitempty"`
	HealDrafts       map[string]heal.HealDraft         `json:"healDrafts,omitempty"`
	SlackAlerts      *integrations.SlackDispatchResult `json:"slackAlerts,omitempty"`
	TeamsAlerts      *integrations.TeamsDispatchResult `json:"teamsAlerts,omitempty"`
	ValidationErrors []ValidateFileResult              `json:"validationErrors,omitempty"`
}

func runSpecs(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	envName := fs.String("env", "", "Target execution environment (e.g. staging, preview, production)")
	baseURL := fs.String("base-url", "", "Override base URL ({{BASE_URL}}) for specs")
	allowedDomainsFlag := fs.String("allowed-domains", "", "Comma-separated domain allowlist (required for --env production)")
	actionPolicyFlag := fs.String("action-policy", "", "Action policy preset (read-only, production) or JSON file path")
	authStateFlag := fs.String("auth-state", "", "Optional encrypted auth state JSON path (--state); auto-overridden by vault authProfile when --allowed-domains is active")
	authModeFlag := fs.String("auth-mode", "", "Optional auth mode override (auto|auth-login|vault|state)")
	headed := fs.Bool("headed", false, "Run browser in headed mode")
	timeoutMS := fs.Int("timeout", 25000, "Default per-step timeout in milliseconds")
	session := fs.String("session", "", "Session ID prefix for browser isolation")
	stepTarget := fs.String("step", "", "Execute up to and verify the specified step number (1-based) or step ID")
	retries := fs.Int("retries", 0, "Number of test-level retries on failure (recovered runs are marked FLAKY_PASS)")
	skipSoft := fs.Bool("skip-soft", false, "Skip soft assertions during deterministic replay")
	strictSoft := fs.Bool("strict-soft", false, "Fail run with exit code 1 when any soft assertion resolves to NEEDS_REVIEW")
	evidenceDir := fs.String("evidence-dir", "", "Directory to write scrubbed Evidence Bundles (default disabled when empty)")
	parallel := fs.Int("parallel", 1, "Maximum concurrent spec executions in isolated browser sessions (UNV-02 safe CI cap: 4)")
	junitPath := fs.String("junit", "", "Write JUnit XML report to path")
	sarifPath := fs.String("sarif", "", "Write SARIF v2.1.0 JSON report to path")
	prSummaryPath := fs.String("pr-summary", "", "Write GitHub-flavored Markdown PR comment summary to path")
	acFilePath := fs.String("ac-file", "", "Optional local Acceptance Criteria file path for AC coverage reporting")
	flakeStorePath := fs.String("flake-store", "", "Rolling FlakeRecord JSON or SQLite store path (defaults to .assay/flakes.json when --allow-quarantined-pass is set)")
	historyDBPath := fs.String("history-db", "", "Local indexed SQLite run & flake history database path (e.g. .assay/history.db)")
	allowQuarantinedPass := fs.Bool("allow-quarantined-pass", false, "Return exit code 3 when only quarantined tests fail")
	triageOnFail := fs.Bool("triage", false, "Run ROLE-05 failure triage (with deterministic fallback) on failed specs")
	healDraft := fs.Bool("heal-draft", false, "Generate approval-gated ROLE-06 self-heal draft (never auto-applies) on UI_DRIFT failures")
	slackWebhook := fs.String("slack-webhook", "", "Optional Slack Incoming Webhook URL for deduplicated failure/quarantine/approval alerts")
	slackDedupeStore := fs.String("slack-dedupe-store", "", "Slack alert deduplication cache path (defaults to .assay/slack-dedupe.json)")
	teamsWebhook := fs.String("teams-webhook", "", "Optional MS Teams Incoming Webhook URL for deduplicated Adaptive Card alerts (also reads ASSAY_TEAMS_WEBHOOK)")
	teamsDedupeStore := fs.String("teams-dedupe-store", "", "MS Teams alert deduplication cache path (defaults to .assay/teams-dedupe.json)")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI routing")
	browserTransport := fs.String("browser-transport", strings.TrimSpace(os.Getenv("ASSAY_BROWSER_TRANSPORT")), "Optional browser polling transport override (cli|mcp)")
	desktopTransport := fs.String("desktop-transport", strings.TrimSpace(os.Getenv("ASSAY_DESKTOP_TRANSPORT")), "Optional desktop polling transport override (cli|ffi)")
	otelEndpoint := fs.String("otel-endpoint", "", "Optional OpenTelemetry OTLP/HTTP trace collector URL (also reads OTEL_EXPORTER_OTLP_ENDPOINT)")
	traceOut := fs.String("trace-out", "", "Optional path to write OpenTelemetry spans as local JSONL")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if *parallel < 1 {
		fmt.Fprintf(stderr, "run: --parallel must be >= 1 (got %d)\n", *parallel)
		return ExitConfigOrInfra
	}
	if *retries < 0 {
		fmt.Fprintf(stderr, "run: --retries must be >= 0 (got %d)\n", *retries)
		return ExitConfigOrInfra
	}

	patterns := fs.Args()
	if len(patterns) == 0 {
		fmt.Fprintln(stderr, "Usage: assay run [--env <name>] [--base-url <url>] [--allowed-domains <domains>] [--action-policy <preset-or-path>] [--headed] [--timeout <ms>] [--session <id>] [--step <n|id>] [--retries <N>] [--skip-soft] [--strict-soft] [--evidence-dir <dir>] [--parallel <N>] [--junit <path>] [--sarif <path>] [--pr-summary <path>] [--ac-file <path>] [--flake-store <path>] [--allow-quarantined-pass] [--triage] [--heal-draft] [--config <path>] [--otel-endpoint <url>] [--trace-out <path>] [--json] <spec-or-glob...>")
		return ExitConfigOrInfra
	}

	resolvedEnv := strings.TrimSpace(*envName)
	parsedPolicy, polErr := driver.ParseActionPolicy(*actionPolicyFlag)
	if polErr != nil {
		if *jsonOut {
			rep := RunReport{
				AllPassed: false,
				ValidationErrors: []ValidateFileResult{{
					Valid:  false,
					Code:   driver.ErrCodeDriverPolicy,
					Errors: []spec.ValidationError{{Path: "/actionPolicy", Message: polErr.Error()}},
				}},
			}
			_ = writeJSON(stdout, rep)
		}
		fmt.Fprintln(stderr, polErr.Error())
		return ExitConfigOrInfra
	}

	cliAllowedDomains := driver.NormalizeAllowedDomains([]string{*allowedDomainsFlag})
	if driver.IsProductionEnv(resolvedEnv) {
		if len(cliAllowedDomains) == 0 {
			msg := fmt.Sprintf("%s: --env production requires a non-empty --allowed-domains allowlist", driver.ErrCodeDriverPolicy)
			if *jsonOut {
				rep := RunReport{
					AllPassed: false,
					ValidationErrors: []ValidateFileResult{{
						Valid:  false,
						Code:   driver.ErrCodeDriverPolicy,
						Errors: []spec.ValidationError{{Path: "/allowedDomains", Message: msg}},
					}},
				}
				_ = writeJSON(stdout, rep)
			}
			fmt.Fprintln(stderr, msg)
			return ExitConfigOrInfra
		}
		if parsedPolicy == nil {
			parsedPolicy = driver.ProductionReadOnlyPolicy()
		}
	}

	files, err := expandSpecPaths(patterns)
	if err != nil {
		fmt.Fprintf(stderr, "expand spec paths: %v\n", err)
		return ExitConfigOrInfra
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
		if driver.IsProductionEnv(resolvedEnv) && (s.Metadata == nil || !s.Metadata.ReadOnlySafe) {
			valErrs = append(valErrs, ValidateFileResult{
				File:  path,
				Valid: false,
				Code:  driver.ErrCodeDriverPolicy,
				Errors: []spec.ValidationError{{
					Path:    "/metadata/readOnlySafe",
					Message: fmt.Sprintf("production environment requires metadata.readOnlySafe=true (spec %s)", s.ID),
				}},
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

	var browserBin, desktopBin string
	if deps.RunnerFactory == nil {
		var needsWeb, needsDesktop bool
		for _, item := range loaded {
			w, d := driverRequirements(item.spec.Driver)
			needsWeb = needsWeb || w
			needsDesktop = needsDesktop || d
		}
		var bErr error
		browserBin, desktopBin, bErr = resolveDriverBinaries(deps.LookPath, needsWeb, needsDesktop)
		if bErr != nil {
			if *jsonOut {
				rep := RunReport{AllPassed: false}
				_ = writeJSON(stdout, rep)
			}
			fmt.Fprintln(stderr, bErr.Error())
			return ExitConfigOrInfra
		}
	}

	started := time.Now()
	report := RunReport{
		AllPassed:  true,
		TotalSpecs: len(loaded),
		Results:    make([]runner.RunResult, 0, len(loaded)),
	}
	if *parallel > SafeParallelCap {
		w := fmt.Sprintf("warning: --parallel %d exceeds UNV-02 safe CI runner concurrency cap (%d); memory or contact-sheet contention may occur", *parallel, SafeParallelCap)
		report.Warnings = append(report.Warnings, w)
		fmt.Fprintln(stderr, w)
	}

	factory := deps.RunnerFactory
	if factory == nil {
		factory = defaultRunnerFactory
	}

	stepTimeout := time.Duration(*timeoutMS) * time.Millisecond
	if stepTimeout <= 0 {
		stepTimeout = 25 * time.Second
	}

	tracer, tErr := telemetry.NewTracer(telemetry.Options{
		ServiceName:    "assay",
		ServiceVersion: version.Version,
		OTLPEndpoint:   *otelEndpoint,
		TraceOutPath:   *traceOut,
		ReadEnv:        true,
		HTTPClient:     deps.TelemetryHTTPClient,
	})
	if tErr != nil {
		fmt.Fprintf(stderr, "run: configure telemetry: %v\n", tErr)
		return ExitConfigOrInfra
	}
	defer func() {
		if sErr := tracer.Shutdown(context.Background()); sErr != nil {
			fmt.Fprintf(stderr, "warning: telemetry export failed: %v\n", sErr)
		}
	}()

	var sharedRouter *model.RoleRouter
	if strings.TrimSpace(*configPath) != "" && (deps.VerifierRouter == nil || deps.TriageRouter == nil || deps.HealRouter == nil) {
		built, bErr := buildRouterFromConfigPath(*configPath)
		if bErr != nil {
			fmt.Fprintf(stderr, "run: %v\n", bErr)
			return ExitConfigOrInfra
		}
		sharedRouter = built
		if tracer.Enabled() {
			sharedRouter.SetTracer(tracer)
		}
	}
	verifierRouter := deps.VerifierRouter
	if verifierRouter == nil {
		verifierRouter = sharedRouter
	} else if tracer.Enabled() {
		prevTracer := verifierRouter.Tracer()
		verifierRouter.SetTracer(tracer)
		defer verifierRouter.SetTracer(prevTracer)
	}

	runStamp := started.UnixNano()
	trimmedBaseURL := strings.TrimSpace(*baseURL)
	trimmedEvidenceDir := strings.TrimSpace(*evidenceDir)

	trimmedStep := strings.TrimSpace(*stepTarget)
	maxTestRetries := *retries
	execResults := make([]runner.RunResult, len(loaded))
	executeOne := func(idx int) {
		item := loaded[idx]
		baseSID := buildSessionIDWithStamp(*session, runStamp, idx, len(loaded))
		var finalRes runner.RunResult
		totalLLMCalls := 0
		totalCostUSD := 0.0
		var totalDurationMS int64

		for attempt := 0; attempt <= maxTestRetries; attempt++ {
			attemptSID := baseSID
			if attempt > 0 {
				attemptSID = fmt.Sprintf("%s_retry%d", baseSID, attempt)
			}
			cfg := RunConfig{
				Driver:         item.spec.Driver,
				Env:            resolvedEnv,
				BaseURL:        trimmedBaseURL,
				AllowedDomains: append([]string(nil), cliAllowedDomains...),
				ActionPolicy:   parsedPolicy,
				AuthStatePath:  strings.TrimSpace(*authStateFlag),
				AuthMode:       strings.TrimSpace(*authModeFlag),
				Headed:         *headed,
				Timeout:        stepTimeout,
				SessionID:      attemptSID,
				SpecFile:       item.path,
				SkipSoft:       *skipSoft,
				StrictSoft:     *strictSoft,
				EvidenceDir:    trimmedEvidenceDir,
				BrowserBinary:    browserBin,
				DesktopBinary:    desktopBin,
				BrowserTransport: strings.TrimSpace(*browserTransport),
				DesktopTransport: strings.TrimSpace(*desktopTransport),
				StopAtStep:       trimmedStep,
				VerifierRouter: verifierRouter,
				Tracer:         tracer,
			}
			r, rErr := factory(cfg)
			if rErr != nil {
				finalRes = runner.RunResult{
					TestID:     item.spec.ID,
					SpecFile:   item.path,
					SessionID:  attemptSID,
					FinalState: runner.StateAborted,
					ErrorCode:  "ASY-DRV-INFRA",
					Error:      rErr.Error(),
				}
				break
			}

			res, execErr := r.Execute(context.Background(), item.spec)
			if res.SpecFile == "" {
				res.SpecFile = item.path
			}
			if res.SessionID == "" {
				res.SessionID = attemptSID
			}
			if res.TestID == "" {
				res.TestID = item.spec.ID
			}
			if execErr != nil && res.FinalState == "" {
				res.FinalState = runner.StateAborted
				res.Error = execErr.Error()
			}

			totalLLMCalls += res.LLMCalls
			totalCostUSD += res.LLMCostUSD
			totalDurationMS += res.DurationMS
			res.LLMCalls = totalLLMCalls
			res.LLMCostUSD = totalCostUSD
			res.DurationMS = totalDurationMS

			if res.Passed && attempt > 0 {
				res.FlakyPass = true
				res.TestRetriesUsed = attempt
			} else if attempt > 0 {
				res.TestRetriesUsed = attempt
			}
			finalRes = res

			if res.Passed || res.FinalState == runner.StateAborted || res.FinalState == runner.StateNeedsReview {
				break
			}
		}
		execResults[idx] = finalRes
	}

	workers := *parallel
	if workers > len(loaded) {
		workers = len(loaded)
	}
	if workers <= 1 {
		for idx := range loaded {
			executeOne(idx)
		}
	} else {
		jobs := make(chan int, len(loaded))
		for idx := range loaded {
			jobs <- idx
		}
		close(jobs)

		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for idx := range jobs {
					executeOne(idx)
				}
			}()
		}
		wg.Wait()
	}

	resolvedFlakePath := strings.TrimSpace(*flakeStorePath)
	resolvedHistoryDBPath := strings.TrimSpace(*historyDBPath)
	if resolvedFlakePath == "" && resolvedHistoryDBPath == "" && *allowQuarantinedPass {
		resolvedFlakePath = filepath.Join(".assay", "flakes.json")
	}
	var flakeStore triage.FlakeStore
	if resolvedFlakePath != "" {
		opened, openErr := triage.OpenFlakeStore(resolvedFlakePath, triage.DefaultFlakeWindow)
		if openErr != nil {
			fmt.Fprintf(stderr, "run: open flake store %s: %v\n", resolvedFlakePath, openErr)
			return ExitConfigOrInfra
		}
		flakeStore = opened
	}
	var historyStore *triage.SQLiteHistoryStore
	if resolvedHistoryDBPath != "" {
		hs, hErr := triage.NewSQLiteHistoryStore(resolvedHistoryDBPath, triage.DefaultFlakeWindow)
		if hErr != nil {
			fmt.Fprintf(stderr, "run: open history db %s: %v\n", resolvedHistoryDBPath, hErr)
			return ExitConfigOrInfra
		}
		historyStore = hs
		if flakeStore == nil {
			flakeStore = hs
			resolvedFlakePath = resolvedHistoryDBPath
		}
	} else if sqliteCast, ok := flakeStore.(*triage.SQLiteHistoryStore); ok {
		historyStore = sqliteCast
	}
	driverBySpec := make(map[string]string, len(loaded))
	for _, item := range loaded {
		if item.spec != nil {
			driverBySpec[item.path] = item.spec.Driver
		}
	}
	quarantinedSet := make(map[string]bool)
	newlyQuarantined := make(map[string]float64)
	seenAuthGuidance := make(map[string]bool)

	for _, res := range execResults {
		report.Results = append(report.Results, res)
		report.TotalLLMCalls += res.LLMCalls
		report.TotalCostUSD += res.LLMCostUSD
		if res.AuthGuidance != "" && !seenAuthGuidance[res.AuthGuidance] {
			seenAuthGuidance[res.AuthGuidance] = true
			report.Warnings = append(report.Warnings, res.AuthGuidance)
			if !*jsonOut {
				fmt.Fprintln(stderr, "warning:", res.AuthGuidance)
			}
		}

		if res.EvidenceManifestPath != "" {
			_ = saveRunBundleMeta(filepath.Dir(res.EvidenceManifestPath), RunBundleMeta{
				RunID:         res.RunID,
				TestID:        res.TestID,
				SpecFile:      res.SpecFile,
				BaseURL:       trimmedBaseURL,
				ErrorCode:     res.ErrorCode,
				Error:         res.Error,
				FailingStepID: findFailingStepID(res),
			})
		}

		isQuarantined := false
		if flakeStore != nil {
			wasQuarantined, _ := flakeStore.IsQuarantined(res.TestID)
			isQuarantined = wasQuarantined
			if res.FinalState != runner.StateAborted {
				retries := sumStepRetries(res.Steps) + res.TestRetriesUsed
				obs := triage.RunObservation{
					RunID:       res.RunID,
					TestID:      res.TestID,
					Passed:      res.Passed,
					FlakyPass:   res.Passed && (res.FlakyPass || retries > 0),
					RetriesUsed: retries,
					ErrorCode:   res.ErrorCode,
					DurationMS:  res.DurationMS,
				}
				var rec triage.FlakeRecord
				var recErr error
				if historyStore != nil {
					rec, recErr = historyStore.RecordRunHistory(triage.RunHistoryEntry{
						RunID:       res.RunID,
						TestID:      res.TestID,
						SpecFile:    res.SpecFile,
						Env:         resolvedEnv,
						Driver:      driverBySpec[res.SpecFile],
						FinalState:  string(res.FinalState),
						Passed:      res.Passed,
						FlakyPass:   obs.FlakyPass,
						RetriesUsed: retries,
						LLMCalls:    res.LLMCalls,
						LLMCostUSD:  res.LLMCostUSD,
						ErrorCode:   res.ErrorCode,
						DurationMS:  res.DurationMS,
					})
					if flakeStore != historyStore {
						rec, recErr = flakeStore.RecordRun(obs)
					}
				} else {
					rec, recErr = flakeStore.RecordRun(obs)
				}
				if recErr == nil && rec.Quarantined {
					isQuarantined = true
					if !wasQuarantined {
						newlyQuarantined[res.TestID] = rec.FlakeScore
					}
				}
			}
			if isQuarantined {
				quarantinedSet[res.TestID] = true
			}
		}

		if res.Passed {
			report.PassedSpecs++
			if res.FlakyPass {
				report.FlakyPassedSpecs++
				report.Warnings = append(report.Warnings, fmt.Sprintf("warning: %s passed after %d retry(s) (FLAKY_PASS)", res.TestID, res.TestRetriesUsed))
			}
		} else {
			report.AllPassed = false
			switch res.FinalState {
			case runner.StateAborted:
				report.AbortedSpecs++
			case runner.StateNeedsReview:
				if *strictSoft {
					report.FailedSpecs++
				} else {
					report.NeedsReviewSpecs++
					w := fmt.Sprintf("warning: %s returned NEEDS_REVIEW (re-run with --strict-soft to fail CI)", res.TestID)
					report.Warnings = append(report.Warnings, w)
				}
			default:
				report.FailedSpecs++
				if isQuarantined {
					report.QuarantinedFailedSpecs++
				}
			}
		}
	}

	if len(quarantinedSet) > 0 {
		qTests := make([]string, 0, len(quarantinedSet))
		for id := range quarantinedSet {
			qTests = append(qTests, id)
		}
		sort.Strings(qTests)
		report.QuarantinedTests = qTests
	}

	var (
		triager *triage.Triager
		healer  *heal.Healer
	)
	if *triageOnFail || *healDraft {
		triageRouter := deps.TriageRouter
		if triageRouter == nil {
			triageRouter = sharedRouter
		} else if tracer.Enabled() {
			prevTriageTracer := triageRouter.Tracer()
			triageRouter.SetTracer(tracer)
			defer triageRouter.SetTracer(prevTriageTracer)
		}
		triager = triage.NewTriager(triageRouter)
		if *healDraft {
			healRouter := deps.HealRouter
			if healRouter == nil {
				healRouter = sharedRouter
			} else if tracer.Enabled() {
				prevHealTracer := healRouter.Tracer()
				healRouter.SetTracer(tracer)
				defer healRouter.SetTracer(prevHealTracer)
			}
			healer = heal.NewHealer(healRouter)
		}
	}

	report.DurationMS = time.Since(started).Milliseconds()

	specByPath := make(map[string]*spec.TestSpec, len(loaded))
	for _, item := range loaded {
		specByPath[item.path] = item.spec
	}

	if triager != nil {
		for _, res := range report.Results {
			if res.Passed || res.FinalState != runner.StateFailRecord {
				continue
			}
			bundleDir := ""
			tReq := triage.TriageRequest{
				RunID:        res.RunID,
				TestID:       res.TestID,
				ErrorCode:    res.ErrorCode,
				ErrorMessage: res.Error,
				Origin:       strings.TrimSpace(*baseURL),
			}
			if res.EvidenceManifestPath != "" {
				bundleDir = filepath.Dir(res.EvidenceManifestPath)
				tReq.BundleDir = bundleDir
			} else {
				tReq.Context = &triage.BundleContext{
					RunID:        res.RunID,
					TestID:       res.TestID,
					ErrorCode:    res.ErrorCode,
					ErrorMessage: res.Error,
				}
			}
			triageCtx, triageSpan := tracer.StartSpan(context.Background(), "assay.triage", map[string]any{
				telemetry.AttrRunID:  res.RunID,
				telemetry.AttrTestID: res.TestID,
			})
			outcome, tErr := triager.Triage(triageCtx, tReq)
			if triageSpan != nil {
				triageSpan.SetAttributes(map[string]any{
					telemetry.AttrAIInvoked: outcome.TokensIn > 0 || outcome.TokensOut > 0,
					telemetry.AttrCostUSD:   outcome.CostUSD,
				})
				if tErr != nil {
					triageSpan.SetStatus(telemetry.StatusError, tErr.Error())
				} else {
					triageSpan.SetStatus(telemetry.StatusOK, "")
				}
				triageSpan.End()
			}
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

			if healer != nil {
				sp := specByPath[res.SpecFile]
				if sp == nil && res.SpecFile != "" {
					sp, _ = spec.LoadFile(res.SpecFile)
				}
				if sp != nil {
					failStepID := findFailingStepID(res)
					propReq := heal.ProposeRequest{
						Spec:          sp,
						SpecFile:      res.SpecFile,
						Origin:        strings.TrimSpace(*baseURL),
						FailingStepID: failStepID,
						TriageReport:  outcome.Report,
						BundleDir:     bundleDir,
					}
					if bundleDir == "" {
						propReq.BundleContext = tReq.Context
					}
					healCtx, healSpan := tracer.StartSpan(context.Background(), "assay.heal", map[string]any{
						telemetry.AttrRunID:  res.RunID,
						telemetry.AttrTestID: res.TestID,
						telemetry.AttrStepID: failStepID,
					})
					propOut, hErr := healer.Propose(healCtx, propReq)
					if healSpan != nil {
						healSpan.SetAttributes(map[string]any{
							telemetry.AttrAIInvoked: propOut.TokensIn > 0 || propOut.TokensOut > 0,
							telemetry.AttrCostUSD:   propOut.CostUSD,
						})
						if hErr != nil {
							healSpan.SetStatus(telemetry.StatusError, hErr.Error())
						} else {
							healSpan.SetStatus(telemetry.StatusOK, "")
						}
						healSpan.End()
					}
					draft := heal.HealDraft{
						SchemaVersion: heal.SchemaVersionDraftV1,
						RunID:         res.RunID,
						TestID:        res.TestID,
						SpecFile:      res.SpecFile,
						BaseURL:       strings.TrimSpace(*baseURL),
						FailingStepID: failStepID,
						Triage:        &outcome.Report,
						UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
					}
					if hErr != nil {
						var blocked *heal.BlockedError
						if errors.As(hErr, &blocked) {
							draft.Status = heal.StatusBlocked
							draft.BlockedReason = blocked.Error()
						} else {
							draft.Status = heal.StatusBlocked
							draft.BlockedReason = hErr.Error()
						}
					} else {
						draft.Status = heal.StatusDraft
						draft.FailingStepID = propOut.Proposal.StepID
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
						report.TotalCostUSD += propOut.CostUSD
						if propOut.TokensIn > 0 || propOut.TokensOut > 0 {
							report.TotalLLMCalls++
						}
					}
					if bundleDir != "" {
						_, _ = heal.SaveDraft(bundleDir, &draft)
					}
					if report.HealDrafts == nil {
						report.HealDrafts = make(map[string]heal.HealDraft)
					}
					report.HealDrafts[res.TestID] = draft
				}
			}
		}
	}

	var covMatrixPtr *coverage.Matrix
	trimmedPRSummary := strings.TrimSpace(*prSummaryPath)
	trimmedACFile := strings.TrimSpace(*acFilePath)
	hasSpecACRefs := false
	for _, item := range loaded {
		if item.spec != nil && item.spec.Metadata != nil && len(item.spec.Metadata.ACRefs) > 0 {
			hasSpecACRefs = true
			break
		}
	}
	if trimmedPRSummary != "" || trimmedACFile != "" || hasSpecACRefs {
		covFlakePath := resolvedFlakePath
		if covFlakePath == "" {
			defaultFlake := filepath.Join(".assay", "flakes.json")
			if _, statErr := os.Stat(defaultFlake); statErr == nil {
				covFlakePath = defaultFlake
			}
		}
		latestRuns := make(map[string]coverage.RunOutcome, len(report.Results))
		nowUTC := time.Now().UTC()
		for _, res := range report.Results {
			latestRuns[res.TestID] = coverage.RunOutcome{
				TestID:     res.TestID,
				RunID:      res.RunID,
				Passed:     res.Passed,
				RecordedAt: nowUTC,
			}
		}
		var acFiles []string
		if trimmedACFile != "" {
			acFiles = append(acFiles, trimmedACFile)
		}
		covEng := coverage.NewEngine(nil)
		covMatrix, covErr := covEng.Compute(context.Background(), coverage.Options{
			SpecPaths:      files,
			ACFiles:        acFiles,
			FlakeStorePath: covFlakePath,
			LatestRuns:     latestRuns,
		})
		if covErr != nil {
			if trimmedACFile != "" {
				fmt.Fprintf(stderr, "run: compute ac coverage: %v\n", covErr)
				return ExitConfigOrInfra
			}
			report.Warnings = append(report.Warnings, fmt.Sprintf("warning: ac coverage calculation failed: %v", covErr))
		} else {
			covMatrixPtr = &covMatrix
			if covMatrix.Summary.TotalACs > 0 {
				pct := covMatrix.Summary.CoveragePct
				report.ACCoveragePct = &pct
				report.ACCoveredCount = covMatrix.Summary.CoveredPassing
				report.ACTotalCount = covMatrix.Summary.TotalACs
			}
		}
	}

	if trimmedPRSummary != "" {
		summaryEnv := resolvedEnv
		if summaryEnv == "" {
			summaryEnv = strings.TrimSpace(os.Getenv("ASSAY_ENV"))
		}
		opts := PRSummaryOptions{
			BaseURL:              strings.TrimSpace(*baseURL),
			Env:                  summaryEnv,
			EvidenceArtifactName: strings.TrimSpace(os.Getenv("ASSAY_EVIDENCE_ARTIFACT_NAME")),
			Coverage:             covMatrixPtr,
		}
		if pErr := WritePRSummary(trimmedPRSummary, report, specByPath, opts); pErr != nil {
			fmt.Fprintf(stderr, "run: write pr summary: %v\n", pErr)
			return ExitConfigOrInfra
		}
	}

	if strings.TrimSpace(*junitPath) != "" {
		if jErr := WriteJUnitReport(strings.TrimSpace(*junitPath), report, specByPath); jErr != nil {
			fmt.Fprintf(stderr, "run: write junit report: %v\n", jErr)
			return ExitConfigOrInfra
		}
	}
	if strings.TrimSpace(*sarifPath) != "" {
		if sErr := WriteSARIFReport(strings.TrimSpace(*sarifPath), report, specByPath); sErr != nil {
			fmt.Fprintf(stderr, "run: write sarif report: %v\n", sErr)
			return ExitConfigOrInfra
		}
	}

	resolvedSlackURL := strings.TrimSpace(*slackWebhook)
	if resolvedSlackURL == "" {
		resolvedSlackURL = strings.TrimSpace(os.Getenv("ASSAY_SLACK_WEBHOOK"))
	}
	resolvedTeamsURL := strings.TrimSpace(*teamsWebhook)
	if resolvedTeamsURL == "" {
		resolvedTeamsURL = strings.TrimSpace(os.Getenv("ASSAY_TEAMS_WEBHOOK"))
	}
	if resolvedSlackURL != "" || resolvedTeamsURL != "" {
		events := collectSlackEvents(report, resolvedEnv, strings.TrimSpace(*baseURL), newlyQuarantined)
		if len(events) > 0 {
			if resolvedSlackURL != "" {
				dedupePath := strings.TrimSpace(*slackDedupeStore)
				if dedupePath == "" {
					dedupePath = filepath.Join(".assay", "slack-dedupe.json")
				}
				slackRes := integrations.DispatchSlackAlerts(context.Background(), resolvedSlackURL, events, resolvedEnv, dedupePath, deps.SlackHTTPClient)
				report.SlackAlerts = &slackRes
				if slackRes.Warning != "" {
					report.Warnings = append(report.Warnings, "warning: "+slackRes.Warning)
				}
			}
			if resolvedTeamsURL != "" {
				dedupePath := strings.TrimSpace(*teamsDedupeStore)
				if dedupePath == "" {
					dedupePath = filepath.Join(".assay", "teams-dedupe.json")
				}
				teamsRes := integrations.DispatchTeamsAlerts(context.Background(), resolvedTeamsURL, events, resolvedEnv, dedupePath, deps.TeamsHTTPClient)
				report.TeamsAlerts = &teamsRes
				if teamsRes.Warning != "" {
					report.Warnings = append(report.Warnings, "warning: "+teamsRes.Warning)
				}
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
			if res.Passed && res.FlakyPass {
				status = "FLAKY_PASS"
			}
			outW := stdout
			if !res.Passed {
				switch res.FinalState {
				case runner.StateAborted:
					status = "ABORT"
				case runner.StateNeedsReview:
					status = "REVIEW"
				default:
					status = "FAIL"
				}
				outW = stderr
			}
			fmt.Fprintf(outW, "%-6s %s (%s) steps=%d/%d llm=%d cost=$%.4f (%dms)\n",
				status, res.TestID, res.SpecFile, res.StepsPassed, res.StepsTotal, res.LLMCalls, res.LLMCostUSD, res.DurationMS)
			if res.Error != "" {
				fmt.Fprintf(outW, "      [%s] %s\n", res.ErrorCode, res.Error)
			}
			if tr, ok := report.TriageResults[res.TestID]; ok {
				fmt.Fprintf(outW, "      triage=%s (conf=%.2f, %s): %s\n",
					tr.Report.Category, tr.Report.Confidence, tr.Source, tr.Report.Summary)
			}
			if hd, ok := report.HealDrafts[res.TestID]; ok {
				if hd.Status == heal.StatusBlocked {
					fmt.Fprintf(outW, "      heal=BLOCKED: %s\n", hd.BlockedReason)
				} else if hd.Proposal != nil && hd.Risk != nil {
					fmt.Fprintf(outW, "      heal=%s patchType=%s approver=%s (%s)\n",
						hd.Status, hd.Risk.EffectivePatchType, hd.Risk.RequiredRole, hd.Source)
				}
			}
		}
	}

	if report.AbortedSpecs > 0 {
		return ExitConfigOrInfra
	}
	if report.FailedSpecs > 0 {
		if *allowQuarantinedPass && report.FailedSpecs == report.QuarantinedFailedSpecs {
			return ExitQuarantinedOnly
		}
		return ExitTestFail
	}
	return ExitOK
}

func driverRequirements(drv string) (needsWeb, needsDesktop bool) {
	switch strings.ToLower(strings.TrimSpace(drv)) {
	case "", "web":
		return true, false
	case "desktop":
		return false, true
	case "hybrid-electron", "hybrid":
		return true, true
	default:
		return false, false
	}
}

func resolveDriverBinaries(lookPath LookPathFunc, needsWeb, needsDesktop bool) (browserBin, desktopBin string, err error) {
	if needsWeb {
		resolved, lookErr := lookPath("agent-browser")
		if lookErr != nil || resolved == "" {
			return "", "", fmt.Errorf("missing required driver: agent-browser not found on PATH (install: npm install -g agent-browser)")
		}
		browserBin = resolved
	}
	if needsDesktop {
		resolved, lookErr := lookPath("agent-desktop")
		if lookErr != nil || resolved == "" {
			return "", "", fmt.Errorf("missing required driver: agent-desktop not found on PATH (install: npm install -g agent-desktop)")
		}
		desktopBin = resolved
	}
	return browserBin, desktopBin, nil
}

func defaultRunnerFactory(cfg RunConfig) (runner.Runner, error) {
	drvKind := strings.ToLower(strings.TrimSpace(cfg.Driver))
	if drvKind == "" {
		drvKind = "web"
	}

	browserTransportKind := strings.ToLower(strings.TrimSpace(cfg.BrowserTransport))
	if browserTransportKind != "" && browserTransportKind != "cli" && browserTransportKind != "mcp" {
		return nil, fmt.Errorf("unsupported --browser-transport %q (expected cli or mcp)", cfg.BrowserTransport)
	}
	desktopTransportKind := strings.ToLower(strings.TrimSpace(cfg.DesktopTransport))
	if desktopTransportKind != "" && desktopTransportKind != "cli" && desktopTransportKind != "ffi" {
		return nil, fmt.Errorf("unsupported --desktop-transport %q (expected cli or ffi)", cfg.DesktopTransport)
	}

	var drv driver.Driver
	var webProbe driver.WebProbe
	var desktopProbe driver.DesktopProbe

	browserOpts := []driver.BrowserOption{
		driver.WithBinary(cfg.BrowserBinary),
		driver.WithHeaded(cfg.Headed),
		driver.WithDefaultTimeout(cfg.Timeout),
	}
	if browserTransportKind == "mcp" {
		browserOpts = append(browserOpts, driver.WithBrowserMCPStdio(true))
	}

	desktopOpts := []driver.DesktopOption{
		driver.WithDesktopBinary(cfg.DesktopBinary),
		driver.WithDesktopHeaded(cfg.Headed),
		driver.WithDesktopDefaultTimeout(cfg.Timeout),
	}
	if desktopTransportKind == "ffi" {
		desktopOpts = append(desktopOpts, driver.WithDesktopFFI(""))
	}

	switch drvKind {
	case "web":
		bd := driver.NewBrowserDriver(browserOpts...)
		drv = bd
		webProbe = bd
	case "desktop":
		dd := driver.NewDesktopDriver(desktopOpts...)
		drv = dd
		desktopProbe = dd
	case "hybrid-electron", "hybrid":
		dd := driver.NewDesktopDriver(desktopOpts...)
		bd := driver.NewBrowserDriver(browserOpts...)
		hb := driver.NewHybridElectronBridge(dd, bd)
		drv = hb
		webProbe = hb
		desktopProbe = hb
	default:
		return nil, fmt.Errorf("unsupported driver %q (expected web, desktop, or hybrid-electron)", cfg.Driver)
	}

	ver := verifier.NewHardVerifier(webProbe, verifier.HardOptions{
		Router:       cfg.VerifierRouter,
		Origin:       cfg.BaseURL,
		DesktopProbe: desktopProbe,
	})
	r := runner.NewDeterministicRunner(drv, ver, runner.Options{
		SessionID:      cfg.SessionID,
		SpecFile:       cfg.SpecFile,
		Env:            cfg.Env,
		BaseURL:        cfg.BaseURL,
		AllowedDomains: cfg.AllowedDomains,
		ActionPolicy:   cfg.ActionPolicy,
		AuthStatePath:  cfg.AuthStatePath,
		BrowserProfile: cfg.BrowserProfile,
		AuthMode:       cfg.AuthMode,
		Headed:         cfg.Headed,
		SkipSoft:       cfg.SkipSoft,
		StrictSoft:     cfg.StrictSoft,
		EvidenceDir:    cfg.EvidenceDir,
		DefaultTimeout: cfg.Timeout,
		StopAtStep:     cfg.StopAtStep,
		Tracer:         cfg.Tracer,
	})
	return r, nil
}

func defaultBrowserRunnerFactory(cfg RunConfig) (runner.Runner, error) {
	if strings.TrimSpace(cfg.Driver) == "" {
		cfg.Driver = "web"
	}
	return defaultRunnerFactory(cfg)
}

func expandSpecPaths(patterns []string) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	for _, pat := range patterns {
		if strings.Contains(pat, "**") {
			matches, err := expandDoubleStarGlob(pat)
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
			continue
		}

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

func expandDoubleStarGlob(pattern string) ([]string, error) {
	slashPat := strings.TrimPrefix(filepath.ToSlash(pattern), "./")
	patParts := strings.Split(slashPat, "/")

	rootParts := make([]string, 0, len(patParts))
	for _, p := range patParts {
		if strings.ContainsAny(p, "*?[") {
			break
		}
		rootParts = append(rootParts, p)
	}
	walkRoot := "."
	if len(rootParts) > 0 {
		walkRoot = filepath.FromSlash(strings.Join(rootParts, "/"))
		if walkRoot == "" {
			walkRoot = "/"
		}
	}

	var matches []string
	err := filepath.WalkDir(walkRoot, func(path string, d iofs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		cleanPath := strings.TrimPrefix(filepath.ToSlash(path), "./")
		candidateParts := strings.Split(cleanPath, "/")
		if matchGlobSegments(patParts, candidateParts) {
			matches = append(matches, path)
		}
		return nil
	})
	if err != nil {
		return nil, nil
	}
	return matches, nil
}

func matchGlobSegments(pat, path []string) bool {
	if len(pat) == 0 {
		return len(path) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(path); i++ {
			if matchGlobSegments(pat[1:], path[i:]) {
				return true
			}
		}
		return false
	}
	if len(path) == 0 {
		return false
	}
	ok, err := filepath.Match(pat[0], path[0])
	if err != nil || !ok {
		return false
	}
	return matchGlobSegments(pat[1:], path[1:])
}

func sumStepRetries(steps []runner.StepResult) int {
	total := 0
	for _, st := range steps {
		total += st.RetriesUsed
	}
	return total
}

func buildSessionID(prefix string, idx, total int) string {
	return buildSessionIDWithStamp(prefix, time.Now().UnixNano(), idx, total)
}

func buildSessionIDWithStamp(prefix string, stamp int64, idx, total int) string {
	if prefix != "" {
		if total == 1 {
			return prefix
		}
		return fmt.Sprintf("%s_%d", prefix, idx+1)
	}
	return fmt.Sprintf("assay_%d_%d", stamp, idx+1)
}
