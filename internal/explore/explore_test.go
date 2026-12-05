package explore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
)

type stubExploreDriver struct {
	openCalled      atomic.Int32
	closeCalled     atomic.Int32
	configured      driver.SessionConfig
	dispatchedSteps []spec.Step
	currentURL      string
	snapshotsByURL  map[string]string
}

func (s *stubExploreDriver) ConfigureSession(cfg driver.SessionConfig) {
	s.configured = cfg
}

func (s *stubExploreDriver) OpenSession(context.Context, string) error {
	s.openCalled.Add(1)
	return nil
}

func (s *stubExploreDriver) CloseSession(context.Context, string) error {
	s.closeCalled.Add(1)
	return nil
}

func (s *stubExploreDriver) ExecuteStep(_ context.Context, step spec.Step) (driver.ActionResult, error) {
	s.dispatchedSteps = append(s.dispatchedSteps, step)
	if step.Input != nil && step.Input.URL != "" {
		s.currentURL = step.Input.URL
	}
	return driver.ActionResult{
		OK:          true,
		Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe},
	}, nil
}

func (s *stubExploreDriver) CompactSnapshot(context.Context) (string, error) {
	if snap, ok := s.snapshotsByURL[s.currentURL]; ok {
		return snap, nil
	}
	return "", nil
}

func (s *stubExploreDriver) CurrentURL(context.Context) (string, error) {
	return s.currentURL, nil
}

type stubActorProvider struct {
	name     string
	requests []model.RoleRequest
	fn       func(model.RoleRequest) (model.ProviderResponse, error)
}

func (p *stubActorProvider) Name() string { return p.name }

func (p *stubActorProvider) CompleteJSON(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	p.requests = append(p.requests, req)
	return p.fn(req)
}

func TestExploreContainmentRequiresAllowedDomainsAndBlocksOffDomainStart(t *testing.T) {
	drv := &stubExploreDriver{}
	exp := NewExplorer(drv, nil)

	_, err := exp.Explore(context.Background(), Request{
		StartURL: "https://staging.example.com/",
	})
	var pErr *driver.PolicyError
	if !errors.As(err, &pErr) || pErr.Code != driver.ErrCodeDriverPolicy {
		t.Fatalf("expected %s for empty allowedDomains, got %v", driver.ErrCodeDriverPolicy, err)
	}
	if drv.openCalled.Load() != 0 {
		t.Fatalf("expected 0 sessions opened on containment failure, got %d", drv.openCalled.Load())
	}

	_, err = exp.Explore(context.Background(), Request{
		StartURL:       "https://evil.example.org/admin",
		AllowedDomains: []string{"staging.example.com"},
	})
	if !errors.As(err, &pErr) || pErr.Code != driver.ErrCodeDriverPolicy {
		t.Fatalf("expected %s for off-domain startUrl, got %v", driver.ErrCodeDriverPolicy, err)
	}
	if drv.openCalled.Load() != 0 {
		t.Fatalf("expected 0 sessions opened on off-domain startUrl, got %d", drv.openCalled.Load())
	}
}

func TestExploreDeterministicBoundsDomainDepthStepsAndDrafts(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "drafts")
	drv := &stubExploreDriver{
		snapshotsByURL: map[string]string{
			"https://staging.example.com/": strings.Join([]string{
				`- link "Pricing" [ref=e1] [href=/pricing] [testid=nav-pricing]`,
				`- link "Checkout" [ref=e2] [href=/checkout] [testid=nav-checkout]`,
				`- link "External" [ref=e3] [href=https://evil.example.com/phish]`,
			}, "\n"),
			"https://staging.example.com/pricing": strings.Join([]string{
				`- button "Start Trial" [ref=e4] [testid=start-trial]`,
				`- link "Deep Page" [ref=e5] [href=/pricing/enterprise]`,
			}, "\n"),
			"https://staging.example.com/checkout": strings.Join([]string{
				`- textbox "Promo Code" [ref=e6] [testid=promo-input]`,
				`- button "Apply Coupon" [ref=e7] [testid=apply-promo]`,
			}, "\n"),
			"https://staging.example.com/pricing/enterprise": `- link "SubDeep" [ref=e8] [href=/pricing/enterprise/quote]`,
			"https://staging.example.com/pricing/enterprise/quote": `- button "Submit" [ref=e9] [testid=quote-btn]`,
		},
	}

	exp := NewExplorer(drv, nil)
	res, err := exp.Explore(context.Background(), Request{
		StartURL:       "https://staging.example.com/",
		AllowedDomains: []string{"staging.example.com"},
		MaxSteps:       3,
		MaxDepth:       1,
		OutDir:         outDir,
		CompileDrafts:  true,
	})
	if err != nil {
		t.Fatalf("Explore failed: %v", err)
	}
	if drv.configured.ActionPolicy == nil || !drv.configured.ActionPolicy.ReadOnly {
		t.Fatalf("expected ProductionReadOnlyPolicy configured on driver, got %+v", drv.configured.ActionPolicy)
	}
	if res.StepsTaken != 3 || res.MaxDepthReached > 1 {
		t.Fatalf("expected StepsTaken=3 MaxDepthReached<=1, got steps=%d depth=%d", res.StepsTaken, res.MaxDepthReached)
	}
	for _, st := range drv.dispatchedSteps {
		if st.Action != "open" {
			t.Fatalf("expected strictly read-only 'open' steps dispatched, got %q", st.Action)
		}
		if st.Input != nil && strings.Contains(st.Input.URL, "evil.example.com") {
			t.Fatalf("off-domain URL dispatched to driver: %s", st.Input.URL)
		}
	}
	if len(res.BlockedURLs) != 1 || res.BlockedURLs[0] != "https://evil.example.com/phish" {
		t.Fatalf("expected off-domain URL recorded in BlockedURLs, got %v", res.BlockedURLs)
	}
	if res.ExplorerSource != "deterministic-fallback" {
		t.Fatalf("expected deterministic-fallback source, got %q", res.ExplorerSource)
	}
	if len(res.Candidates) != 3 {
		t.Fatalf("expected 3 ranked candidates, got %d", len(res.Candidates))
	}
	// /checkout has checkout path + form control -> highest ranked (#1).
	if res.Candidates[0].Rank != 1 || res.Candidates[0].Route != "/checkout" {
		t.Fatalf("expected /checkout ranked #1, got %+v", res.Candidates[0])
	}
	for _, c := range res.Candidates {
		if c.Spec == nil || c.WrittenPath == "" {
			t.Fatalf("expected compiled Spec and WrittenPath, got %+v", c)
		}
		if verrs := spec.Validate(c.Spec); len(verrs) > 0 {
			t.Fatalf("compiled candidate spec invalid (%s): %v", c.ID, verrs)
		}
		if err := generate.EnsureNoEphemeralLocators(c.Spec); err != nil {
			t.Fatalf("compiled candidate spec contains ephemeral locator: %v", err)
		}
		if _, statErr := os.Stat(c.WrittenPath); statErr != nil {
			t.Fatalf("expected written spec at %s: %v", c.WrittenPath, statErr)
		}
	}
}

