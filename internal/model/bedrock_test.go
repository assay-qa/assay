package model

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type bedrockRoundTripFunc func(*http.Request) (*http.Response, error)

func (f bedrockRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestBedrockProviderBearerAndMultimodal(t *testing.T) {
	var seenURL string
	var seenAuth string
	var seenBody map[string]any

	client := &http.Client{
		Transport: bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenURL = r.URL.String()
			seenAuth = r.Header.Get("Authorization")
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if err := json.Unmarshal(raw, &seenBody); err != nil {
				t.Fatalf("unmarshal request: %v", err)
			}
			payload := `{
				"output": {
					"message": {
						"role": "assistant",
						"content": [
							{"text": "{\"verdict\":\"PASS\","},
							{"text": "\"confidence\":0.95,\"citedDiffMetrics\":[\"diff.png\"],\"reasoning\":\"Clean\"}"}
						]
					}
				},
				"usage": {"inputTokens": 42, "outputTokens": 18}
			}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(payload)),
			}, nil
		}),
	}

	t.Setenv("TEST_BEDROCK_BEARER", "br-token-123")
	p := &BedrockProvider{
		Model:      "us.anthropic.claude-sonnet-4-20250514-v1:0",
		Region:     "us-west-2",
		APIKeyEnv:  "TEST_BEDROCK_BEARER",
		HTTPClient: client,
	}

	resp, err := p.CompleteJSON(context.Background(), RoleRequest{
		RoleID:     RoleVisualVerifier,
		System:     "Visual judge system prompt",
		UserPrompt: "Check screenshot",
		JSONSchema: json.RawMessage(`{"type":"object"}`),
		Images: []ImageAttachment{
			{Label: "after.png", MediaType: "image/png", Data: "iVBORw0KGgo=", RedactionVerified: true},
		},
		MaxTokens:   512,
		Temperature: 0.1,
	})
	if err != nil {
		t.Fatalf("CompleteJSON bearer: %v", err)
	}
	wantURL := "https://bedrock-runtime.us-west-2.amazonaws.com/model/us.anthropic.claude-sonnet-4-20250514-v1%3A0/converse"
	if seenURL != wantURL {
		t.Fatalf("unexpected Converse URL: got %q want %q", seenURL, wantURL)
	}
	if seenAuth != "Bearer br-token-123" {
		t.Fatalf("unexpected Authorization header: %q", seenAuth)
	}
	if resp.Provider != "bedrock" || resp.TokensIn != 42 || resp.TokensOut != 18 {
		t.Fatalf("unexpected response metadata: %+v", resp)
	}
	if !strings.Contains(resp.Content, `"verdict":"PASS"`) {
		t.Fatalf("unexpected concatenated content: %q", resp.Content)
	}

	msgs, _ := seenBody["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	msg0, _ := msgs[0].(map[string]any)
	blocks, _ := msg0["content"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("expected text + label + image blocks (3), got %d: %+v", len(blocks), blocks)
	}
	imgBlk, _ := blocks[2].(map[string]any)
	imgMap, _ := imgBlk["image"].(map[string]any)
	if imgMap["format"] != "png" {
		t.Fatalf("expected image format png, got %+v", imgMap)
	}
}

func TestBedrockProviderSigV4AndRetry(t *testing.T) {
	var attempts atomic.Int32
	var seenHeaders http.Header
	var seenRawBody []byte

	fixedTime := time.Date(2026, 12, 6, 12, 34, 56, 0, time.UTC)

	client := &http.Client{
		Transport: bedrockRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := attempts.Add(1)
			seenHeaders = r.Header.Clone()
			seenRawBody, _ = io.ReadAll(r.Body)
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"0.1"}},
					Body:       io.NopCloser(strings.NewReader(`{"message":"throttled"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(bytes.NewReader([]byte(`{
					"output": {"message": {"role": "assistant", "content": [{"text": "{\"ok\":true}"}]}},
					"usage": {"inputTokens": 10, "outputTokens": 5}
				}`))),
			}, nil
		}),
	}

	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	t.Setenv("AWS_SESSION_TOKEN", "session-tok-xyz")

	p := &BedrockProvider{
		Model:      "anthropic.claude-3-5-sonnet-20241022-v2:0",
		Region:     "us-east-1",
		HTTPClient: client,
		Retry: RetryOptions{
			MaxRetries:  2,
			BaseBackoff: time.Millisecond,
			SleepFunc:   func(context.Context, time.Duration) error { return nil },
		},
		NowFunc: func() time.Time { return fixedTime },
	}

	resp, err := p.CompleteJSON(context.Background(), RoleRequest{
		RoleID:     RoleAssertionJudge,
		UserPrompt: "Verify state",
	})
	if err != nil {
		t.Fatalf("CompleteJSON sigv4: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts (1 transient 429 retry), got %d", attempts.Load())
	}
	if resp.Content != `{"ok":true}` {
		t.Fatalf("unexpected content: %q", resp.Content)
	}

	if got := seenHeaders.Get("X-Amz-Date"); got != "20261206T123456Z" {
		t.Fatalf("unexpected X-Amz-Date: %q", got)
	}
	if got := seenHeaders.Get("X-Amz-Security-Token"); got != "session-tok-xyz" {
		t.Fatalf("unexpected X-Amz-Security-Token: %q", got)
	}
	sum := sha256.Sum256(seenRawBody)
	if got := seenHeaders.Get("X-Amz-Content-Sha256"); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("X-Amz-Content-Sha256 mismatch: got %q", got)
	}
	auth := seenHeaders.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261206/us-east-1/bedrock/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-security-token, Signature=") {
		t.Fatalf("unexpected SigV4 Authorization header: %q", auth)
	}
	// Verify double-encoded canonical URI signature determinism.
	canonReq := "POST\n/model/anthropic.claude-3-5-sonnet-20241022-v2%253A0/converse\n\n" +
		"host:bedrock-runtime.us-east-1.amazonaws.com\n" +
		"x-amz-content-sha256:" + hex.EncodeToString(sum[:]) + "\n" +
		"x-amz-date:20261206T123456Z\n" +
		"x-amz-security-token:session-tok-xyz\n\n" +
		"host;x-amz-content-sha256;x-amz-date;x-amz-security-token\n" +
		hex.EncodeToString(sum[:])
	crHash := sha256.Sum256([]byte(canonReq))
	sts := "AWS4-HMAC-SHA256\n20261206T123456Z\n20261206/us-east-1/bedrock/aws4_request\n" + hex.EncodeToString(crHash[:])
	hmacStep := func(k, m []byte) []byte {
		mac := hmac.New(sha256.New, k)
		_, _ = mac.Write(m)
		return mac.Sum(nil)
	}
	kSigning := hmacStep(hmacStep(hmacStep(hmacStep([]byte("AWS4wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"), []byte("20261206")), []byte("us-east-1")), []byte("bedrock")), []byte("aws4_request"))
	wantSig := hex.EncodeToString(hmacStep(kSigning, []byte(sts)))
	if !strings.HasSuffix(auth, "Signature="+wantSig) {
		t.Fatalf("signature mismatch: got auth=%q want suffix Signature=%s", auth, wantSig)
	}
}

