package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// RetryOptions controls transient 429/503 HTTP backoff behavior.
type RetryOptions struct {
	MaxRetries    int
	BaseBackoff   time.Duration
	MaxRetryAfter time.Duration
	SleepFunc     func(context.Context, time.Duration) error
}

func defaultRetryOptions(opts RetryOptions) RetryOptions {
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = 3
	}
	if opts.BaseBackoff <= 0 {
		opts.BaseBackoff = 1500 * time.Millisecond
	}
	if opts.MaxRetryAfter <= 0 {
		opts.MaxRetryAfter = 15 * time.Second
	}
	if opts.SleepFunc == nil {
		opts.SleepFunc = sleepContext
	}
	return opts
}

// HTTPError represents a non-2xx HTTP status returned by a model endpoint.
type HTTPError struct {
	StatusCode int
	Provider   string
	URL        string
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d from %s (%s): %s", e.StatusCode, e.Provider, e.URL, e.Body)
}

func postJSONWithRetry(
	ctx context.Context,
	client *http.Client,
	providerName string,
	url string,
	headers map[string]string,
	body any,
	retryOpts RetryOptions,
) (map[string]any, float64, error) {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	ro := defaultRetryOptions(retryOpts)

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal %s request: %w", providerName, err)
	}

	for attempt := 0; attempt <= ro.MaxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
		if err != nil {
			return nil, 0, fmt.Errorf("build %s request: %w", providerName, err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		t0 := time.Now()
		resp, err := client.Do(req)
		latencyMS := float64(time.Since(t0).Microseconds()) / 1000.0
		if err != nil {
			return nil, latencyMS, err
		}

		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, latencyMS, readErr
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var parsed map[string]any
			if err := json.Unmarshal(respBytes, &parsed); err != nil {
				return nil, latencyMS, fmt.Errorf("decode %s JSON response: %w", providerName, err)
			}
			return parsed, latencyMS, nil
		}

		errBody := string(respBytes)
		if len(errBody) > 500 {
			errBody = errBody[:500]
		}

		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && attempt < ro.MaxRetries {
			delay := computeRetryDelay(resp.Header.Get("Retry-After"), attempt, ro)
			if sErr := ro.SleepFunc(ctx, delay); sErr != nil {
				return nil, latencyMS, sErr
			}
			continue
		}

		return nil, latencyMS, &HTTPError{
			StatusCode: resp.StatusCode,
			Provider:   providerName,
			URL:        url,
			Body:       errBody,
		}
	}

	return nil, 0, fmt.Errorf("exhausted transient retries for %s (%s)", providerName, url)
}

func computeRetryDelay(retryAfter string, attempt int, ro RetryOptions) time.Duration {
	if strings.TrimSpace(retryAfter) != "" {
		if secs, err := strconv.ParseFloat(strings.TrimSpace(retryAfter), 64); err == nil {
			d := time.Duration(secs * float64(time.Second))
			if d < 100*time.Millisecond {
				d = 100 * time.Millisecond
			}
			if d > ro.MaxRetryAfter {
				d = ro.MaxRetryAfter
			}
			return d
		}
	}
	mult := math.Pow(2, float64(attempt))
	return time.Duration(float64(ro.BaseBackoff) * mult)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func buildMessages(req RoleRequest) []ChatMessage {
	if len(req.Messages) > 0 {
		out := make([]ChatMessage, len(req.Messages))
		copy(out, req.Messages)
		if len(req.Images) > 0 && !messagesHaveImages(out) {
			for i := range out {
				if out[i].Role == "user" {
					out[i].Images = req.Images
					break
				}
			}
		}
		return out
	}
	msgs := make([]ChatMessage, 0, 2)
	if strings.TrimSpace(req.System) != "" {
		msgs = append(msgs, ChatMessage{Role: "system", Content: req.System})
	}
	msgs = append(msgs, ChatMessage{Role: "user", Content: req.UserPrompt, Images: req.Images})
	return msgs
}

func messagesHaveImages(msgs []ChatMessage) bool {
	for _, m := range msgs {
		if len(m.Images) > 0 {
			return true
		}
	}
	return false
}

func encodeOllamaMessages(msgs []ChatMessage) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		item := map[string]any{
			"role":    m.Role,
			"content": m.Content,
		}
		if len(m.Images) > 0 {
			imgs := make([]string, 0, len(m.Images))
			for _, img := range m.Images {
				imgs = append(imgs, img.Data)
			}
			item["images"] = imgs
		}
		out = append(out, item)
	}
	return out
}

