package generate

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
)

type spyProvider struct {
	name     string
	requests []model.RoleRequest
	fn       func(req model.RoleRequest) (model.ProviderResponse, error)
}

func (s *spyProvider) Name() string { return s.name }

func (s *spyProvider) CompleteJSON(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	s.requests = append(s.requests, req)
	return s.fn(req)
}

func TestParseACsFormats(t *testing.T) {
	t.Run("explicit_and_bullet_lines", func(t *testing.T) {
		raw := `
- AC-1: Valid promo code applies 20% discount
* AC-2 - Expired promo code shows inline warning
3. Empty promo input keeps Apply disabled
`
		got := ParseACs(raw, "", "")
		if len(got) != 3 {
			t.Fatalf("expected 3 ACs, got %d (%+v)", len(got), got)
		}
		if got[0].ID != "AC-1" || got[1].ID != "AC-2" || got[2].ID != "AC-3" {
			t.Fatalf("unexpected AC IDs: %+v", got)
		}
	})

	t.Run("story_json_and_pr_diff", func(t *testing.T) {
		story := `{"key":"PAY-142","acceptanceCriteria":["AC-1: Discount shown on summary","User can remove promo code"]}`
		got := ParseACs(story, "PAY-142", "")
		if len(got) != 2 || got[0].ID != "AC-1" || got[1].ID != "AC-2" {
			t.Fatalf("unexpected story JSON ACs: %+v", got)
		}

		diff := `
diff --git a/checkout.tsx b/checkout.tsx
--- a/checkout.tsx
+++ b/checkout.tsx
@@ -10,0 +11,2 @@
+renderPromoBadge(discountPercent)
+showInlinePromoError("Expired coupon")
`
		diffACs := ParseACs("", "PAY-142", diff)
		if len(diffACs) != 2 || !strings.HasPrefix(diffACs[0].ID, "PAY-142-AC-") {
			t.Fatalf("unexpected PR diff ACs: %+v", diffACs)
		}
	})
}

func TestGenerateRejectsEmptyInput(t *testing.T) {
	gen := NewGenerator(nil, nil)
	_, err := gen.Generate(context.Background(), Request{})
	if err == nil {
		t.Fatal("expected ASY-VAL-001 error for empty input")
	}
	var gErr *Error
	if !errors.As(err, &gErr) || gErr.Code != ErrCodeEmptyInput {
		t.Fatalf("expected %s, got %v", ErrCodeEmptyInput, err)
	}
}

