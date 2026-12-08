// Package cli implements the assay CLI command router and standard exit codes (TSD-MOD-11).
package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/explore"
	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/version"
)

const (
	// ExitOK indicates all active tests or checks passed.
	ExitOK = 0
	// ExitTestFail indicates one or more tests or checks failed.
	ExitTestFail = 1
	// ExitConfigOrInfra indicates invalid arguments, schema/config errors (ASY-SCHEMA-001), or missing infra.
	ExitConfigOrInfra = 2
	// ExitQuarantinedOnly indicates only quarantined flaky tests failed when --allow-quarantined-pass is set.
	ExitQuarantinedOnly = 3
)

// RunnerFactory constructs a runner.Runner for `assay run` (overrideable in unit tests).
type RunnerFactory func(cfg RunConfig) (runner.Runner, error)

// Dependencies injects host lookups and runner factories for deterministic testing.
type Dependencies struct {
	LookPath         LookPathFunc
	RunnerFactory    RunnerFactory
	DoctorRunner     driver.CommandRunner
	DoctorHTTPClient *http.Client
	VerifierRouter   *model.RoleRouter
	TriageRouter   *model.RoleRouter
	HealRouter     *model.RoleRouter
	GenerateRouter *model.RoleRouter
	ExploreRouter  *model.RoleRouter
	ExploreDriver  explore.ExploreDriver
	EvalRouter     *model.RoleRouter
	CoverageRouter  *model.RoleRouter
	CoverageSync    coverage.SyncFunc
	CoveragePush        func(ctx context.Context, matrix coverage.Matrix, provider string) integrations.CoveragePushReport
	BugHTTPClient       *http.Client
	SlackHTTPClient     *http.Client
	TeamsHTTPClient     *http.Client
	TelemetryHTTPClient *http.Client
	FigmaHTTPClient     *http.Client
	GitHubHTTPClient    *http.Client
	CloudHTTPClient     *http.Client
	SnapshotSource      generate.SnapshotSource
}

// Execute runs the assay CLI with args and returns a canonical exit code (0..3).
func Execute(args []string, stdout, stderr io.Writer) int {
	return ExecuteWithDeps(args, stdout, stderr, Dependencies{LookPath: exec.LookPath})
}

// ExecuteWithDeps runs the CLI with explicit dependencies for testing.
func ExecuteWithDeps(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	if deps.LookPath == nil {
		deps.LookPath = exec.LookPath
	}
	if len(args) == 0 {
		printUsage(stdout)
		return ExitOK
	}

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help", "-h", "--help":
		printUsage(stdout)
		return ExitOK
	case "version", "--version", "-v":
		return runVersion(rest, stdout, stderr)
	case "doctor":
		return runDoctor(rest, stdout, stderr, deps)
	case "validate":
		return runValidate(rest, stdout, stderr)
	case "run":
		return runSpecs(rest, stdout, stderr, deps)
	case "gc":
		return runGC(rest, stdout, stderr)
	case "triage":
		return runTriage(rest, stdout, stderr, deps)
	case "init":
		return runInit(rest, stdout, stderr, deps)
	case "heal":
		return runHeal(rest, stdout, stderr, deps)
	case "generate":
		return runGenerate(rest, stdout, stderr, deps)
	case "eval":
		return runEval(rest, stdout, stderr, deps)
	case "explore":
		return runExplore(rest, stdout, stderr, deps)
	case "coverage":
		return runCoverage(rest, stdout, stderr, deps)
	case "bug":
		return runBug(rest, stdout, stderr, deps)
	case "cloud":
		return runCloud(rest, stdout, stderr, deps)
	case "studio":
		return runStudio(rest, stdout, stderr, deps)
	case "vault-plugin":
		return runVaultPlugin(rest, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", cmd)
		printUsage(stderr)
		return ExitConfigOrInfra
	}
}

func runVersion(args []string, stdout, stderr io.Writer) int {
	jsonOut := false
	for _, arg := range args {
		switch arg {
		case "--json":
			jsonOut = true
		case "-h", "--help":
			fmt.Fprintln(stdout, "Usage: assay version [--json]")
			return ExitOK
		default:
			fmt.Fprintf(stderr, "unknown flag for version: %s\n", arg)
			return ExitConfigOrInfra
		}
	}
	if jsonOut {
		return writeJSON(stdout, version.Current())
	}
	fmt.Fprintln(stdout, version.String())
	return ExitOK
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `assay — Spec-to-Proof Deterministic-First AI Testing Platform

Usage:
  assay <command> [flags]

Available Commands:
  bug         File a scrubbed Jira or Linear bug from a failed Evidence Bundle (PRD-020)
  cloud       Run or interact with the Team Cloud Control Plane & hosted Evidence Store
  coverage    Compute AC coverage matrix (ROLE-07, acRefs, FlakeStore)
  doctor      Check host prerequisites (agent-browser, agent-desktop, ffmpeg)
  eval        Run the Golden Model Evaluation Harness (Macro-F1, safety gate, cost)
  explore     Discover prioritized candidate outlines in bounded read-only mode (PRD-021)
  gc          Prune old local Evidence Bundles while keeping newest runs
  generate    Draft and compile *.assay.json specs from ACs with ROLE-01/ROLE-02
  heal        Propose & apply approval-gated JSON Patch repairs with ROLE-06
  init        Scaffold assay.config.json, tests/, and CI workflow
  run         Execute deterministic E2E suites ($0 LLM on passing Hard checks)
  studio      Launch local Authoring Studio & authenticated WS proxy (ADR-011)
  triage      Classify failed Evidence Bundles with ROLE-05
  validate     Validate one or more *.assay.json specs against assay.test.v1
  vault-plugin Serve out-of-process agent-browser.plugin.v1 stdio Vault adapter
  version      Print Assay CLI version metadata
  help        Show this help message
`)
}