func encodeOpenAIMessages(msgs []ChatMessage) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		if len(m.Images) == 0 {
			out = append(out, map[string]any{
				"role":    m.Role,
				"content": m.Content,
			})
			continue
		}
		parts := make([]map[string]any, 0, 1+len(m.Images)*2)
		parts = append(parts, map[string]any{
			"type": "text",
			"text": m.Content,
		})
		for _, img := range m.Images {
			if strings.TrimSpace(img.Label) != "" {
				parts = append(parts, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("[Image: %s]", img.Label),
				})
			}
			parts = append(parts, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": fmt.Sprintf("data:%s;base64,%s", img.MediaType, img.Data),
				},
			})
		}
		out = append(out, map[string]any{
			"role":    m.Role,
			"content": parts,
		})
	}
	return out
}

// OllamaProvider targets local Ollama in either native `/api/chat` or OpenAI-compat `/v1/chat/completions` mode.
type OllamaProvider struct {
	Model              string
	BaseURL            string
	Mode               string // "native" or "openai"
	Think              bool
	HTTPClient         *http.Client
	Retry              RetryOptions
	structuredDisabled atomic.Bool
}

// Name returns "ollama".
func (p *OllamaProvider) Name() string { return "ollama" }

// CompleteJSON invokes Ollama with `"think": false` by default and structured JSON formatting.
func (p *OllamaProvider) CompleteJSON(ctx context.Context, req RoleRequest) (ProviderResponse, error) {
	base := strings.TrimRight(p.BaseURL, "/")
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	if mode == "" {
		mode = "native"
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = DefaultMaxTokens
	}
	msgs := buildMessages(req)
	headers := map[string]string{"Content-Type": "application/json"}

	if mode == "native" {
		baseNoV1 := strings.TrimSuffix(base, "/v1")
		url := baseNoV1 + "/api/chat"
		body := map[string]any{
			"model":    p.Model,
			"messages": encodeOllamaMessages(msgs),
			"stream":   false,
			"think":    p.Think,
			"options": map[string]any{
				"temperature": req.Temperature,
				"num_predict": maxTok,
			},
		}
		if !p.structuredDisabled.Load() && len(req.JSONSchema) > 0 {
			var schemaObj any
			if json.Unmarshal(req.JSONSchema, &schemaObj) == nil {
				body["format"] = schemaObj
			}
		}

		resp, latencyMS, err := p.postWithStructuredFallback(ctx, url, headers, body, "format")
		if err != nil {
			return ProviderResponse{}, err
		}
		msgMap, _ := resp["message"].(map[string]any)
		content, _ := msgMap["content"].(string)
		return ProviderResponse{
			Content:   content,
			TokensIn:  intFromAny(resp["prompt_eval_count"]),
			TokensOut: intFromAny(resp["eval_count"]),
			LatencyMS: latencyMS,
			Provider:  p.Name(),
			Model:     p.Model,
		}, nil
	}

	url := openAIChatEndpoint(base)
	headers["Authorization"] = "Bearer ollama"
	body := map[string]any{
		"model":       p.Model,
		"messages":    encodeOpenAIMessages(msgs),
		"temperature": req.Temperature,
		"max_tokens":  maxTok,
		"think":       p.Think,
	}
	if !p.Think {
		body["reasoning_effort"] = "none"
	}
	if !p.structuredDisabled.Load() {
		body["response_format"] = map[string]any{"type": "json_object"}
	}

	resp, latencyMS, err := p.postWithStructuredFallback(ctx, url, headers, body, "response_format")
	if err != nil {
		return ProviderResponse{}, err
	}
	content, tokIn, tokOut := parseOpenAIResponse(resp)
	return ProviderResponse{
		Content:   content,
		TokensIn:  tokIn,
		TokensOut: tokOut,
		LatencyMS: latencyMS,
		Provider:  p.Name(),
		Model:     p.Model,
	}, nil
}

func (p *OllamaProvider) postWithStructuredFallback(
	ctx context.Context,
	url string,
	headers map[string]string,
	body map[string]any,
	structuredKey string,
) (map[string]any, float64, error) {
	resp, latencyMS, err := postJSONWithRetry(ctx, p.HTTPClient, p.Name(), url, headers, body, p.Retry)
	if err != nil && !p.structuredDisabled.Load() && hasKey(body, structuredKey) &&
		strings.Contains(strings.ToLower(err.Error()), "structured output is unavailable") {
		p.structuredDisabled.Store(true)
		delete(body, structuredKey)
		return postJSONWithRetry(ctx, p.HTTPClient, p.Name(), url, headers, body, p.Retry)
	}
	return resp, latencyMS, err
}