func TestGenerateWithMockedRole01Role02ResolvesEphemeralRefsAndEnforcesNonces(t *testing.T) {
	role01Spy := &spyProvider{
		name: "planner-mock",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			return model.ProviderResponse{
				Provider: "planner-mock",
				Model:    "r1-test",
				Content: `{
					"outlines": [
						{
							"title": "Valid promo discount",
							"acRefs": ["AC-1"],
							"steps": [
								{
									"intent": "Enter VALID20 in promo input",
									"action": "fill",
									"targetHint": "promo code input",
									"inputValue": "VALID20"
								},
								{
									"intent": "Click Apply promo button",
									"action": "click",
									"targetHint": "Apply"
								}
							]
						}
					]
				}`,
				TokensIn:  120,
				TokensOut: 80,
			}, nil
		},
	}

	callIdx := 0
	role02Spy := &spyProvider{
		name: "actor-mock",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			callIdx++
			if callIdx == 1 {
				// Return raw @e1 ref to verify SanitizeLocatorChain resolves it to durable ADR-004 locators.
				return model.ProviderResponse{
					Provider: "actor-mock",
					Model:    "actor-test",
					Content: `{
						"command": "fill",
						"primaryLocator": {"by": "ref", "value": "@e1"},
						"fallbackLocators": [],
						"args": {"value": "VALID20"},
						"confidence": 0.93,
						"requiresHeaded": false
					}`,
					TokensIn:  60,
					TokensOut: 40,
				}, nil
			}
			// Return durable role locator + another @snap:e2 ref in fallbacks to ensure @eN is stripped/resolved.
			return model.ProviderResponse{
				Provider: "actor-mock",
				Model:    "actor-test",
				Content: `{
					"command": "click",
					"primaryLocator": {"by": "role", "role": "button", "name": "Apply"},
					"fallbackLocators": [{"by": "ref", "value": "@snap:e2"}],
					"confidence": 0.97,
					"requiresHeaded": false
				}`,
				TokensIn:  60,
				TokensOut: 40,
			}, nil
		},
	}

	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RolePlanner: {role01Spy},
			model.RoleActor:   {role02Spy},
		},
		PricingByProvider: map[string]model.Pricing{
			"planner-mock": {InputPer1M: 1.0, OutputPer1M: 2.0},
			"actor-mock":   {InputPer1M: 0.5, OutputPer1M: 1.0},
		},
	})

	compactSnap := `{
		"success": true,
		"data": {
			"refs": {
				"e1": {"role": "textbox", "name": "Promo Code", "testId": "promo-input", "placeholder": "Enter code"},
				"e2": {"role": "button", "name": "Apply", "testId": "promo-apply-btn", "css": "#promo-apply-btn"}
			}
		}
	}`

	gen := NewGenerator(router, nil)
	res, err := gen.Generate(context.Background(), Request{
		ACText:      "AC-1: Entering VALID20 applies promo discount",
		StoryID:     "PAY-142",
		URL:         "http://127.0.0.1:4173/checkout",
		RawSnapshot: compactSnap,
	})
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	if res.PlannerSource != "role-01" || res.CompilerSource != "role-02" {
		t.Fatalf("unexpected sources: planner=%s compiler=%s", res.PlannerSource, res.CompilerSource)
	}
	if res.Spec == nil {
		t.Fatal("expected non-nil Spec")
	}
	if len(spec.Validate(res.Spec)) != 0 {
		t.Fatalf("expected valid spec, got errors: %+v", spec.Validate(res.Spec))
	}
	if len(res.Spec.Metadata.ACRefs) < 2 || res.Spec.Metadata.ACRefs[0] != "PAY-142" || res.Spec.Metadata.ACRefs[1] != "AC-1" {
		t.Fatalf("expected acRefs linking story and AC-1, got %+v", res.Spec.Metadata.ACRefs)
	}
	if len(role01Spy.requests) != 1 || !strings.Contains(role01Spy.requests[0].UserPrompt, "AGENT_BROWSER_PAGE_CONTENT") {
		t.Fatalf("expected ADR-009 nonce wrapper on ROLE-01 prompt")
	}
	if len(role02Spy.requests) != 2 || !strings.Contains(role02Spy.requests[0].UserPrompt, "AGENT_BROWSER_PAGE_CONTENT") {
		t.Fatalf("expected ADR-009 nonce wrapper on ROLE-02 prompts")
	}

	// Ensure compiled steps contain durable locators and zero raw @eN refs.
	if strings.Contains(res.SpecJSON, "@e1") || strings.Contains(res.SpecJSON, "@e2") || strings.Contains(res.SpecJSON, "@snap:") {
		t.Fatalf("compiled SpecJSON must never contain raw @eN refs:\n%s", res.SpecJSON)
	}
	// step_1 is open, step_2 is fill promo, step_3 is click Apply.
	fillStep := res.Spec.Steps[1]
	if fillStep.Target == nil || fillStep.Target.Primary.By != "testid" || fillStep.Target.Primary.Value != "promo-input" {
		t.Fatalf("expected @e1 to resolve to testid=promo-input, got %+v", fillStep.Target)
	}
	clickStep := res.Spec.Steps[2]
	if clickStep.Target == nil || len(clickStep.Target.Fallbacks) == 0 {
		t.Fatalf("expected enriched fallbacks from @snap:e2, got %+v", clickStep.Target)
	}
	if len(clickStep.Assertions) == 0 || clickStep.Assertions[0].ACClauseID != "AC-1" {
		t.Fatalf("expected assertion linked to AC-1, got %+v", clickStep.Assertions)
	}
	if res.CostUSD <= 0 {
		t.Fatalf("expected positive CostUSD tracking, got %f", res.CostUSD)
	}
}