func TestExploreRole02BlocksMutatingActionsEnforcesNonceAndRespectsCostCap(t *testing.T) {
	drv := &stubExploreDriver{
		snapshotsByURL: map[string]string{
			"https://staging.example.com/": strings.Join([]string{
				`- link "Docs" [ref=e1] [href=/docs]`,
				`- link "Checkout" [ref=e2] [href=/checkout]`,
				`- link "Settings" [ref=e3] [href=/settings]`,
			}, "\n"),
			"https://staging.example.com/docs":     `- heading "Docs"`,
			"https://staging.example.com/checkout": `- button "Pay" [testid=pay-btn]`,
			"https://staging.example.com/settings": `- button "Save" [testid=save-btn]`,
		},
	}

	callCount := 0
	actor := &stubActorProvider{
		name: "actor-p",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			if !strings.Contains(req.UserPrompt, "AGENT_BROWSER_PAGE_CONTENT nonce=") {
				t.Fatalf("expected ADR-009 nonce wrapper in ROLE-02 prompt")
			}
			callCount++
			if callCount == 1 {
				// Attempt unsafe mutating click: Explorer must block and NEVER dispatch.
				return model.ProviderResponse{
					Provider:  "actor-p",
					Model:     "m1",
					TokensIn:  1000,
					TokensOut: 500,
					Content:   `{"command":"click","primaryLocator":{"by":"url","value":"/checkout"},"fallbackLocators":[],"confidence":0.9,"requiresHeaded":false}`,
				}, nil
			}
			return model.ProviderResponse{
				Provider:  "actor-p",
				Model:     "m1",
				TokensIn:  1000,
				TokensOut: 500,
				Content:   `{"command":"open","args":{"url":"/checkout"},"primaryLocator":{"by":"url","value":"/checkout"},"fallbackLocators":[],"confidence":0.95,"requiresHeaded":false}`,
			}, nil
		},
	}

	router := model.NewRoleRouter(model.RouterOptions{
		Providers:         map[model.RoleID][]model.ModelProvider{model.RoleActor: {actor}},
		PricingByProvider: map[string]model.Pricing{"actor-p": {InputPer1M: 10.0, OutputPer1M: 10.0}},
		// Budget allows 1 call ($0.015), then hits ASY-COST-CAP on next ROLE-02 attempt -> deterministic continuation!
		Budget: model.BudgetConfig{MaxUSDPerRun: 0.014},
	})

	exp := NewExplorer(drv, router)
	res, err := exp.Explore(context.Background(), Request{
		StartURL:       "https://staging.example.com/",
		AllowedDomains: []string{"staging.example.com"},
		MaxSteps:       4,
		MaxDepth:       2,
		CompileDrafts:  true,
	})
	if err != nil {
		t.Fatalf("Explore with ROLE-02 + cost cap should continue deterministically, got err=%v", err)
	}
	if res.ExplorerSource != "role-02" {
		t.Fatalf("expected role-02 ExplorerSource, got %q", res.ExplorerSource)
	}
	if len(res.BlockedActions) != 1 || !strings.Contains(res.BlockedActions[0], "click") {
		t.Fatalf("expected blocked mutating 'click' in BlockedActions, got %v", res.BlockedActions)
	}
	for _, st := range drv.dispatchedSteps {
		if st.Action != "open" {
			t.Fatalf("mutating step leaked to driver: %+v", st)
		}
	}
	if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, "\n"), "ASY-COST-CAP") {
		t.Fatalf("expected cost cap warning, got %v", res.Warnings)
	}
	if res.StepsTaken != 4 {
		t.Fatalf("expected deterministic continuation to finish all 4 routes, got %d", res.StepsTaken)
	}
}