// OpenAICompatProvider targets OpenAI, vLLM, LM Studio, or Vercel AI Gateway `/v1/chat/completions`.
type OpenAICompatProvider struct {
	ProviderLabel string
	Model         string
	BaseURL       string
	APIKey        string
	APIKeyEnv     string
	UseJSONSchema bool
	HTTPClient    *http.Client
	Retry         RetryOptions
}

// Name returns the configured provider label (default "openai").
func (p *OpenAICompatProvider) Name() string {
	if strings.TrimSpace(p.ProviderLabel) != "" {
		return p.ProviderLabel
	}
	return "openai"
}

func (p *OpenAICompatProvider) resolveAPIKey() (string, error) {
	if strings.TrimSpace(p.APIKey) != "" {
		return strings.TrimSpace(p.APIKey), nil
	}
	envName := strings.TrimSpace(p.APIKeyEnv)
	if envName == "" {
		envName = "OPENAI_API_KEY"
	}
	key := strings.TrimSpace(os.Getenv(envName))
	if key == "" {
		return "", &ProviderConfigError{
			Provider: p.Name(),
			Message:  fmt.Sprintf("missing API key environment variable %q", envName),
		}
	}
	return key, nil
}

// CompleteJSON sends a schema-constrained chat completion request.
func (p *OpenAICompatProvider) CompleteJSON(ctx context.Context, req RoleRequest) (ProviderResponse, error) {
	apiKey, err := p.resolveAPIKey()
	if err != nil {
		return ProviderResponse{}, err
	}
	base := strings.TrimRight(p.BaseURL, "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	url := openAIChatEndpoint(base)
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = DefaultMaxTokens
	}

	respFmt := map[string]any{"type": "json_object"}
	if p.UseJSONSchema && len(req.JSONSchema) > 0 {
		var schemaObj any
		if json.Unmarshal(req.JSONSchema, &schemaObj) == nil {
			respFmt = map[string]any{
				"type": "json_schema",
				"json_schema": map[string]any{
					"name":   strings.ReplaceAll(strings.ToLower(string(req.RoleID)), "-", "_") + "_output",
					"strict": true,
					"schema": schemaObj,
				},
			}
		}
	}

	body := map[string]any{
		"model":           p.Model,
		"messages":        encodeOpenAIMessages(buildMessages(req)),
		"temperature":     req.Temperature,
		"max_tokens":      maxTok,
		"response_format": respFmt,
	}
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + apiKey,
	}

	resp, latencyMS, err := postJSONWithRetry(ctx, p.HTTPClient, p.Name(), url, headers, body, p.Retry)
	if err != nil && p.UseJSONSchema {
		if httpErr, ok := err.(*HTTPError); ok && httpErr.StatusCode == http.StatusBadRequest {
			body["response_format"] = map[string]any{"type": "json_object"}
			resp, latencyMS, err = postJSONWithRetry(ctx, p.HTTPClient, p.Name(), url, headers, body, p.Retry)
		}
	}
	if err != nil {
		return ProviderResponse{}, err
	}
	content, tokIn, tokOut := parseOpenAIResponse(resp)
	return ProviderResponse{
		Content:   content,
		TokensIn:  tokIn,
		TokensOut: tokOut,
		LatencyMS: latencyMS,
		Provider:  p.Name(),
		Model:     p.Model,
	}, nil
}

// GeminiProvider targets the Google Gemini Developer API OpenAI-compatible endpoint.
type GeminiProvider struct {
	OpenAICompatProvider
}

// NewGeminiProvider returns a GeminiProvider with sensible defaults.
func NewGeminiProvider(model string) *GeminiProvider {
	if model == "" {
		model = "gemini-2.5-flash"
	}
	return &GeminiProvider{
		OpenAICompatProvider: OpenAICompatProvider{
			ProviderLabel: "gemini",
			Model:         model,
			BaseURL:       "https://generativelanguage.googleapis.com/v1beta/openai",
			APIKeyEnv:     "GEMINI_API_KEY",
		},
	}
}

// VertexAPIKeyProvider targets Google Cloud Vertex AI `:generateContent` using `x-goog-api-key`.
type VertexAPIKeyProvider struct {
	Model          string
	BaseURL        string
	APIKey         string
	APIKeyEnv      string
	Project        string
	Location       string
	UseProjectPath bool
	HTTPClient     *http.Client
	Retry          RetryOptions
}