func TestGenerateRejectsUnresolvableEphemeralLocator(t *testing.T) {
	role02Bad := &spyProvider{
		name: "actor-bad",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			return model.ProviderResponse{
				Provider: "actor-bad",
				Model:    "actor-test",
				Content: `{
					"command": "click",
					"primaryLocator": {"by": "ref", "value": "@e99"},
					"fallbackLocators": [],
					"confidence": 0.42,
					"requiresHeaded": false
				}`,
			}, nil
		},
	}

	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RoleActor: {role02Bad},
		},
	})

	gen := NewGenerator(router, nil)
	_, err := gen.Generate(context.Background(), Request{
		ACText: "AC-1: Click Save button",
		Outlines: []TestOutline{{
			Title:  "Save changes",
			ACRefs: []string{"AC-1"},
			Steps:  []OutlineStep{{Intent: "Click Save", Action: "click", TargetHint: "Save"}},
		}},
		RawSnapshot: `- button "Cancel" [ref=e1]`,
	})
	if err == nil {
		t.Fatal("expected ASY-GEN-EPHEMERAL error when @e99 cannot be resolved")
	}
	var gErr *Error
	if !errors.As(err, &gErr) || gErr.Code != ErrCodeEphemeralLocator {
		t.Fatalf("expected %s, got %v", ErrCodeEphemeralLocator, err)
	}
}

func TestGenerateDraftOnlySelectionAndOfflineDeterministicFallback(t *testing.T) {
	gen := NewGenerator(nil, nil)

	draft, err := gen.Generate(context.Background(), Request{
		ACText:    "AC-1: Apply valid coupon\nAC-2: Show expired coupon banner",
		URL:       "http://127.0.0.1:4173",
		DraftOnly: true,
	})
	if err != nil {
		t.Fatalf("draft Generate failed: %v", err)
	}
	if draft.Spec != nil || len(draft.Outlines) != 2 || draft.PlannerSource != "deterministic-fallback" {
		t.Fatalf("unexpected draft result: %+v", draft)
	}

	compiled, err := gen.Generate(context.Background(), Request{
		ACText:        "AC-1: Apply valid coupon\nAC-2: Show expired coupon banner",
		URL:           "http://127.0.0.1:4173",
		SelectedACIDs: []string{"AC-2"},
		Outlines:      draft.Outlines,
		RawSnapshot:   `- banner "Expired coupon banner" [ref=e5] [testid=coupon-expired]`,
	})
	if err != nil {
		t.Fatalf("selected compile failed: %v", err)
	}
	if compiled.Spec == nil || len(compiled.Spec.Metadata.ACRefs) != 1 || compiled.Spec.Metadata.ACRefs[0] != "AC-2" {
		t.Fatalf("expected only AC-2 compiled, got acRefs=%+v", compiled.Spec.Metadata)
	}
	var rawSpec map[string]any
	if err := json.Unmarshal([]byte(compiled.SpecJSON), &rawSpec); err != nil {
		t.Fatalf("invalid SpecJSON: %v", err)
	}
}

