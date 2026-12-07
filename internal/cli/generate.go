package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/model"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	trimmed := strings.TrimSpace(val)
	if trimmed != "" {
		*s = append(*s, trimmed)
	}
	return nil
}

type generateCLIResult struct {
	generate.Result
	WrittenPath string `json:"writtenPath,omitempty"`
}

func runGenerate(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	acFlag := fs.String("ac", "", "Acceptance Criteria text or path to a local AC/story file")
	diffPath := fs.String("diff", "", "Optional PR diff file path for diff-driven test drafting")
	storyID := fs.String("story", "", "Optional story/issue key (e.g. PAY-142)")
	targetURL := fs.String("url", "", "Target application URL for live compact snapshot grounding")
	outPath := fs.String("out", "", "Output path to write generated *.assay.json spec")
	driverType := fs.String("driver", "web", "Target spec driver (web|desktop|hybrid-electron)")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI ROLE-01/ROLE-02 routing")
	snapshotPath := fs.String("snapshot", "", "Optional path to a saved compact snapshot JSON or text file")
	specID := fs.String("spec-id", "", "Optional override for generated TestSpec id")
	title := fs.String("title", "", "Optional override for generated TestSpec title")
	draftOnly := fs.Bool("draft-only", false, "Only run ROLE-01 to draft outlines without compiling steps")
	var imagePaths stringSliceFlag
	fs.Var(&imagePaths, "image", "Optional PNG/JPEG/WebP Figma frame or design mockup path (repeatable)")
	var figmaURLs stringSliceFlag
	fs.Var(&figmaURLs, "figma-url", "Optional Figma file/frame URL to export PNGs via Figma REST API (repeatable)")
	figmaTokenEnv := fs.String("figma-token-env", "", "Optional environment variable name holding the Figma API token")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "Usage: assay generate [--ac <path|text>] [--diff <path>] [--story <id>] [--url <target>] [--image <path>] [--figma-url <url>] [--figma-token-env <env>] [--out <file>] [--driver web|desktop|hybrid-electron] [--config <path>] [--snapshot <path>] [--spec-id <id>] [--title <text>] [--draft-only] [--json]")
		return ExitConfigOrInfra
	}

	acText, err := resolveTextOrFile(*acFlag)
	if err != nil {
		fmt.Fprintf(stderr, "generate: read --ac: %v\n", err)
		return ExitConfigOrInfra
	}

	var prDiff string
	if strings.TrimSpace(*diffPath) != "" {
		rawDiff, readErr := os.ReadFile(strings.TrimSpace(*diffPath))
		if readErr != nil {
			fmt.Fprintf(stderr, "generate: read --diff %s: %v\n", *diffPath, readErr)
			return ExitConfigOrInfra
		}
		prDiff = string(rawDiff)
	}

	var rawSnap string
	if strings.TrimSpace(*snapshotPath) != "" {
		rawBytes, readErr := os.ReadFile(strings.TrimSpace(*snapshotPath))
		if readErr != nil {
			fmt.Fprintf(stderr, "generate: read --snapshot %s: %v\n", *snapshotPath, readErr)
			return ExitConfigOrInfra
		}
		rawSnap = string(rawBytes)
	}

	var images []model.ImageAttachment
	for _, imgPath := range imagePaths {
		att, imgErr := model.LoadImageAttachment(imgPath, filepath.Base(imgPath), false)
		if imgErr != nil {
			fmt.Fprintf(stderr, "generate: %v\n", imgErr)
			return ExitConfigOrInfra
		}
		images = append(images, att)
	}

	var loadedCfg *model.Config
	if strings.TrimSpace(*configPath) != "" {
		cfg, cfgErr := model.LoadConfig(strings.TrimSpace(*configPath))
		if cfgErr != nil {
			fmt.Fprintf(stderr, "generate: %v\n", cfgErr)
			return ExitConfigOrInfra
		}
		loadedCfg = cfg
	}

	if len(figmaURLs) > 0 {
		figmaCfg := integrations.LoadFigmaConfigFromEnv(*figmaTokenEnv)
		if loadedCfg != nil && loadedCfg.Integrations != nil {
			figmaCfg = integrations.MergeFigmaIntegration(figmaCfg, loadedCfg.Integrations.Figma)
		}
		figmaClient := integrations.NewFigmaClient(figmaCfg, deps.FigmaHTTPClient)
		for _, rawFigmaURL := range figmaURLs {
			remaining := model.MaxImageAttachments - len(images)
			if remaining <= 0 {
				fmt.Fprintf(stderr, "generate: exceeded max %d design image attachments\n", model.MaxImageAttachments)
				return ExitConfigOrInfra
			}
			atts, _, fErr := figmaClient.FetchDesignAttachments(context.Background(), rawFigmaURL, remaining)
			if fErr != nil {
				fmt.Fprintf(stderr, "generate: import Figma URL %s: %v\n", rawFigmaURL, fErr)
				return ExitConfigOrInfra
			}
			images = append(images, atts...)
		}
	}

	router := deps.GenerateRouter
	if router == nil && loadedCfg != nil {
		built, bErr := model.BuildRouterFromConfig(loadedCfg)
		if bErr != nil {
			fmt.Fprintf(stderr, "generate: %v\n", bErr)
			return ExitConfigOrInfra
		}
		router = built
	}

	snapSource := deps.SnapshotSource
	if snapSource == nil && rawSnap == "" && strings.TrimSpace(*targetURL) != "" {
		if bin, lookErr := deps.LookPath("agent-browser"); lookErr == nil && bin != "" {
			snapSource = generate.NewBrowserSnapshotSource(bin)
		}
	}

	gen := generate.NewGenerator(router, snapSource)
	res, genErr := gen.Generate(context.Background(), generate.Request{
		ACText:      acText,
		StoryID:     strings.TrimSpace(*storyID),
		PRDiff:      prDiff,
		URL:         strings.TrimSpace(*targetURL),
		Driver:      strings.TrimSpace(*driverType),
		SpecID:      strings.TrimSpace(*specID),
		Title:       strings.TrimSpace(*title),
		DraftOnly:   *draftOnly,
		RawSnapshot: rawSnap,
		Images:      images,
	})
	if genErr != nil {
		fmt.Fprintf(stderr, "generate: %v\n", genErr)
		return ExitConfigOrInfra
	}

	writtenPath := ""
	if !*draftOnly && strings.TrimSpace(*outPath) != "" && res.Spec != nil {
		cleanOut := strings.TrimSpace(*outPath)
		if wErr := writeFileAtomic(cleanOut, []byte(res.SpecJSON)); wErr != nil {
			fmt.Fprintf(stderr, "generate: write %s: %v\n", cleanOut, wErr)
			return ExitConfigOrInfra
		}
		writtenPath = cleanOut
	}

	if *jsonOut {
		return writeJSON(stdout, generateCLIResult{
			Result:      res,
			WrittenPath: writtenPath,
		})
	}

	if *draftOnly {
		fmt.Fprintf(stdout, "DRAFT %d outlines from %d ACs (planner=%s, cost=$%.4f)\n",
			len(res.Outlines), len(res.ACs), res.PlannerSource, res.CostUSD)
		for _, o := range res.Outlines {
			fmt.Fprintf(stdout, "  - %s [%s] (%d steps)\n", o.Title, strings.Join(o.ACRefs, ", "), len(o.Steps))
		}
		return ExitOK
	}

	stepCount := 0
	var acRefs []string
	specIdentifier := ""
	if res.Spec != nil {
		stepCount = len(res.Spec.Steps)
		specIdentifier = res.Spec.ID
		if res.Spec.Metadata != nil {
			acRefs = res.Spec.Metadata.ACRefs
		}
	}
	fmt.Fprintf(stdout, "GENERATED %s (%d steps, acRefs=[%s], planner=%s, compiler=%s, cost=$%.4f)\n",
		specIdentifier, stepCount, strings.Join(acRefs, ", "), res.PlannerSource, res.CompilerSource, res.CostUSD)
	if writtenPath != "" {
		fmt.Fprintf(stdout, "  written: %s\n", writtenPath)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stdout, "  warning: %s\n", w)
	}
	if writtenPath == "" {
		fmt.Fprint(stdout, res.SpecJSON)
	}
	return ExitOK
}

func resolveTextOrFile(val string) (string, error) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", nil
	}
	info, err := os.Stat(trimmed)
	if err == nil && !info.IsDir() {
		raw, rErr := os.ReadFile(trimmed)
		if rErr != nil {
			return "", rErr
		}
		return string(raw), nil
	}
	return val, nil
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".assay-gen-*.tmp")
	if err != nil {
		return os.WriteFile(path, data, 0o644)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