// Name returns "vertex".
func (p *VertexAPIKeyProvider) Name() string { return "vertex" }

func (p *VertexAPIKeyProvider) resolveAPIKey() (string, error) {
	if strings.TrimSpace(p.APIKey) != "" {
		return strings.TrimSpace(p.APIKey), nil
	}
	for _, envName := range []string{p.APIKeyEnv, "GEMINI_API_KEY", "VERTEX_API_KEY"} {
		if strings.TrimSpace(envName) == "" {
			continue
		}
		if key := strings.TrimSpace(os.Getenv(envName)); key != "" {
			return key, nil
		}
	}
	return "", &ProviderConfigError{
		Provider: p.Name(),
		Message:  "missing Vertex API key environment variable",
	}
}

// CompleteJSON invokes Vertex AI `:generateContent` with `responseMimeType: "application/json"`.
func (p *VertexAPIKeyProvider) CompleteJSON(ctx context.Context, req RoleRequest) (ProviderResponse, error) {
	apiKey, err := p.resolveAPIKey()
	if err != nil {
		return ProviderResponse{}, err
	}
	base := strings.TrimRight(p.BaseURL, "/")
	if base == "" {
		base = "https://aiplatform.googleapis.com/v1"
	}
	modelID := p.Model
	if modelID == "" {
		modelID = "gemini-3.1-flash-lite"
	}
	loc := p.Location
	if loc == "" {
		loc = "global"
	}
	proj := strings.TrimSpace(p.Project)
	if proj == "" {
		proj = strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT"))
	}

	url := fmt.Sprintf("%s/publishers/google/models/%s:generateContent", base, modelID)
	if p.UseProjectPath && proj != "" {
		url = fmt.Sprintf("%s/projects/%s/locations/%s/publishers/google/models/%s:generateContent", base, proj, loc, modelID)
	}

	msgs := buildMessages(req)
	var systemParts []string
	var contents []map[string]any
	for _, m := range msgs {
		if m.Role == "system" {
			if strings.TrimSpace(m.Content) != "" {
				systemParts = append(systemParts, m.Content)
			}
			continue
		}
		mappedRole := "user"
		if m.Role == "assistant" {
			mappedRole = "model"
		}
		parts := make([]map[string]any, 0, 1+len(m.Images)*2)
		parts = append(parts, map[string]any{"text": m.Content})
		for _, img := range m.Images {
			if strings.TrimSpace(img.Label) != "" {
				parts = append(parts, map[string]any{"text": fmt.Sprintf("[Image: %s]", img.Label)})
			}
			parts = append(parts, map[string]any{
				"inlineData": map[string]any{
					"mimeType": img.MediaType,
					"data":     img.Data,
				},
			})
		}
		contents = append(contents, map[string]any{
			"role":  mappedRole,
			"parts": parts,
		})
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = DefaultMaxTokens
	}
	body := map[string]any{
		"contents": contents,
		"generationConfig": map[string]any{
			"temperature":      req.Temperature,
			"maxOutputTokens":  maxTok,
			"responseMimeType": "application/json",
		},
	}
	if len(systemParts) > 0 {
		body["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": strings.Join(systemParts, "\n\n")}},
		}
	}

	headers := map[string]string{
		"Content-Type":   "application/json",
		"x-goog-api-key": apiKey,
	}

	resp, latencyMS, err := postJSONWithRetry(ctx, p.HTTPClient, p.Name(), url, headers, body, p.Retry)
	if err != nil {
		return ProviderResponse{}, err
	}

	content, tokIn, tokOut := parseVertexResponse(resp)
	return ProviderResponse{
		Content:   content,
		TokensIn:  tokIn,
		TokensOut: tokOut,
		LatencyMS: latencyMS,
		Provider:  p.Name(),
		Model:     modelID,
	}, nil
}

func parseVertexResponse(resp map[string]any) (string, int, int) {
	candidates, _ := resp["candidates"].([]any)
	var content strings.Builder
	if len(candidates) > 0 {
		cand, _ := candidates[0].(map[string]any)
		contentObj, _ := cand["content"].(map[string]any)
		parts, _ := contentObj["parts"].([]any)
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if isThought, _ := part["thought"].(bool); isThought {
				continue
			}
			if txt, ok := part["text"].(string); ok {
				content.WriteString(txt)
			}
		}
	}
	usage, _ := resp["usageMetadata"].(map[string]any)
	tokIn := intFromAny(usage["promptTokenCount"])
	tokOut := intFromAny(usage["candidatesTokenCount"]) + intFromAny(usage["thoughtsTokenCount"])
	return content.String(), tokIn, tokOut
}

