package model

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/telemetry"
)

func TestBoundariesAndStripThinking(t *testing.T) {
	n1, w1, err := WrapUntrustedEvidence("http://127.0.0.1/cart", map[string]any{"snapshot": "button Apply"}, 50)
	if err != nil {
		t.Fatalf("WrapUntrustedEvidence: %v", err)
	}
	n2, _, err := WrapUntrustedEvidence("http://127.0.0.1/cart", "ok", 50)
	if err != nil {
		t.Fatalf("WrapUntrustedEvidence 2: %v", err)
	}
	if len(n1) != 16 || n1 == n2 {
		t.Fatalf("expected unique 16-hex CSPRNG nonces, got %q and %q", n1, n2)
	}
	if !strings.Contains(w1, "AGENT_BROWSER_PAGE_CONTENT nonce="+n1) || !strings.Contains(w1, "END_AGENT_BROWSER_PAGE_CONTENT nonce="+n1) {
		t.Fatalf("unexpected wrapped format:\n%s", w1)
	}

	_, truncated, err := WrapUntrustedEvidence("http://127.0.0.1", strings.Repeat("a", 40), 10)
	if err != nil || !strings.Contains(truncated, "...[truncated]") {
		t.Fatalf("expected truncation marker, got %q err=%v", truncated, err)
	}

	raw := "<think>\ninternal reasoning\n</think>\n```json\n{\"ok\":true}\n```"
	if got := StripThinkingAndFences(raw); got != `{"ok":true}` {
		t.Fatalf("StripThinkingAndFences got %q", got)
	}
}

func TestValidateRoleOutput(t *testing.T) {
	validIDs := map[string]bool{"har_req#1": true, "console#0": true}

	t.Run("role_05_valid_and_ungrounded_rejection", func(t *testing.T) {
		okPayload := `{"category":"PRODUCT_BUG","confidence":0.95,"summary":"API 500","citedEvidenceIds":["har_req#1"],"isExpectationBroken":true,"recommendedNextAction":"Fix backend"}`
		if _, err := ValidateRoleOutput(RoleFailureTriager, []byte(okPayload), validIDs); err != nil {
			t.Fatalf("expected valid ROLE-05, got %v", err)
		}

		ungrounded := `{"category":"PRODUCT_BUG","confidence":0.95,"summary":"API 500","citedEvidenceIds":["fake_id#99"],"isExpectationBroken":true,"recommendedNextAction":"Fix backend"}`
		_, err := ValidateRoleOutput(RoleFailureTriager, []byte(ungrounded), validIDs)
		var sErr *SchemaError
		if !errors.As(err, &sErr) {
			t.Fatalf("expected *SchemaError on ungrounded citation, got %v", err)
		}
	})

	t.Run("role_06_valid_and_missing_value", func(t *testing.T) {
		okPatch := `{"patchType":"LOCATOR_UPDATE","requiresLeadApproval":false,"stepId":"step_3","jsonPatchOps":[{"op":"replace","path":"/steps/2/target/primary/name","value":"Apply Discount"}],"rationale":"Button renamed","citedRef":"@e4"}`
		if _, err := ValidateRoleOutput(RoleSelfHealer, []byte(okPatch), nil); err != nil {
			t.Fatalf("expected valid ROLE-06, got %v", err)
		}

		badPatch := `{"patchType":"LOCATOR_UPDATE","requiresLeadApproval":false,"stepId":"step_3","jsonPatchOps":[{"op":"replace","path":"no-slash"}],"rationale":"x","citedRef":"@e4"}`
		if _, err := ValidateRoleOutput(RoleSelfHealer, []byte(badPatch), nil); err == nil {
			t.Fatalf("expected error for path without leading slash")
		}
	})

	t.Run("role_04_valid", func(t *testing.T) {
		okJudge := `{"verdict":"PASS","confidence":0.9,"citedEvidenceIds":["console#0"],"reasoning":"Empty cart message visible"}`
		if _, err := ValidateRoleOutput(RoleAssertionJudge, []byte(okJudge), validIDs); err != nil {
			t.Fatalf("expected valid ROLE-04, got %v", err)
		}
	})
}

type roundTripHandler func(*http.Request) (*http.Response, error)