func TestBedrockMissingCredsAndRoleRouterSchemaRepair(t *testing.T) {
	t.Run("missing_credentials_returns_provider_config_error", func(t *testing.T) {
		t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")

		p := &BedrockProvider{Model: "us.anthropic.claude-sonnet-4-20250514-v1:0"}
		_, err := p.CompleteJSON(context.Background(), RoleRequest{RoleID: RoleFailureTriager, UserPrompt: "triage"})
		var cfgErr *ProviderConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("expected *ProviderConfigError, got %v", err)
		}
	})

	t.Run("config_schema_and_router_schema_repair_retry", func(t *testing.T) {
		rawCfg := []byte(`{
			"schemaVersion": "assay.config.v1",
			"providers": {
				"br": {
					"type": "bedrock",
					"model": "us.anthropic.claude-sonnet-4-20250514-v1:0",
					"region": "us-east-1",
					"apiKeyEnv": "TEST_BEDROCK_KEY",
					"pricing": {"inputPer1m": 3.0, "outputPer1m": 15.0}
				}
			},
			"roles": {
				"ROLE-05": {"primary": "br"}
			}
		}`)

		cfg, errs := ValidateConfigBytes(rawCfg)
		if len(errs) > 0 {
			t.Fatalf("ValidateConfigBytes failed: %+v", errs)
		}
		builtRouter, err := BuildRouterFromConfig(cfg)
		if err != nil {
			t.Fatalf("BuildRouterFromConfig: %v", err)
		}
		brProv, ok := builtRouter.providers[RoleFailureTriager][0].(*BedrockProvider)
		if !ok || brProv.Region != "us-east-1" {
			t.Fatalf("expected *BedrockProvider in us-east-1, got %T (%+v)", builtRouter.providers[RoleFailureTriager][0], brProv)
		}

		var calls atomic.Int32
		brProv.HTTPClient = &http.Client{
			Transport: bedrockRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
				n := calls.Add(1)
				body := `{"output":{"message":{"role":"assistant","content":[{"text":"{\"category\":\"PRODUCT_BUG\",\"confidence\":0.96,\"summary\":\"Backend returned HTTP 500\",\"citedEvidenceIds\":[\"har_req#1\"],\"isExpectationBroken\":true,\"recommendedNextAction\":\"Fix API\"}"}]}},"usage":{"inputTokens":25,"outputTokens":22}}`
				if n == 1 {
					// Missing required citedEvidenceIds -> triggers ASY-MOD-SCHEMA 1x repair retry.
					body = `{"output":{"message":{"role":"assistant","content":[{"text":"{\"category\":\"PRODUCT_BUG\",\"confidence\":0.9,\"summary\":\"500\",\"isExpectationBroken\":true}"}]}},"usage":{"inputTokens":20,"outputTokens":10}}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		}

		t.Setenv("TEST_BEDROCK_KEY", "bearer-ok")
		res, err := builtRouter.InvokeRole(context.Background(), InvokeRequest{
			RoleID:           RoleFailureTriager,
			System:           "Triage failures",
			Origin:           "https://app.example.test",
			UntrustedPayload: map[string]any{"har": "POST /api 500"},
			UserInstruction:  "Classify failure",
			ValidEvidenceIDs: map[string]bool{"har_req#1": true},
		})
		if err != nil {
			t.Fatalf("InvokeRole with schema-repair retry failed: %v", err)
		}
		if calls.Load() != 2 || res.RetriesUsed != 1 {
			t.Fatalf("expected 2 calls and RetriesUsed=1, got calls=%d retries=%d", calls.Load(), res.RetriesUsed)
		}
		if res.Provider != "bedrock" || res.Data["category"] != "PRODUCT_BUG" {
			t.Fatalf("unexpected InvokeRole result: %+v", res)
		}
	})
}