// AnthropicProvider targets the Anthropic Messages API `/v1/messages`.
type AnthropicProvider struct {
	Model      string
	BaseURL    string
	APIKey     string
	APIKeyEnv  string
	HTTPClient *http.Client
	Retry      RetryOptions
}

// Name returns "anthropic".
func (p *AnthropicProvider) Name() string { return "anthropic" }

// CompleteJSON invokes Anthropic `/v1/messages`.
func (p *AnthropicProvider) CompleteJSON(ctx context.Context, req RoleRequest) (ProviderResponse, error) {
	apiKey := strings.TrimSpace(p.APIKey)
	if apiKey == "" {
		envName := strings.TrimSpace(p.APIKeyEnv)
		if envName == "" {
			envName = "ANTHROPIC_API_KEY"
		}
		apiKey = strings.TrimSpace(os.Getenv(envName))
		if apiKey == "" {
			return ProviderResponse{}, &ProviderConfigError{
				Provider: p.Name(),
				Message:  fmt.Sprintf("missing API key environment variable %q", envName),
			}
		}
	}

	base := strings.TrimRight(p.BaseURL, "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	url := base + "/v1/messages"
	modelID := p.Model
	if modelID == "" {
		modelID = "claude-3-5-haiku-latest"
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = DefaultMaxTokens
	}

	msgs := buildMessages(req)
	var systemParts []string
	var apiMsgs []map[string]any
	for _, m := range msgs {
		if m.Role == "system" {
			if strings.TrimSpace(m.Content) != "" {
				systemParts = append(systemParts, m.Content)
			}
			continue
		}
		if len(m.Images) == 0 {
			apiMsgs = append(apiMsgs, map[string]any{
				"role":    m.Role,
				"content": m.Content,
			})
			continue
		}
		blocks := make([]map[string]any, 0, len(m.Images)*2+1)
		for _, img := range m.Images {
			if strings.TrimSpace(img.Label) != "" {
				blocks = append(blocks, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("[Image: %s]", img.Label),
				})
			}
			blocks = append(blocks, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": img.MediaType,
					"data":       img.Data,
				},
			})
		}
		blocks = append(blocks, map[string]any{
			"type": "text",
			"text": m.Content,
		})
		apiMsgs = append(apiMsgs, map[string]any{
			"role":    m.Role,
			"content": blocks,
		})
	}

	body := map[string]any{
		"model":       modelID,
		"max_tokens":  maxTok,
		"temperature": req.Temperature,
		"messages":    apiMsgs,
	}
	if len(systemParts) > 0 {
		body["system"] = strings.Join(systemParts, "\n\n")
	}

	headers := map[string]string{
		"Content-Type":      "application/json",
		"x-api-key":         apiKey,
		"anthropic-version": "2023-06-01",
	}

	resp, latencyMS, err := postJSONWithRetry(ctx, p.HTTPClient, p.Name(), url, headers, body, p.Retry)
	if err != nil {
		return ProviderResponse{}, err
	}

	var content strings.Builder
	blocks, _ := resp["content"].([]any)
	for _, rawBlock := range blocks {
		blk, ok := rawBlock.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := blk["type"].(string); typ == "text" || typ == "" {
			if txt, ok := blk["text"].(string); ok {
				content.WriteString(txt)
			}
		}
	}
	usage, _ := resp["usage"].(map[string]any)
	return ProviderResponse{
		Content:   content.String(),
		TokensIn:  intFromAny(usage["input_tokens"]),
		TokensOut: intFromAny(usage["output_tokens"]),
		LatencyMS: latencyMS,
		Provider:  p.Name(),
		Model:     modelID,
	}, nil
}

func openAIChatEndpoint(base string) string {
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	if strings.Contains(base, "/v1") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

func parseOpenAIResponse(resp map[string]any) (string, int, int) {
	var content string
	if choices, ok := resp["choices"].([]any); ok && len(choices) > 0 {
		if ch0, ok := choices[0].(map[string]any); ok {
			if msg, ok := ch0["message"].(map[string]any); ok {
				content, _ = msg["content"].(string)
			}
		}
	}
	usage, _ := resp["usage"].(map[string]any)
	return content, intFromAny(usage["prompt_tokens"]), intFromAny(usage["completion_tokens"])
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}
