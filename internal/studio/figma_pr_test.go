package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/integrations"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
)

type studioRoundTripFunc func(*http.Request) (*http.Response, error)

func (f studioRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type stubStudioRoleProvider struct {
	name      string
	respondFn func(model.RoleRequest) (model.ProviderResponse, error)
}

func (p *stubStudioRoleProvider) Name() string { return p.name }

func (p *stubStudioRoleProvider) CompleteJSON(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	return p.respondFn(req)
}

type stubStudioDryRunner struct {
	passed bool
}

func (r stubStudioDryRunner) Execute(_ context.Context, s *spec.TestSpec) (runner.RunResult, error) {
	return runner.RunResult{
		RunID:       "dry_studio_1",
		TestID:      s.ID,
		FinalState:  runner.StatePassRecord,
		Passed:      r.passed,
		LLMCalls:    0,
		StepsPassed: len(s.Steps),
		StepsTotal:  len(s.Steps),
	}, nil
}

func encodeStudioTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 12, G: 110, B: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func studioSessionCookie(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, srv.BootstrapURL(), nil)
	req.Host = srv.expectedHost()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("bootstrap expected 302, got %d (%s)", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatal("missing session cookie after bootstrap")
	return nil
}

func doStudioJSONPost(t *testing.T, srv *Server, cookie *http.Cookie, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, srv.URL()+path, bytes.NewReader(raw))
	req.Host = srv.expectedHost()
	req.Header.Set("Origin", srv.URL())
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestStudioGenerateWithFigmaURL(t *testing.T) {
	pngBytes := encodeStudioTestPNG(t)
	var seenImages int

	srv, err := NewServer(Config{
		Port:    4900,
		WorkDir: t.TempDir(),
		FigmaConfig: &integrations.FigmaConfig{
			Token: "figd_studio_test",
			Scale: 2,
		},
		IntegrationsHTTPClient: &http.Client{
			Transport: studioRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/images/figKeyStudio" {
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`{"images":{"9:10":"https://cdn.figma.example/9_10.png"}}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader(pngBytes)),
				}, nil
			}),
		},
		GenerateRouter: model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RolePlanner: {
					&stubStudioRoleProvider{
						name: "studio-planner",
						respondFn: func(req model.RoleRequest) (model.ProviderResponse, error) {
							seenImages = len(req.Images)
							return model.ProviderResponse{
								Provider: "studio-planner",
								Model:    "stub-vlm",
								Content:  `{"acs":[{"id":"AC-1","text":"Checkout button visible"}],"outlines":[{"title":"Checkout Smoke","acRefs":["AC-1"],"steps":[{"intent":"Click checkout","action":"click","hint":"checkout"}]}]}`,
							}, nil
						},
					},
				},
			},
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	cookie := studioSessionCookie(t, srv)
	rec := doStudioJSONPost(t, srv, cookie, "/api/v1/generate", map[string]any{
		"acText":    "AC-1: Checkout button visible",
		"figmaUrl":  "https://www.figma.com/design/figKeyStudio/Shop?node-id=9-10",
		"draftOnly": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if seenImages != 1 {
		t.Fatalf("expected 1 Figma image attached to ROLE-01, got %d", seenImages)
	}
}

func TestStudioHealOpenPRLeadGateAndSuccess(t *testing.T) {
	workDir := t.TempDir()
	specRel := filepath.Join("tests", "checkout.assay.json")
	specAbs := filepath.Join(workDir, specRel)
	if err := os.MkdirAll(filepath.Dir(specAbs), 0o755); err != nil {
		t.Fatalf("mkdir tests: %v", err)
	}
	specDoc := spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "checkout-flow",
		Title:     "Checkout Flow",
		Driver:    "web",
		Metadata:  &spec.Metadata{ACRefs: []string{"AC-1"}},
		Steps: []spec.Step{
			{
				ID:           "step_apply",
				Order:        1,
				DriverTarget: "web",
				Intent:       "Click apply",
				Action:       "click",
				Target:       &spec.Target{Primary: spec.Locator{By: "testid", Value: "apply-btn"}},
				Assertions: []spec.Assertion{
					{ID: "assert_total", Kind: "text_contains", Mode: "hard", Expected: "$80.00"},
				},
			},
		},
	}
	rawSpec, _ := json.MarshalIndent(specDoc, "", "  ")
	if err := os.WriteFile(specAbs, rawSpec, 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	bundleDir := filepath.Join(workDir, ".assay", "evidence", "run_studio_1")
	_ = os.MkdirAll(filepath.Join(bundleDir, "steps", "step_apply"), 0o755)
	_ = os.WriteFile(filepath.Join(bundleDir, "steps", "step_apply", "screenshot-fail.png"), encodeStudioTestPNG(t), 0o600)

	githubCalls := 0
	ghHTTP := &http.Client{
		Transport: studioRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			githubCalls++
			switch {
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/ref/heads/"):
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"object":{"sha":"base123"}}`))}, nil
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/refs"):
				return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"sha":"blobold"}`))}, nil
			case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/contents/"):
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"commit":{"sha":"commit789"}}`))}, nil
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
				return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"number":91,"html_url":"https://github.com/assay-qa/assay/pull/91"}`))}, nil
			default:
				t.Fatalf("unexpected GitHub request: %s %s", r.Method, r.URL.String())
				return nil, nil
			}
		}),
	}

	srv, err := NewServer(Config{
		Port:    4900,
		WorkDir: workDir,
		RunnerFactory: func(RunConfig) (runner.Runner, error) {
			return stubStudioDryRunner{passed: true}, nil
		},
		GitHubPRConfig: &integrations.GitHubPRConfig{
			Token:      "ghp_studio_secret",
			Repo:       "assay-qa/assay",
			BaseBranch: "main",
		},
		IntegrationsHTTPClient: ghHTTP,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srv.RegisterApproval(&ApprovalItem{
		ID:        "run_studio_1:checkout-flow",
		RunID:     "run_studio_1",
		TestID:    "checkout-flow",
		BundleDir: bundleDir,
		Draft: heal.HealDraft{
			SchemaVersion: heal.SchemaVersionDraftV1,
			RunID:         "run_studio_1",
			TestID:        "checkout-flow",
			SpecFile:      specAbs,
			FailingStepID: "step_apply",
			Status:        heal.StatusDraft,
			Proposal: &heal.Proposal{
				PatchType:            heal.PatchExpectationChange,
				RequiresLeadApproval: true,
				StepID:               "step_apply",
				JSONPatchOps: []heal.JSONPatchOp{
					{Op: "replace", Path: "/steps/0/assertions/0/expected", Value: "$75.00"},
				},
				Rationale: "Updated promo expectation",
				CitedRef:  "dom#promo-total",
			},
			Risk: &heal.RiskAssessment{
				EffectivePatchType:   heal.PatchExpectationChange,
				RequiresLeadApproval: true,
				RequiredRole:         heal.ApproverLead,
			},
		},
	})

	cookie := studioSessionCookie(t, srv)

	// 1. Analyst must be rejected with HTTP 403 ASY-AUTH-LEAD_REQ and 0 GitHub HTTP calls.
	recAnalyst := doStudioJSONPost(t, srv, cookie, "/api/v1/approvals/run_studio_1:checkout-flow/decide", map[string]any{
		"decision": "APPROVE",
		"role":     "analyst",
		"comment":  "analyst attempt",
		"openPr":   true,
	})
	if recAnalyst.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for analyst on EXPECTATION_CHANGE, got %d: %s", recAnalyst.Code, recAnalyst.Body.String())
	}
	if !strings.Contains(recAnalyst.Body.String(), heal.ErrCodeLeadRequired) {
		t.Fatalf("expected %s error code, got %s", heal.ErrCodeLeadRequired, recAnalyst.Body.String())
	}
	if githubCalls != 0 {
		t.Fatalf("expected 0 GitHub HTTP calls when blocked by Lead Gate, got %d", githubCalls)
	}

	// 2. Lead passes Dry-Run, commits spec, and creates GitHub PR #91.
	recLead := doStudioJSONPost(t, srv, cookie, "/api/v1/approvals/run_studio_1:checkout-flow/decide", map[string]any{
		"decision": "APPROVE",
		"role":     "lead",
		"comment":  "Lead verified copy update",
		"openPr":   true,
	})
	if recLead.Code != http.StatusOK {
		t.Fatalf("expected 200 for lead with openPr=true, got %d: %s", recLead.Code, recLead.Body.String())
	}
	var body struct {
		Applied bool                      `json:"applied"`
		PR      *integrations.HealPRResult `json:"pr"`
	}
	if err := json.Unmarshal(recLead.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !body.Applied || body.PR == nil || !body.PR.Created || body.PR.PRNumber != 91 {
		t.Fatalf("expected applied=true and PR #91, got %+v", body)
	}
	if githubCalls != 5 {
		t.Fatalf("expected 5 GitHub REST calls, got %d", githubCalls)
	}
}