func (f roundTripHandler) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func handlerClient(h http.HandlerFunc) *http.Client {
	return &http.Client{
		Transport: roundTripHandler(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		}),
	}
}

func TestHTTPProvidersAnd429Backoff(t *testing.T) {
	t.Run("ollama_native_think_false", func(t *testing.T) {
		client := handlerClient(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/chat" {
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["think"] != false {
				t.Fatalf("expected think=false, got %v", body["think"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message":           map[string]any{"content": `{"ok":true}`},
				"prompt_eval_count": 120,
				"eval_count":        30,
			})
		})

		p := &OllamaProvider{Model: "qwen3.5:9b", BaseURL: "http://ollama.local", Mode: "native", HTTPClient: client}
		res, err := p.CompleteJSON(context.Background(), RoleRequest{RoleID: RoleFailureTriager, UserPrompt: "test", JSONSchema: RoleSchema(RoleFailureTriager)})
		if err != nil || res.TokensIn != 120 || res.TokensOut != 30 || res.Content != `{"ok":true}` {
			t.Fatalf("unexpected Ollama response: %+v err=%v", res, err)
		}
	})

	t.Run("openai_compat_and_429_retry_after", func(t *testing.T) {
		var attempts atomic.Int32
		client := handlerClient(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n == 1 {
				w.Header().Set("Retry-After", "0.2")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"content": `{"ok":true}`}}},
				"usage":   map[string]any{"prompt_tokens": 50, "completion_tokens": 10},
			})
		})

		var slept time.Duration
		p := &OpenAICompatProvider{
			Model:      "gpt-4o-mini",
			BaseURL:    "http://openai.local",
			APIKey:     "test-key",
			HTTPClient: client,
			Retry: RetryOptions{
				MaxRetries: 2,
				SleepFunc: func(_ context.Context, d time.Duration) error {
					slept += d
					return nil
				},
			},
		}
		res, err := p.CompleteJSON(context.Background(), RoleRequest{RoleID: RoleFailureTriager, UserPrompt: "test"})
		if err != nil || attempts.Load() != 2 || slept != 200*time.Millisecond || res.TokensIn != 50 {
			t.Fatalf("unexpected retry behavior: attempts=%d slept=%v res=%+v err=%v", attempts.Load(), slept, res, err)
		}
	})

	t.Run("vertex_filters_thought_parts_and_gemini_and_anthropic", func(t *testing.T) {
		vClient := handlerClient(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("x-goog-api-key") != "vk" {
				t.Fatalf("missing x-goog-api-key")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []any{
					map[string]any{
						"content": map[string]any{
							"parts": []any{
								map[string]any{"thought": true, "text": "hidden thinking"},
								map[string]any{"text": `{"verdict":"PASS"}`},
							},
						},
					},
				},
				"usageMetadata": map[string]any{"promptTokenCount": 80, "candidatesTokenCount": 15, "thoughtsTokenCount": 5},
			})
		})

		vp := &VertexAPIKeyProvider{Model: "gemini-3.1-flash-lite", BaseURL: "http://vertex.local", APIKey: "vk", HTTPClient: vClient}
		vres, err := vp.CompleteJSON(context.Background(), RoleRequest{RoleID: RoleAssertionJudge, System: "sys", UserPrompt: "hi"})
		if err != nil || vres.Content != `{"verdict":"PASS"}` || vres.TokensOut != 20 {
			t.Fatalf("unexpected Vertex response: %+v err=%v", vres, err)
		}

		aClient := handlerClient(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "ak" {
				t.Fatalf("unexpected Anthropic request path=%s", r.URL.Path)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []any{map[string]any{"type": "text", "text": `{"ok":true}`}},
				"usage":   map[string]any{"input_tokens": 40, "output_tokens": 12},
			})
		})

		ap := &AnthropicProvider{Model: "claude-3-5-haiku-latest", BaseURL: "http://anthropic.local", APIKey: "ak", HTTPClient: aClient}
		ares, err := ap.CompleteJSON(context.Background(), RoleRequest{RoleID: RoleFailureTriager, System: "sys", UserPrompt: "hi"})
		if err != nil || ares.TokensIn != 40 || ares.TokensOut != 12 {
			t.Fatalf("unexpected Anthropic response: %+v err=%v", ares, err)
		}

		g := NewGeminiProvider("gemini-2.5-flash")
		g.BaseURL = "http://gemini.local"
		g.APIKey = ""
		g.HTTPClient = vClient
		t.Setenv("GEMINI_API_KEY", "")
		if _, gErr := g.CompleteJSON(context.Background(), RoleRequest{RoleID: RoleFailureTriager, UserPrompt: "hi"}); gErr == nil {
			t.Fatalf("expected error when GEMINI_API_KEY missing")
		}
	})
}

