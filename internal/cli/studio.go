package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/explore"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/studio"
	studioassets "github.com/assay-qa/assay/studio"
)

func runStudio(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("studio", flag.ContinueOnError)
	fs.SetOutput(stderr)
	port := fs.Int("port", 4900, "Loopback HTTP/WS port to bind strictly on 127.0.0.1")
	envName := fs.String("env", "local", "Target environment label shown in Studio")
	baseURL := fs.String("base-url", "", "Optional default {{BASE_URL}} for specs launched from Studio")
	evidenceDir := fs.String("evidence-dir", filepath.Join(".assay", "evidence"), "Directory for scrubbed Evidence Bundles")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI routing")
	upstreamWS := fs.String("upstream-ws", "", "Optional loopback agent-browser stream ws:// URL to proxy 1:1")
	workDir := fs.String("dir", ".", "Workspace directory holding *.assay.json specs")
	acFile := fs.String("ac-file", "", "Optional default AC file shown in Studio SCR-05 Coverage Dashboard")
	session := fs.String("session", "", "Optional agent-browser session ID for live snapshot tap")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "Usage: assay studio [--port 4900] [--env <name>] [--base-url <url>] [--evidence-dir <dir>] [--config <path>] [--upstream-ws <ws://...>] [--dir <path>] [--ac-file <path>]")
		return ExitConfigOrInfra
	}
	if *port < 0 || *port > 65535 {
		fmt.Fprintf(stderr, "studio: invalid --port %d (must be 0..65535)\n", *port)
		return ExitConfigOrInfra
	}

	var loadedCfg *model.Config
	var sharedRouter *model.RoleRouter
	if strings.TrimSpace(*configPath) != "" {
		cfg, cfgErr := model.LoadConfig(strings.TrimSpace(*configPath))
		if cfgErr != nil {
			fmt.Fprintf(stderr, "studio: %v\n", cfgErr)
			return ExitConfigOrInfra
		}
		loadedCfg = cfg
		if deps.TriageRouter == nil || deps.HealRouter == nil || deps.GenerateRouter == nil || deps.ExploreRouter == nil || deps.CoverageRouter == nil {
			built, err := model.BuildRouterFromConfig(cfg)
			if err != nil {
				fmt.Fprintf(stderr, "studio: %v\n", err)
				return ExitConfigOrInfra
			}
			sharedRouter = built
		}
	}
	triageRouter := deps.TriageRouter
	if triageRouter == nil {
		triageRouter = sharedRouter
	}
	healRouter := deps.HealRouter
	if healRouter == nil {
		healRouter = sharedRouter
	}
	generateRouter := deps.GenerateRouter
	if generateRouter == nil {
		generateRouter = sharedRouter
	}
	exploreRouter := deps.ExploreRouter
	if exploreRouter == nil {
		exploreRouter = sharedRouter
	}
	coverageRouter := deps.CoverageRouter
	if coverageRouter == nil {
		coverageRouter = sharedRouter
	}

	var browserBin string
	if deps.RunnerFactory == nil || deps.ExploreDriver == nil {
		browserBin, _ = deps.LookPath("agent-browser")
	}

	studioFactory := buildStudioRunnerFactory(deps)
	exploreDriverFactory := func() (explore.ExploreDriver, error) {
		if deps.ExploreDriver != nil {
			return deps.ExploreDriver, nil
		}
		if strings.TrimSpace(browserBin) == "" {
			return nil, fmt.Errorf("agent-browser binary not found on PATH")
		}
		return driver.NewBrowserDriver(driver.WithBinary(browserBin)), nil
	}

	var snapProv studio.SnapshotProvider
	if strings.TrimSpace(*session) != "" || browserBin != "" {
		snapProv = &studio.AgentBrowserSnapshotProvider{
			Binary:    browserBin,
			SessionID: strings.TrimSpace(*session),
		}
	}

	figmaCfg := integrations.LoadFigmaConfigFromEnv("")
	ghCfg := integrations.LoadGitHubPRConfigFromEnv(strings.TrimSpace(*workDir), "")
	if loadedCfg != nil && loadedCfg.Integrations != nil {
		figmaCfg = integrations.MergeFigmaIntegration(figmaCfg, loadedCfg.Integrations.Figma)
		ghCfg = integrations.MergeGitHubIntegration(ghCfg, loadedCfg.Integrations.GitHub)
	}
	intClient := deps.GitHubHTTPClient
	if intClient == nil {
		intClient = deps.FigmaHTTPClient
	}

	srv, err := studio.NewServer(studio.Config{
		Port:                   *port,
		WorkDir:                strings.TrimSpace(*workDir),
		EvidenceDir:            strings.TrimSpace(*evidenceDir),
		EnvName:                strings.TrimSpace(*envName),
		BaseURL:                strings.TrimSpace(*baseURL),
		UpstreamWSURL:          strings.TrimSpace(*upstreamWS),
		RunnerFactory:          studioFactory,
		TriageRouter:           triageRouter,
		HealRouter:             healRouter,
		GenerateRouter:         generateRouter,
		ExploreRouter:          exploreRouter,
		CoverageRouter:         coverageRouter,
		GenerateSnapshotSource: deps.SnapshotSource,
		ExploreDriverFactory:   exploreDriverFactory,
		SnapshotProvider:       snapProv,
		IntegrationsHTTPClient: intClient,
		FigmaConfig:            &figmaCfg,
		GitHubPRConfig:         &ghCfg,
		DefaultACFile:          strings.TrimSpace(*acFile),
		StaticFS:               studioassets.DistFS(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "studio: %v\n", err)
		return ExitConfigOrInfra
	}
	if err := srv.Start(); err != nil {
		fmt.Fprintf(stderr, "studio: %v\n", err)
		return ExitConfigOrInfra
	}

	fmt.Fprintf(stdout, "Assay Studio listening strictly on %s (env=%s)\n", srv.Addr(), strings.TrimSpace(*envName))
	fmt.Fprintf(stdout, "Open Studio: %s\n", srv.BootstrapURL())

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-sigCtx.Done()

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	return ExitOK
}

func buildStudioRunnerFactory(deps Dependencies) studio.RunnerFactory {
	return func(cfg studio.RunConfig) (runner.Runner, error) {
		cliCfg := RunConfig{
			Driver:      cfg.Driver,
			BaseURL:     cfg.BaseURL,
			Headed:      cfg.Headed,
			Timeout:     cfg.Timeout,
			SessionID:   cfg.SessionID,
			SpecFile:    cfg.SpecFile,
			SkipSoft:    cfg.SkipSoft,
			EvidenceDir: cfg.EvidenceDir,
		}
		if deps.RunnerFactory != nil {
			return deps.RunnerFactory(cliCfg)
		}
		needsWeb, needsDesktop := driverRequirements(cfg.Driver)
		resolvedBrowser, resolvedDesktop, binErr := resolveDriverBinaries(deps.LookPath, needsWeb, needsDesktop)
		if binErr != nil {
			return nil, binErr
		}
		cliCfg.BrowserBinary = resolvedBrowser
		cliCfg.DesktopBinary = resolvedDesktop
		return defaultRunnerFactory(cliCfg)
	}
}
