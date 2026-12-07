package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/spec"
)

func repoRootDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %s: %v", root, err)
	}
	return root
}

func TestExampleSpecsValidateCleanly(t *testing.T) {
	root := repoRootDir(t)
	matches, err := filepath.Glob(filepath.Join(root, "examples", "*.assay.json"))
	if err != nil {
		t.Fatalf("glob examples: %v", err)
	}
	if len(matches) < 4 {
		t.Fatalf("expected at least 4 hero example specs, got %d (%v)", len(matches), matches)
	}

	seenDrivers := map[string]bool{}
	seenReadOnlySafe := false
	for _, p := range matches {
		sp, err := spec.LoadFile(p)
		if err != nil {
			t.Fatalf("load example %s: %v", p, err)
		}
		if verrs := spec.Validate(sp); len(verrs) > 0 {
			t.Fatalf("validate example %s failed: %v", p, verrs)
		}
		seenDrivers[sp.Driver] = true
		if sp.Metadata != nil && sp.Metadata.ReadOnlySafe {
			seenReadOnlySafe = true
		}
	}

	for _, drv := range []string{"web", "desktop", "hybrid-electron"} {
		if !seenDrivers[drv] {
			t.Fatalf("expected example spec covering driver %q, seen=%+v", drv, seenDrivers)
		}
	}
	if !seenReadOnlySafe {
		t.Fatalf("expected at least one production read-only example spec (metadata.readOnlySafe=true)")
	}
}

func TestReleasePackagingArtifactsAndDocsFreshness(t *testing.T) {
	root := repoRootDir(t)

	readFile := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return string(b)
	}

	dockerfile := readFile("Dockerfile")
	for _, want := range []string{
		"npm run build",
		"CGO_ENABLED=0",
		"-tags embed_studio",
		"github.com/assay-qa/assay/internal/version.Version",
		"agent-browser",
		"ffmpeg",
		"xvfb",
		"COPY LICENSE",
		"COPY NOTICE",
		"COPY THIRD_PARTY_NOTICES.md",
	} {
		if !strings.Contains(dockerfile, want) {
			t.Fatalf("Dockerfile missing required directive %q", want)
		}
	}

	goreleaser := readFile(".goreleaser.yaml")
	for _, want := range []string{
		"version: 2",
		"embed_studio",
		"CGO_ENABLED=0",
		"github.com/assay-qa/assay/internal/version.Version",
		"darwin",
		"linux",
		"windows",
		"amd64",
		"arm64",
		"LICENSE",
		"NOTICE",
		"THIRD_PARTY_NOTICES.md",
		"CHANGELOG.md",
		"checksums.txt",
	} {
		if !strings.Contains(goreleaser, want) {
			t.Fatalf(".goreleaser.yaml missing required entry %q", want)
		}
	}

	notices := readFile("THIRD_PARTY_NOTICES.md")
	for _, want := range []string{"agent-browser", "axe-core", "MPL-2.0"} {
		if !strings.Contains(notices, want) {
			t.Fatalf("THIRD_PARTY_NOTICES.md missing required attribution %q", want)
		}
	}

	changelog := readFile("CHANGELOG.md")
	if !strings.Contains(changelog, "0.1.0") {
		t.Fatalf("CHANGELOG.md missing 0.1.0 release notes")
	}

	for _, scriptRel := range []string{
		filepath.Join("scripts", "install.sh"),
		filepath.Join("scripts", "smoke-container.sh"),
	} {
		if _, err := os.Stat(filepath.Join(root, scriptRel)); err != nil {
			t.Fatalf("expected script %s to exist: %v", scriptRel, err)
		}
	}

	releaseWF := readFile(filepath.Join(".github", "workflows", "release.yml"))
	for _, want := range []string{
		"goreleaser/goreleaser-action",
		"ghcr.io/assay-qa/assay-runner",
		"linux/amd64,linux/arm64",
	} {
		if !strings.Contains(releaseWF, want) {
			t.Fatalf("release workflow missing required entry %q", want)
		}
	}

	for _, docRel := range []string{"README.md", filepath.Join("docs", "architecture.md"), filepath.Join("docs", "spec-dsl.md")} {
		doc := readFile(docRel)
		for _, stale := range []string{"CLI Skeleton", "(planned)"} {
			if strings.Contains(doc, stale) {
				t.Fatalf("documentation %s contains stale placeholder %q", docRel, stale)
			}
		}
	}

	readme := readFile("README.md")
	for _, want := range []string{"assay-qa/action@v1", "ghcr.io/assay-qa/assay-runner", "assay.config.v1", "coverage", "eval", "scripts/install.sh", "brew install", "CHANGELOG.md", "THIRD_PARTY_NOTICES.md"} {
		if !strings.Contains(readme, want) {
			t.Fatalf("README.md missing expected section/command reference %q", want)
		}
	}
}
