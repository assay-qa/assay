package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/explore"
)

func runExplore(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("explore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	targetURL := fs.String("url", "", "Target application start URL (required)")
	var rawDomains stringSliceFlag
	fs.Var(&rawDomains, "allowed-domains", "Comma-separated or repeatable domain allowlist (required)")
	maxSteps := fs.Int("max-steps", explore.DefaultMaxSteps, "Maximum bounded read-only navigation steps")
	maxDepth := fs.Int("max-depth", explore.DefaultMaxDepth, "Maximum BFS link traversal depth")
	outDir := fs.String("out-dir", "", "Optional directory to write validated draft *.assay.json candidate specs")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI ROLE-02 routing")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "Usage: assay explore --url <url> --allowed-domains <domains> [--max-steps N] [--max-depth D] [--out-dir <dir>] [--config <path>] [--json]")
		return ExitConfigOrInfra
	}
	if strings.TrimSpace(*targetURL) == "" {
		fmt.Fprintf(stderr, "explore: %s: --url is required\n", explore.ErrCodeInvalidInput)
		return ExitConfigOrInfra
	}

	allowedDomains := driver.NormalizeAllowedDomains(rawDomains)
	if len(allowedDomains) == 0 {
		fmt.Fprintf(stderr, "explore: %s: --allowed-domains is required for bounded read-only exploration\n", driver.ErrCodeDriverPolicy)
		return ExitConfigOrInfra
	}

	router := deps.ExploreRouter
	if router == nil && strings.TrimSpace(*configPath) != "" {
		built, bErr := buildRouterFromConfigPath(*configPath)
		if bErr != nil {
			fmt.Fprintf(stderr, "explore: %v\n", bErr)
			return ExitConfigOrInfra
		}
		router = built
	}

	drv := deps.ExploreDriver
	if drv == nil {
		bin, lookErr := deps.LookPath("agent-browser")
		if lookErr != nil || strings.TrimSpace(bin) == "" {
			fmt.Fprintf(stderr, "explore: agent-browser binary not found on PATH (%v)\n", lookErr)
			return ExitConfigOrInfra
		}
		drv = driver.NewBrowserDriver(driver.WithBinary(bin))
	}

	exp := explore.NewExplorer(drv, router)
	res, err := exp.Explore(context.Background(), explore.Request{
		StartURL:       strings.TrimSpace(*targetURL),
		AllowedDomains: allowedDomains,
		MaxSteps:       *maxSteps,
		MaxDepth:       *maxDepth,
		OutDir:         strings.TrimSpace(*outDir),
		CompileDrafts:  true,
	})
	if err != nil {
		fmt.Fprintf(stderr, "explore: %v\n", err)
		return ExitConfigOrInfra
	}

	if *jsonOut {
		return writeJSON(stdout, res)
	}

	fmt.Fprintf(stdout, "EXPLORE %s (%d step(s), depth<=%d, policy=%s, source=%s, stop=%s, cost=$%.4f)\n",
		res.StartURL, res.StepsTaken, res.MaxDepth, res.PolicyName, res.ExplorerSource, res.StopReason, res.CostUSD)
	fmt.Fprintf(stdout, "Discovered %d candidate(s) across %d route(s):\n", len(res.Candidates), len(res.Routes))
	for _, c := range res.Candidates {
		line := fmt.Sprintf("  #%d [%-6s score=%3d] %-24s %s (%s)", c.Rank, strings.ToUpper(c.Priority), c.Score, c.Route, c.Title, c.Rationale)
		if c.WrittenPath != "" {
			line += fmt.Sprintf(" -> %s", c.WrittenPath)
		}
		fmt.Fprintln(stdout, line)
	}
	if len(res.BlockedURLs) > 0 {
		fmt.Fprintf(stdout, "Blocked off-domain URLs (%d): %s\n", len(res.BlockedURLs), strings.Join(res.BlockedURLs, ", "))
	}
	if len(res.BlockedActions) > 0 {
		fmt.Fprintf(stdout, "Blocked mutating/policy actions (%d): %s\n", len(res.BlockedActions), strings.Join(res.BlockedActions, "; "))
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stdout, "  warning: %s\n", w)
	}
	return ExitOK
}
