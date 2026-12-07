package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
)

type cliRoundTripFunc func(*http.Request) (*http.Response, error)

func (f cliRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type fakeCLIRoleProvider struct {
	name      string
	respondFn func(req model.RoleRequest) (model.ProviderResponse, error)
}

func (p *fakeCLIRoleProvider) Name() string { return p.name }

func (p *fakeCLIRoleProvider) CompleteJSON(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	return p.respondFn(req)
}

type fakeCLIHealRunner struct {
	passed bool
}

func (r fakeCLIHealRunner) Execute(_ context.Context, s *spec.TestSpec) (runner.RunResult, error) {
	return runner.RunResult{
		RunID:       "dry_cli_1",
		TestID:      s.ID,
		FinalState:  runner.StatePassRecord,
		Passed:      r.passed,
		LLMCalls:    0,
		StepsPassed: len(s.Steps),
		StepsTotal:  len(s.Steps),
	}, nil
}

func encodeTestPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func TestCLIGenerateWithFigmaURL(t *testing.T) {
	t.Setenv("FIGMA_TOKEN", "figd_cli_token")
	pngBytes := encodeTestPNGBytes(t)

	var seenImages int
	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RolePlanner: {
				&fakeCLIRoleProvider{
					name: "cli-planner",
					respondFn: func(req model.RoleRequest) (model.ProviderResponse, error) {
						seenImages = len(req.Images)
						return model.ProviderResponse{
							Provider: "cli-planner",
							Model:    "stub-vlm",
							Content: `{"acs":[{"id":"AC-1","text":"Submit promo"}],"outlines":[{"title":"Promo Flow","acRefs":["AC-1"],"steps":[{"intent":"Click apply","action":"click","hint":"apply"}]}]}`,
						}, nil
					},
				},
			},
		},
	})

	figmaHTTP := &http.Client{
		Transport: cliRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/v1/images/designKey1" {
				body := `{"images":{"12:34":"https://cdn.figma.example/12_34.png"}}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(pngBytes))}, nil
		}),
	}

	var stdout, stderr bytes.Buffer
	code := ExecuteWithDeps([]string{
		"generate",
		"--ac", "AC-1: Apply valid promo",
		"--figma-url", "https://www.figma.com/design/designKey1/Checkout?node-id=12-34",
		"--draft-only",
		"--json",
	}, &stdout, &stderr, Dependencies{
		GenerateRouter:  router,
		FigmaHTTPClient: figmaHTTP,
	})
	if code != ExitOK {
		t.Fatalf("generate exited %d; stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if seenImages != 1 {
		t.Fatalf("expected 1 Figma PNG attachment passed to ROLE-01, got %d", seenImages)
	}
	var out generateCLIResult
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal stdout JSON: %v", err)
	}
	if len(out.Outlines) != 1 || out.PlannerSource != "role-01" {
		t.Fatalf("unexpected generate output: %+v", out)
	}
}

func TestCLIHealOpenPRLeadGateAndSuccess(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_cli_token")

	setupBundle := func(t *testing.T, patchType heal.PatchType, requiresLead bool, path string, value any) (string, string) {
		t.Helper()
		tmp := t.TempDir()
		specPath := filepath.Join(tmp, "checkout.assay.json")
		specDoc := spec.TestSpec{
			SchemaVer: spec.SchemaVersionV1,
			ID:        "checkout-flow",
			Title:         "Checkout Flow",
			Driver:        "web",
			Metadata:      &spec.Metadata{ACRefs: []string{"AC-1"}},
			Steps: []spec.Step{
				{
					ID:           "step_apply",
					Order:        1,
					DriverTarget: "web",
					Intent:       "Click apply promo",
					Action: "click",
					Target: &spec.Target{Primary: spec.Locator{By: "testid", Value: "apply-btn"}},
					Assertions: []spec.Assertion{
						{ID: "assert_total", Kind: "text_contains", Mode: "hard", Expected: "$80.00"},
					},
				},
			},
		}
		rawSpec, _ := json.MarshalIndent(specDoc, "", "  ")
		if err := os.WriteFile(specPath, rawSpec, 0o600); err != nil {
			t.Fatalf("write spec: %v", err)
		}

		bundleDir := filepath.Join(tmp, "bundle-run-1")
		stepDir := filepath.Join(bundleDir, "steps", "step_apply")
		if err := os.MkdirAll(stepDir, 0o755); err != nil {
			t.Fatalf("mkdir stepDir: %v", err)
		}
		_ = os.WriteFile(filepath.Join(stepDir, "screenshot-fail.png"), encodeTestPNGBytes(t), 0o600)
		_ = os.WriteFile(filepath.Join(bundleDir, "evidence.manifest.json"), []byte(`{"schemaVersion":"evidence.manifest.v1","runId":"run-1","testId":"checkout-flow"}`), 0o600)
		_ = saveRunBundleMeta(bundleDir, RunBundleMeta{
			RunID:         "run-1",
			TestID:        "checkout-flow",
			SpecFile:      specPath,
			BaseURL:       "http://127.0.0.1:3000",
			FailingStepID: "step_apply",
		})
		draft := heal.HealDraft{
			SchemaVersion: heal.SchemaVersionDraftV1,
			RunID:         "run-1",
			TestID:        "checkout-flow",
			SpecFile:      specPath,
			BaseURL:       "http://127.0.0.1:3000",
			FailingStepID: "step_apply",
			Status:        heal.StatusDraft,
			Proposal: &heal.Proposal{
				PatchType:            patchType,
				RequiresLeadApproval: requiresLead,
				StepID:               "step_apply",
				JSONPatchOps: []heal.JSONPatchOp{
					{Op: "replace", Path: path, Value: value},
				},
				Rationale: "Fix drifted selector",
				CitedRef:  "dom#apply-btn-v2",
			},
		}
		if _, err := heal.SaveDraft(bundleDir, &draft); err != nil {
			t.Fatalf("SaveDraft: %v", err)
		}
		return bundleDir, specPath
	}

	t.Run("analyst rejected on EXPECTATION_CHANGE with --open-pr and 0 HTTP calls", func(t *testing.T) {
		bundleDir, _ := setupBundle(t, heal.PatchExpectationChange, true, "/steps/0/assertions/0/expected", "$75.00")
		httpCalls := 0
		ghHTTP := &http.Client{
			Transport: cliRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				httpCalls++
				return nil, nil
			}),
		}

		var stdout, stderr bytes.Buffer
		code := ExecuteWithDeps([]string{
			"heal",
			"--open-pr",
			"--repo", "assay-qa/assay",
			"--approver", "analyst",
			"--json",
			bundleDir,
		}, &stdout, &stderr, Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				return fakeCLIHealRunner{passed: true}, nil
			},
			GitHubHTTPClient: ghHTTP,
		})
		if code != ExitConfigOrInfra {
			t.Fatalf("expected ExitConfigOrInfra (%d), got %d; stdout=%s stderr=%s", ExitConfigOrInfra, code, stdout.String(), stderr.String())
		}
		if httpCalls != 0 {
			t.Fatalf("expected 0 GitHub HTTP calls, got %d", httpCalls)
		}
		var rep HealCLIReport
		_ = json.Unmarshal(stdout.Bytes(), &rep)
		if len(rep.Results) != 1 || rep.Results[0].ErrorCode != heal.ErrCodeLeadRequired {
			t.Fatalf("expected errorCode %s, got %+v", heal.ErrCodeLeadRequired, rep.Results)
		}
	})

	t.Run("lead opens GitHub PR after passing $0-LLM Dry-Run", func(t *testing.T) {
		bundleDir, _ := setupBundle(t, heal.PatchExpectationChange, true, "/steps/0/assertions/0/expected", "$75.00")
		ghHTTP := &http.Client{
			Transport: cliRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/ref/heads/"):
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"object":{"sha":"base123"}}`))}, nil
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/refs"):
					return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"sha":"oldsha"}`))}, nil
				case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/contents/"):
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"commit":{"sha":"commit999"}}`))}, nil
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
					return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"number":88,"html_url":"https://github.com/assay-qa/assay/pull/88"}`))}, nil
				default:
					t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
					return nil, nil
				}
			}),
		}

		var stdout, stderr bytes.Buffer
		code := ExecuteWithDeps([]string{
			"heal",
			"--open-pr",
			"--repo", "assay-qa/assay",
			"--approver", "lead",
			"--reason", "Lead verified promo copy change",
			"--json",
			bundleDir,
		}, &stdout, &stderr, Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				return fakeCLIHealRunner{passed: true}, nil
			},
			GitHubHTTPClient: ghHTTP,
		})
		if code != ExitOK {
			t.Fatalf("expected ExitOK, got %d; stderr=%s stdout=%s", code, stderr.String(), stdout.String())
		}
		var rep HealCLIReport
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal report: %v", err)
		}
		if len(rep.Results) != 1 || rep.Results[0].PR == nil || !rep.Results[0].PR.Created || rep.Results[0].PR.PRNumber != 88 {
			t.Fatalf("expected opened PR #88, got %+v", rep.Results)
		}
	})
}