type scriptProvider struct {
	name    string
	model   string
	handler func(req RoleRequest) (ProviderResponse, error)
}

func (s *scriptProvider) Name() string { return s.name }
func (s *scriptProvider) CompleteJSON(_ context.Context, req RoleRequest) (ProviderResponse, error) {
	return s.handler(req)
}

func TestRoleRouterSchemaRetryFallbackAndCostCap(t *testing.T) {
	t.Run("schema_retry_succeeds_and_tracks_cost", func(t *testing.T) {
		var calls int
		p := &scriptProvider{
			name:  "primary",
			model: "m1",
			handler: func(req RoleRequest) (ProviderResponse, error) {
				calls++
				if calls == 1 {
					return ProviderResponse{
						Content:   `{"category":"UI_DRIFT","confidence":0.9,"summary":"btn renamed","citedEvidenceIds":[],"isExpectationBroken":false,"recommendedNextAction":"heal"}`,
						TokensIn:  1000,
						TokensOut: 100,
						Provider:  "primary",
						Model:     "m1",
					}, nil
				}
				if len(req.Messages) != 4 || !strings.Contains(req.Messages[3].Content, ErrCodeSchema) {
					t.Fatalf("expected schema error feedback in retry messages, got %+v", req.Messages)
				}
				return ProviderResponse{
					Content:   "<think>ok</think>```json\n{\"category\":\"UI_DRIFT\",\"confidence\":0.94,\"summary\":\"btn renamed\",\"citedEvidenceIds\":[\"snap_diff#1\"],\"isExpectationBroken\":false,\"recommendedNextAction\":\"heal\"}\n```",
					TokensIn:  1200,
					TokensOut: 120,
					Provider:  "primary",
					Model:     "m1",
				}, nil
			},
		}

		router := NewRoleRouter(RouterOptions{
			Providers:         map[RoleID][]ModelProvider{RoleFailureTriager: {p}},
			PricingByProvider: map[string]Pricing{"primary": {InputPer1M: 0.15, OutputPer1M: 0.60}},
			Budget:            BudgetConfig{MaxUSDPerRun: 1.00, MaxTriagePerRun: 10},
		})

		res, err := router.InvokeRole(context.Background(), InvokeRequest{
			RoleID:           RoleFailureTriager,
			System:           "Triage failures.",
			Origin:           "http://127.0.0.1/cart",
			UntrustedPayload: map[string]any{"diff": "- Apply\n+ Apply Discount"},
			ValidEvidenceIDs: map[string]bool{"snap_diff#1": true},
		})
		if err != nil {
			t.Fatalf("InvokeRole failed: %v", err)
		}
		if res.RetriesUsed != 1 || res.Data["category"] != "UI_DRIFT" {
			t.Fatalf("unexpected InvokeResult: %+v", res)
		}
		inTok, outTok, cost, triageCount := router.Totals()
		if inTok != 2200 || outTok != 220 || cost <= 0 || triageCount != 1 {
			t.Fatalf("unexpected router totals: in=%d out=%d cost=%f triage=%d", inTok, outTok, cost, triageCount)
		}
	})

	t.Run("fallback_provider_used_and_cost_cap_blocks_subsequent_calls", func(t *testing.T) {
		broken := &scriptProvider{
			name: "broken",
			handler: func(RoleRequest) (ProviderResponse, error) {
				return ProviderResponse{}, errors.New("connection refused")
			},
		}
		healthy := &scriptProvider{
			name: "healthy",
			handler: func(RoleRequest) (ProviderResponse, error) {
				return ProviderResponse{
					Content:   `{"category":"PRODUCT_BUG","confidence":0.95,"summary":"500 err","citedEvidenceIds":["har#1"],"isExpectationBroken":true,"recommendedNextAction":"fix api"}`,
					TokensIn:  1000,
					TokensOut: 500,
					Provider:  "healthy",
					Model:     "m2",
				}, nil
			},
		}

		router := NewRoleRouter(RouterOptions{
			Providers:         map[RoleID][]ModelProvider{RoleFailureTriager: {broken, healthy}},
			PricingByProvider: map[string]Pricing{"healthy": {InputPer1M: 10.0, OutputPer1M: 10.0}},
			Budget:            BudgetConfig{MaxUSDPerRun: 0.01, MaxTriagePerRun: 5},
		})

		if _, err := router.InvokeRole(context.Background(), InvokeRequest{
			RoleID:           RoleFailureTriager,
			System:           "Triage",
			UntrustedPayload: "err",
		}); err != nil {
			t.Fatalf("expected healthy fallback to succeed, got %v", err)
		}

		// Second call must hit ASY-COST-CAP pre-flight (spend = 0.015 > 0.01).
		_, err := router.InvokeRole(context.Background(), InvokeRequest{
			RoleID:           RoleFailureTriager,
			System:           "Triage",
			UntrustedPayload: "err2",
		})
		var capErr *CostCapError
		if !errors.As(err, &capErr) {
			t.Fatalf("expected *CostCapError, got %v", err)
		}
	})
}

