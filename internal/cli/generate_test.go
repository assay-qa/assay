package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/model"
)

type cliGenProvider struct {
	name     string
	content  string
	requests []model.RoleRequest
}

func (p *cliGenProvider) Name() string { return p.name }

func (p *cliGenProvider) CompleteJSON(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	p.requests = append(p.requests, req)
	return model.ProviderResponse{
		Provider:  p.name,
		Model:     "gen-test",
		Content:   p.content,
		TokensIn:  50,
		TokensOut: 30,
	}, nil
}

type stubGenSnapshotSource struct {
	nodes []generate.SnapshotNode
}

func (s stubGenSnapshotSource) CaptureSnapshot(context.Context, string) (string, []generate.SnapshotNode, error) {
	return "", s.nodes, nil
}

func TestGenerateCLIWritesValidatedSpecFromACFileAndRouter(t *testing.T) {
	tmpDir := t.TempDir()
	acPath := filepath.Join(tmpDir, "story.md")
	outPath := filepath.Join(tmpDir, "tests", "promo-checkout.assay.json")
	if err := os.WriteFile(acPath, []byte("AC-1: Apply coupon SAVE20 updates checkout total\n"), 0o600); err != nil {
		t.Fatalf("write ac file: %v", err)
	}

	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RolePlanner: {&cliGenProvider{
				name:    "cli-planner",
				content: `{"outlines":[{"title":"Apply coupon SAVE20","acRefs":["AC-1"],"steps":[{"intent":"Click Apply Coupon button","action":"click","targetHint":"Apply Coupon"}]}]}`,
			}},
			model.RoleActor: {&cliGenProvider{
				name:    "cli-actor",
				content: `{"command":"click","primaryLocator":{"by":"role","role":"button","name":"Apply Coupon"},"fallbackLocators":[{"by":"testid","value":"apply-coupon"}],"confidence":0.95,"requiresHeaded":false}`,
			}},
		},
	})

	deps := Dependencies{
		GenerateRouter: router,
		SnapshotSource: stubGenSnapshotSource{
			nodes: []generate.SnapshotNode{
				{Ref: "@e1", Role: "button", Name: "Apply Coupon", TestID: "apply-coupon"},
			},
		},
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{
		"generate",
		"--ac", acPath,
		"--story", "PAY-142",
		"--url", "http://127.0.0.1:4173/checkout",
		"--out", outPath,
		"--json",
	}, &out, &errBuf, deps)
	if code != ExitOK {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
	}

	var res generateCLIResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal CLI JSON: %v (raw=%s)", err, out.String())
	}
	if res.WrittenPath != outPath {
		t.Fatalf("expected writtenPath=%s, got %s", outPath, res.WrittenPath)
	}
	if res.PlannerSource != "role-01" || res.CompilerSource != "role-02" {
		t.Fatalf("unexpected planner/compiler sources: %s / %s", res.PlannerSource, res.CompilerSource)
	}
	if _, err := os.Stat(outPath); err != nil {
		t.Fatalf("expected output spec on disk: %v", err)
	}

	// Verify generated file passes `assay validate`.
	var valOut, valErr bytes.Buffer
	valCode := ExecuteWithDeps([]string{"validate", outPath}, &valOut, &valErr, Dependencies{})
	if valCode != ExitOK {
		t.Fatalf("generated spec failed assay validate: code=%d stderr=%s", valCode, valErr.String())
	}
}

func TestGenerateCLIMissingInputReturnsExitConfig(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"generate"}, &out, &errBuf, Dependencies{})
	if code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for missing input, got %d", ExitConfigOrInfra, code)
	}
	if !strings.Contains(errBuf.String(), generate.ErrCodeEmptyInput) {
		t.Fatalf("expected %s in stderr, got %q", generate.ErrCodeEmptyInput, errBuf.String())
	}
}

func TestGenerateCLIWithImageFlagAndInvalidRejection(t *testing.T) {
	tmpDir := t.TempDir()
	pngPath := filepath.Join(tmpDir, "figma-frame.png")
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := os.WriteFile(pngPath, pngBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}

	planner := &cliGenProvider{
		name:    "cli-vision-planner",
		content: `{"outlines":[{"title":"Figma Flow","acRefs":["AC-1"],"steps":[{"intent":"Click Submit button","action":"click","targetHint":"Submit"}]}]}`,
	}
	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{model.RolePlanner: {planner}},
	})

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{
		"generate",
		"--ac", "AC-1: Verify Figma button renders",
		"--image", pngPath,
		"--draft-only",
		"--json",
	}, &out, &errBuf, Dependencies{GenerateRouter: router})
	if code != ExitOK {
		t.Fatalf("expected exit 0 with --image, got %d (stderr=%s)", code, errBuf.String())
	}
	if len(planner.requests) != 1 || len(planner.requests[0].Images) != 1 || planner.requests[0].Images[0].Label != "figma-frame.png" {
		t.Fatalf("expected planner to receive figma-frame.png attachment, got %+v", planner.requests)
	}

	badPath := filepath.Join(tmpDir, "not-an-image.txt")
	if err := os.WriteFile(badPath, []byte("plain text not png"), 0o600); err != nil {
		t.Fatalf("write bad file: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	code = ExecuteWithDeps([]string{"generate", "--ac", "AC-1: x", "--image", badPath}, &out, &errBuf, Dependencies{})
	if code != ExitConfigOrInfra || !strings.Contains(errBuf.String(), model.ErrCodeImageInvalid) {
		t.Fatalf("expected exit %d with %s for non-image file, got code=%d stderr=%s", ExitConfigOrInfra, model.ErrCodeImageInvalid, code, errBuf.String())
	}
}