func TestBrowserSnapshotSourceCapturesAndClosesSession(t *testing.T) {
	var commands [][]string
	src := &BrowserSnapshotSource{
		Binary: "agent-browser",
		Runner: func(_ context.Context, _ string, args []string, _ []string) (driver.CommandOutput, error) {
			commands = append(commands, args)
			if len(args) >= 4 && args[3] == "snapshot" {
				return driver.CommandOutput{
					Stdout: `{"success":true,"data":{"refs":{"e3":{"role":"button","name":"Checkout","testId":"checkout-btn"}}}}`,
				}, nil
			}
			return driver.CommandOutput{Stdout: `{"success":true}`}, nil
		},
	}

	_, nodes, err := src.CaptureSnapshot(context.Background(), "http://127.0.0.1:4173")
	if err != nil {
		t.Fatalf("CaptureSnapshot failed: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Ref != "@e3" || nodes[0].TestID != "checkout-btn" {
		t.Fatalf("unexpected snapshot nodes: %+v", nodes)
	}
	if len(commands) != 3 {
		t.Fatalf("expected open, snapshot, close (3 calls), got %d (%+v)", len(commands), commands)
	}
	last := commands[2]
	if last[len(last)-1] != "close" {
		t.Fatalf("expected session close command, got %+v", last)
	}
}

func TestGenerateForwardsDesignImagesAndRejectsInvalid(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngB64 := base64.StdEncoding.EncodeToString(buf.Bytes())

	planner := &spyProvider{
		name: "figma-planner",
		fn: func(_ model.RoleRequest) (model.ProviderResponse, error) {
			return model.ProviderResponse{
				Provider: "figma-planner",
				Model:    "vision-m",
				Content:  `{"outlines":[{"title":"Checkout Promo Figma Flow","acRefs":["PAY-7#AC-1"],"steps":[{"intent":"Click Apply button matching mockup","action":"click","targetHint":"Apply"}]}]}`,
			}, nil
		},
	}
	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{model.RolePlanner: {planner}},
	})
	gen := NewGenerator(router, nil)

	res, err := gen.Generate(context.Background(), Request{
		StoryID: "PAY-7",
		URL:     "http://127.0.0.1:4173",
		Images: []model.ImageAttachment{
			{Label: "checkout-figma.png", MediaType: "image/png", Data: pngB64},
		},
		DraftOnly: true,
	})
	if err != nil {
		t.Fatalf("Generate with image failed: %v", err)
	}
	if len(res.Outlines) != 1 || len(res.ACs) != 1 {
		t.Fatalf("expected 1 seeded AC and 1 outline, got %+v", res)
	}
	if len(planner.requests) != 1 || len(planner.requests[0].Images) != 1 || planner.requests[0].Images[0].Label != "checkout-figma.png" {
		t.Fatalf("expected ROLE-01 to receive attached Figma image, got %+v", planner.requests)
	}

	// Reject malformed/non-image base64 cleanly with ASY-IMG-INVALID.
	_, badErr := gen.Generate(context.Background(), Request{
		ACText: "AC-1: Test",
		Images: []model.ImageAttachment{
			{Label: "bad.png", MediaType: "image/png", Data: "bm90LWEtcG5nCg=="},
		},
	})
	var gErr *Error
	if !errors.As(badErr, &gErr) || gErr.Code != ErrCodeInvalidImage {
		t.Fatalf("expected %s, got %v", ErrCodeInvalidImage, badErr)
	}
}

