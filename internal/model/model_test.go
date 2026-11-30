package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