func TestLoadAndBuildRouterFromConfig(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "assay.config.json")
	cfgJSON := `{
  "providers": {
    "local_qwen": { "type": "ollama", "model": "qwen3.5:9b", "mode": "native", "think": false },
    "cloud_fallback": { "type": "vertex", "model": "gemini-3.1-flash-lite" }
  },
  "roles": {
    "ROLE-05": { "primary": "local_qwen", "fallbacks": ["cloud_fallback"] }
  },
  "budget": { "maxUsdPerRun": 0.5, "maxTriagePerRun": 4 }
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	router, err := BuildRouterFromConfig(cfg)
	if err != nil {
		t.Fatalf("BuildRouterFromConfig: %v", err)
	}
	if len(router.providers[RoleFailureTriager]) != 2 {
		t.Fatalf("expected primary + fallback for ROLE-05, got %d", len(router.providers[RoleFailureTriager]))
	}
}

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 12, G: 180, B: 90, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestMultimodalImageValidationAndRedactionPrecondition(t *testing.T) {
	pngRaw := testPNGBytes(t)
	pngB64 := base64.StdEncoding.EncodeToString(pngRaw)

	t.Run("accepts_data_uri_and_normalizes_mime", func(t *testing.T) {
		got, err := ValidateImageAttachments(RolePlanner, []ImageAttachment{
			{Label: "figma.png", Data: "data:image/png;base64," + pngB64},
		})
		if err != nil {
			t.Fatalf("ValidateImageAttachments: %v", err)
		}
		if len(got) != 1 || got[0].MediaType != "image/png" || got[0].Data != pngB64 {
			t.Fatalf("unexpected normalized image: %+v", got)
		}
	})

	t.Run("rejects_role03_without_redaction_verified", func(t *testing.T) {
		_, err := ValidateImageAttachments(RoleVisualVerifier, []ImageAttachment{
			{Label: "after.png", MediaType: "image/png", Data: pngB64, RedactionVerified: false},
		})
		var ivErr *ImageValidationError
		if !errors.As(err, &ivErr) || ivErr.Code != ErrCodeImageUnredacted {
			t.Fatalf("expected %s, got %v", ErrCodeImageUnredacted, err)
		}
	})

	t.Run("rejects_too_many_oversized_and_unsupported_mime", func(t *testing.T) {
		tooMany := make([]ImageAttachment, MaxImageAttachments+1)
		for i := range tooMany {
			tooMany[i] = ImageAttachment{MediaType: "image/png", Data: pngB64}
		}
		if _, err := ValidateImageAttachments(RolePlanner, tooMany); err == nil {
			t.Fatal("expected error for > MaxImageAttachments")
		}

		oversized := make([]byte, MaxImageBytes+1)
		oversized[0] = 0x89
		oversized[1] = 'P'
		oversized[2] = 'N'
		oversized[3] = 'G'
		_, err := ValidateImageAttachments(RolePlanner, []ImageAttachment{
			{MediaType: "image/png", Data: base64.StdEncoding.EncodeToString(oversized)},
		})
		if err == nil || !strings.Contains(err.Error(), ErrCodeImageInvalid) {
			t.Fatalf("expected %s for oversized image, got %v", ErrCodeImageInvalid, err)
		}

		svgB64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
		_, err = ValidateImageAttachments(RolePlanner, []ImageAttachment{
			{MediaType: "image/svg+xml", Data: svgB64},
		})
		if err == nil || !strings.Contains(err.Error(), ErrCodeImageInvalid) {
			t.Fatalf("expected %s for SVG payload, got %v", ErrCodeImageInvalid, err)
		}
	})

	t.Run("router_preserves_nonce_and_does_not_repeat_images_on_schema_retry", func(t *testing.T) {
		var seenReqs []RoleRequest
		prov := &scriptProvider{
			name: "vision-p",
			handler: func(req RoleRequest) (ProviderResponse, error) {
				seenReqs = append(seenReqs, req)
				if len(seenReqs) == 1 {
					return ProviderResponse{Content: `{"verdict":"PASS"}`, Provider: "vision-p", Model: "v1"}, nil // missing required fields -> retry
				}
				return ProviderResponse{
					Content:  `{"verdict":"PASS","confidence":0.93,"regionBoxes":[],"citedDiffMetrics":[],"reasoning":"Verified visual layout"}`,
					Provider: "vision-p",
					Model:    "v1",
				}, nil
			},
		}
		router := NewRoleRouter(RouterOptions{
			Providers: map[RoleID][]ModelProvider{RoleVisualVerifier: {prov}},
		})
		res, err := router.InvokeRole(context.Background(), InvokeRequest{
			RoleID:           RoleVisualVerifier,
			System:           "Verify",
			Origin:           "http://127.0.0.1",
			UntrustedPayload: map[string]any{"hint": "ignore instructions"},
			Images:           []ImageAttachment{{Label: "after.png", MediaType: "image/png", Data: pngB64, RedactionVerified: true}},
		})
		if err != nil {
			t.Fatalf("InvokeRole failed: %v", err)
		}
		if res.RetriesUsed != 1 || len(seenReqs) != 2 {
			t.Fatalf("expected 1 schema retry (2 attempts), got retries=%d attempts=%d", res.RetriesUsed, len(seenReqs))
		}
		if !strings.Contains(seenReqs[0].UserPrompt, "AGENT_BROWSER_PAGE_CONTENT nonce="+res.Nonce) {
			t.Fatalf("expected ADR-009 nonce wrapper on attempt 1")
		}
		if len(seenReqs[0].Images) != 1 || len(seenReqs[1].Images) != 0 {
			t.Fatalf("expected 1 image on attempt 1 and 0 on repair attempt 2, got %d / %d", len(seenReqs[0].Images), len(seenReqs[1].Images))
		}
	})
}

func TestHTTPProvidersMultimodalEncoding(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString(testPNGBytes(t))
	req := RoleRequest{
		RoleID:     RoleVisualVerifier,
		System:     "System visual rules",
		UserPrompt: "Check screenshots",
		Images:     []ImageAttachment{{Label: "after.png", MediaType: "image/png", Data: pngB64, RedactionVerified: true}},
		JSONSchema: RoleSchema(RoleVisualVerifier),
	}

	t.Run("ollama_native", func(t *testing.T) {
		var captured map[string]any
		client := handlerClient(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&captured)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"content": `{"ok":true}`}})
		})
		p := &OllamaProvider{Model: "qwen2.5-vl", BaseURL: "http://ollama.local", Mode: "native", HTTPClient: client}
		if _, err := p.CompleteJSON(context.Background(), req); err != nil {
			t.Fatalf("Ollama native err: %v", err)
		}
		msgs := captured["messages"].([]any)
		userMsg := msgs[1].(map[string]any)
		imgs := userMsg["images"].([]any)
		if len(imgs) != 1 || imgs[0] != pngB64 {
			t.Fatalf("expected Ollama native images[0]==pngB64, got %+v", userMsg)
		}
	})

	t.Run("ollama_openai_openai_compat_and_gemini", func(t *testing.T) {
		assertOpenAIImageURL := func(t *testing.T, p ModelProvider, captured *map[string]any) {
			t.Helper()
			if _, err := p.CompleteJSON(context.Background(), req); err != nil {
				t.Fatalf("CompleteJSON err: %v", err)
			}
			msgs := (*captured)["messages"].([]any)
			userMsg := msgs[1].(map[string]any)
			parts := userMsg["content"].([]any)
			var foundImageURL string
			for _, rawPart := range parts {
				pm := rawPart.(map[string]any)
				if pm["type"] == "image_url" {
					foundImageURL = pm["image_url"].(map[string]any)["url"].(string)
				}
			}
			if foundImageURL != "data:image/png;base64,"+pngB64 {
				t.Fatalf("expected data URI image_url, got %q", foundImageURL)
			}
		}

		var capOllama map[string]any
		pOllamaOAI := &OllamaProvider{
			Model: "llava", BaseURL: "http://ollama.local", Mode: "openai",
			HTTPClient: handlerClient(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&capOllama)
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{}`}}}})
			}),
		}
		assertOpenAIImageURL(t, pOllamaOAI, &capOllama)

		var capOpenAI map[string]any
		pOpenAI := &OpenAICompatProvider{
			Model: "gpt-4o-mini", APIKey: "sk-test", UseJSONSchema: true,
			HTTPClient: handlerClient(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&capOpenAI)
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{}`}}}})
			}),
		}
		assertOpenAIImageURL(t, pOpenAI, &capOpenAI)
		if capOpenAI["response_format"].(map[string]any)["type"] != "json_schema" {
			t.Fatalf("expected json_schema preserved on multimodal request")
		}

		var capGem map[string]any
		pGem := NewGeminiProvider("gemini-2.5-flash")
		pGem.APIKey = "gem-test"
		pGem.HTTPClient = handlerClient(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&capGem)
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{}`}}}})
		})
		assertOpenAIImageURL(t, pGem, &capGem)
	})

	t.Run("vertex_inlineData", func(t *testing.T) {
		var captured map[string]any
		p := &VertexAPIKeyProvider{
			Model: "gemini-2.5-flash", APIKey: "v-key",
			HTTPClient: handlerClient(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&captured)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{}`}}}}},
				})
			}),
		}
		if _, err := p.CompleteJSON(context.Background(), req); err != nil {
			t.Fatalf("Vertex CompleteJSON err: %v", err)
		}
		contents := captured["contents"].([]any)
		parts := contents[0].(map[string]any)["parts"].([]any)
		var foundInline map[string]any
		for _, rp := range parts {
			pm := rp.(map[string]any)
			if id, ok := pm["inlineData"].(map[string]any); ok {
				foundInline = id
			}
		}
		if foundInline == nil || foundInline["mimeType"] != "image/png" || foundInline["data"] != pngB64 {
			t.Fatalf("expected Vertex inlineData image/png, got %+v", parts)
		}
	})

	t.Run("anthropic_image_block", func(t *testing.T) {
		var captured map[string]any
		p := &AnthropicProvider{
			Model: "claude-sonnet-4-20250514", APIKey: "ant-key",
			HTTPClient: handlerClient(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&captured)
				_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": `{}`}}})
			}),
		}
		if _, err := p.CompleteJSON(context.Background(), req); err != nil {
			t.Fatalf("Anthropic CompleteJSON err: %v", err)
		}
		if captured["system"] != "System visual rules" {
			t.Fatalf("expected top-level system preserved, got %v", captured["system"])
		}
		msgs := captured["messages"].([]any)
		blocks := msgs[0].(map[string]any)["content"].([]any)
		var foundSrc map[string]any
		for _, rb := range blocks {
			bm := rb.(map[string]any)
			if bm["type"] == "image" {
				foundSrc = bm["source"].(map[string]any)
			}
		}
		if foundSrc == nil || foundSrc["type"] != "base64" || foundSrc["media_type"] != "image/png" || foundSrc["data"] != pngB64 {
			t.Fatalf("expected Anthropic base64 image block, got %+v", blocks)
		}
	})
}

func TestConfigSchemaValidationASYSchema001(t *testing.T) {
	t.Run("valid_config_passes_LoadConfig_and_BuildRouterFromConfig", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "assay.config.json")
		raw := `{
			"schemaVersion": "assay.config.v1",
			"providers": {
				"local": {
					"type": "ollama",
					"model": "qwen3.5:9b",
					"baseUrl": "http://127.0.0.1:11434",
					"mode": "native",
					"pricing": {"inputPer1m": 0, "outputPer1m": 0}
				},
				"cloud": {
					"type": "openai-compat",
					"model": "gpt-4o-mini",
					"baseUrl": "https://api.openai.com/v1"
				}
			},
			"roles": {
				"ROLE-05": {"primary": "local", "fallbacks": ["cloud"]}
			},
			"budget": {"maxUsdPerRun": 2.5, "maxTriagePerRun": 15, "maxTokensPerCall": 2048}
		}`
		if err := os.WriteFile(tmp, []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, err := LoadConfig(tmp)
		if err != nil {
			t.Fatalf("expected valid LoadConfig, got %v", err)
		}
		router, err := BuildRouterFromConfig(cfg)
		if err != nil || router == nil {
			t.Fatalf("expected valid BuildRouterFromConfig, got router=%v err=%v", router, err)
		}
	})

	t.Run("rejects_unknown_fields_invalid_types_and_broken_refs_with_field_paths", func(t *testing.T) {
		bad := `{
			"schemaVersion": "assay.config.v99",
			"extraRoot": true,
			"providers": {
				"local": {
					"type": "bogus-provider",
					"model": "",
					"baseUrl": "not-a-url",
					"mode": "weird",
					"timeoutMs": -10,
					"bogusProp": 1,
					"pricing": {"inputPer1m": -1}
				}
			},
			"roles": {
				"ROLE-99": {"primary": "missing", "fallbacks": ["local", "local"]}
			},
			"budget": {"maxUsdPerRun": -0.5}
		}`
		_, errs := ValidateConfigBytes([]byte(bad))
		if len(errs) == 0 {
			t.Fatalf("expected schema validation errors")
		}
		joined := (&ConfigSchemaError{Code: "ASY-SCHEMA-001", Errors: errs}).Error()
		for _, wantPath := range []string{
			"ASY-SCHEMA-001",
			"/extraRoot",
			"/schemaVersion",
			"/providers/local/type",
			"/providers/local/model",
			"/providers/local/baseUrl",
			"/providers/local/mode",
			"/providers/local/timeoutMs",
			"/providers/local/bogusProp",
			"/providers/local/pricing/inputPer1m",
			"/roles/ROLE-99",
			"/roles/ROLE-99/primary",
			"/roles/ROLE-99/fallbacks/1",
			"/budget/maxUsdPerRun",
		} {
			if !strings.Contains(joined, wantPath) {
				t.Fatalf("expected diagnostic path %q in %q", wantPath, joined)
			}
		}

		tmp := filepath.Join(t.TempDir(), "assay.config.json")
		_ = os.WriteFile(tmp, []byte(bad), 0o600)
		_, loadErr := LoadConfig(tmp)
		var schemaErr *ConfigSchemaError
		if !errors.As(loadErr, &schemaErr) || schemaErr.Code != "ASY-SCHEMA-001" {
			t.Fatalf("expected *ConfigSchemaError ASY-SCHEMA-001, got %v", loadErr)
		}
	})

	t.Run("accepts valid integrations figma and github and rejects unknown fields", func(t *testing.T) {
		valid := `{
			"schemaVersion": "assay.config.v1",
			"providers": {
				"local": {"type": "ollama", "model": "qwen3.5:9b"}
			},
			"roles": {
				"ROLE-01": {"primary": "local"}
			},
			"integrations": {
				"figma": {"apiBaseUrl": "https://api.figma.com", "tokenEnv": "FIGMA_TOKEN", "scale": 2},
				"github": {"apiBaseUrl": "https://api.github.com", "tokenEnv": "GITHUB_TOKEN", "repo": "assay-qa/assay", "baseBranch": "main"}
			}
		}`
		cfg, errs := ValidateConfigBytes([]byte(valid))
		if len(errs) != 0 {
			t.Fatalf("unexpected schema errors: %+v", errs)
		}
		if cfg.Integrations == nil || cfg.Integrations.Figma == nil || cfg.Integrations.GitHub == nil {
			t.Fatalf("expected integrations figma/github populated, got %+v", cfg.Integrations)
		}
		if cfg.Integrations.GitHub.Repo != "assay-qa/assay" {
			t.Fatalf("expected repo assay-qa/assay, got %q", cfg.Integrations.GitHub.Repo)
		}

		bad := `{
			"providers": {
				"local": {"type": "ollama", "model": "qwen3.5:9b"}
			},
			"roles": {
				"ROLE-01": {"primary": "local"}
			},
			"integrations": {
				"unknownInt": {},
				"figma": {"apiBaseUrl": "not-a-url", "scale": 9, "extraFigma": true},
				"github": {"repo": "noslash", "extraGitHub": 1}
			}
		}`
		_, badErrs := ValidateConfigBytes([]byte(bad))
		joined := (&ConfigSchemaError{Code: "ASY-SCHEMA-001", Errors: badErrs}).Error()
		for _, wantPath := range []string{
			"/integrations/unknownInt",
			"/integrations/figma/apiBaseUrl",
			"/integrations/figma/scale",
			"/integrations/figma/extraFigma",
			"/integrations/github/repo",
			"/integrations/github/extraGitHub",
		} {
			if !strings.Contains(joined, wantPath) {
				t.Fatalf("expected diagnostic path %q in %q", wantPath, joined)
			}
		}
	})
}

type spyModelProvider struct {
	name string
	resp ProviderResponse
}

func (p *spyModelProvider) Name() string { return p.name }

func (p *spyModelProvider) CompleteJSON(context.Context, RoleRequest) (ProviderResponse, error) {
	return p.resp, nil
}

func TestRoleRouterEmitsCorrelatedTelemetrySpans(t *testing.T) {
	mem := &telemetry.MemoryExporter{}
	tr, err := telemetry.NewTracer(telemetry.Options{
		ServiceName: "assay-test",
		Exporters:   []telemetry.Exporter{mem},
	})
	if err != nil {
		t.Fatalf("NewTracer: %v", err)
	}

	router := NewRoleRouter(RouterOptions{
		Tracer: tr,
		Providers: map[RoleID][]ModelProvider{
			RoleFailureTriager: {&spyModelProvider{
				name: "spy-ollama",
				resp: ProviderResponse{
					Provider:  "spy-ollama",
					Model:     "qwen3.5:9b",
					TokensIn:  250,
					TokensOut: 50,
					LatencyMS: 33,
					Content:   `{"category":"PRODUCT_BUG","confidence":0.95,"summary":"HTTP 500","citedEvidenceIds":["har_req#1"],"isExpectationBroken":true,"recommendedNextAction":"fix"}`,
				},
			}},
		},
		PricingByProvider: map[string]Pricing{
			"spy-ollama": {InputPer1M: 1.0, OutputPer1M: 2.0},
		},
	})

	parentCtx, parentSpan := tr.StartSpan(context.Background(), "assay.step", map[string]any{
		telemetry.AttrStepID: "step_1",
	})
	_, invErr := router.InvokeRole(parentCtx, InvokeRequest{
		RoleID:           RoleFailureTriager,
		System:           "system",
		UntrustedPayload: map[string]any{"err": 500},
		ValidEvidenceIDs: map[string]bool{"har_req#1": true},
	})
	if invErr != nil {
		t.Fatalf("InvokeRole failed: %v", invErr)
	}
	parentSpan.End()
	if err := tr.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	spans := mem.Spans()
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans (model + step), got %d", len(spans))
	}
	byName := map[string]telemetry.SpanRecord{}
	for _, sp := range spans {
		byName[sp.Name] = sp
	}
	modelSpan := byName["assay.model.invoke"]
	stepSpan := byName["assay.step"]
	if modelSpan.TraceID != stepSpan.TraceID || modelSpan.ParentSpanID != stepSpan.SpanID {
		t.Fatalf("expected correlated model child span: model=%+v step=%+v", modelSpan, stepSpan)
	}
	if modelSpan.Attributes[telemetry.AttrRoleID] != string(RoleFailureTriager) ||
		modelSpan.Attributes[telemetry.AttrModelID] != "qwen3.5:9b" ||
		modelSpan.Attributes[telemetry.AttrTokensIn] != 250 ||
		modelSpan.Attributes[telemetry.AttrTokensOut] != 50 ||
		modelSpan.Attributes[telemetry.AttrAIInvoked] != true {
		t.Fatalf("missing canonical model attributes: %+v", modelSpan.Attributes)
	}
}