func TestGenerateRetriesRole02AndSucceedsOnLaterAttempt(t *testing.T) {
	calls := 0
	role02Spy := &spyProvider{
		name: "actor-retry",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			calls++
			if calls == 1 {
				return model.ProviderResponse{
					Provider: "actor-retry",
					Model:    "actor-test",
					Content: `{
						"command": "click",
						"primaryLocator": {"by": "ref", "value": "@e99"},
						"fallbackLocators": [],
						"confidence": 0.30,
						"requiresHeaded": false
					}`,
				}, nil
			}
			if !strings.Contains(req.UserPrompt, "previousError") {
				t.Fatalf("expected second attempt prompt to include previousError, got: %s", req.UserPrompt)
			}
			return model.ProviderResponse{
				Provider: "actor-retry",
				Model:    "actor-test",
				Content: `{
					"command": "click",
					"primaryLocator": {"by": "testid", "value": "save-btn"},
					"fallbackLocators": [],
					"confidence": 0.94,
					"requiresHeaded": false
				}`,
			}, nil
		},
	}

	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RoleActor: {role02Spy},
		},
	})

	gen := NewGenerator(router, nil)
	res, err := gen.Generate(context.Background(), Request{
		ACText: "AC-1: Click Save button",
		Outlines: []TestOutline{{
			Title:  "Save changes",
			ACRefs: []string{"AC-1"},
			Steps:  []OutlineStep{{Intent: "Click Save", Action: "click", TargetHint: "Save"}},
		}},
		RawSnapshot: `- button "Save" [ref=e1] [testid=save-btn]`,
	})
	if err != nil {
		t.Fatalf("expected retry attempt 2 to succeed, got error: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 ROLE-02 attempts, got %d", calls)
	}
	var clickMeta *StepCompilationMeta
	for i := range res.StepMeta {
		if res.StepMeta[i].Source == "role-02" {
			clickMeta = &res.StepMeta[i]
			break
		}
	}
	if clickMeta == nil || clickMeta.StepID != "step_2" || clickMeta.Attempts != 2 || clickMeta.NeedsManualPick {
		t.Fatalf("unexpected StepCompilationMeta after retry: %+v", res.StepMeta)
	}
}

func TestGeneratePausesForManualPickAfterThreeRole02Attempts(t *testing.T) {
	calls := 0
	role02Bad := &spyProvider{
		name: "actor-always-bad",
		fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
			calls++
			return model.ProviderResponse{
				Provider: "actor-always-bad",
				Model:    "actor-test",
				Content: `{
					"command": "click",
					"primaryLocator": {"by": "ref", "value": "@e99"},
					"fallbackLocators": [],
					"confidence": 0.25,
					"requiresHeaded": false
				}`,
			}, nil
		},
	}

	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RoleActor: {role02Bad},
		},
	})

	gen := NewGenerator(router, nil)
	res, err := gen.Generate(context.Background(), Request{
		ACText:              "AC-1: Click Save button",
		AllowManualTakeover: true,
		Outlines: []TestOutline{{
			Title:  "Save changes",
			ACRefs: []string{"AC-1"},
			Steps:  []OutlineStep{{Intent: "Click Save", Action: "click", TargetHint: "Save"}},
		}},
		RawSnapshot: `- button "Cancel" [ref=e1]`,
	})
	if err != nil {
		t.Fatalf("expected AllowManualTakeover=true to pause cleanly instead of erroring, got: %v", err)
	}
	if calls != MaxRole02StepAttempts {
		t.Fatalf("expected %d ROLE-02 attempts, got %d", MaxRole02StepAttempts, calls)
	}
	if res.Spec == nil || len(spec.Validate(res.Spec)) != 0 {
		t.Fatalf("expected valid paused spec, got errors: %+v", spec.Validate(res.Spec))
	}
	if strings.Contains(res.SpecJSON, "@e99") {
		t.Fatalf("paused SpecJSON must not leak ephemeral @e99 ref:\n%s", res.SpecJSON)
	}
	if res.CompilerSource != "paused-manual-pick" {
		t.Fatalf("expected compilerSource paused-manual-pick, got %q", res.CompilerSource)
	}
	var pausedMeta *StepCompilationMeta
	for i := range res.StepMeta {
		if res.StepMeta[i].NeedsManualPick {
			pausedMeta = &res.StepMeta[i]
			break
		}
	}
	if pausedMeta == nil || pausedMeta.Attempts != MaxRole02StepAttempts || pausedMeta.Source != "paused-manual-pick" || pausedMeta.ManualPickReason == "" {
		t.Fatalf("expected StepCompilationMeta with NeedsManualPick=true and Attempts=3, got %+v", res.StepMeta)
	}
}
