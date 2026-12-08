package model

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// AzureOpenAIProvider implements ModelProvider for Azure OpenAI deployments inside private VPC/VNet endpoints.
type AzureOpenAIProvider struct {
	Deployment   string
	APIVersion   string
	Model        string
	BaseURL      string // e.g. https://my-resource.openai.azure.com or private VPC endpoint URL
	APIKeyEnv    string
	APIKey       string
	HTTPClient   *http.Client
	RetryOptions RetryOptions
}

// Name returns "azure-openai".
func (a *AzureOpenAIProvider) Name() string {
	return "azure-openai"
}

// CompleteJSON sends a structured JSON chat completion request to an Azure OpenAI deployment endpoint.
func (a *AzureOpenAIProvider) CompleteJSON(ctx context.Context, req RoleRequest) (ProviderResponse, error) {
	deployment := strings.TrimSpace(a.Deployment)
	if deployment == "" {
		deployment = strings.TrimSpace(a.Model)
	}
	if deployment == "" {
		return ProviderResponse{}, fmt.Errorf("azure-openai deployment or model is required")
	}
	apiVer := strings.TrimSpace(a.APIVersion)
	if apiVer == "" {
		apiVer = "2024-10-21"
	}
	base := strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
	if base == "" {
		return ProviderResponse{}, fmt.Errorf("azure-openai baseUrl/vpcEndpoint is required")
	}

	envKey := strings.TrimSpace(a.APIKeyEnv)
	if envKey == "" {
		envKey = "AZURE_OPENAI_API_KEY"
	}
	apiKey := strings.TrimSpace(a.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv(envKey))
	}
	if apiKey == "" {
		return ProviderResponse{}, fmt.Errorf("missing Azure OpenAI API key in env %s", envKey)
	}

	url := fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s", base, deployment, apiVer)
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = DefaultMaxTokens
	}
	temp := req.Temperature
	headers := map[string]string{
		"Content-Type": "application/json",
		"api-key":      apiKey,
	}
	payload := map[string]any{
		"messages":        encodeOpenAIMessages(buildMessages(req)),
		"temperature":     temp,
		"max_tokens":      maxTok,
		"response_format": map[string]any{"type": "json_object"},
	}

	parsed, latencyMS, err := postJSONWithRetry(ctx, a.HTTPClient, a.Name(), url, headers, payload, a.RetryOptions)
	if err != nil {
		return ProviderResponse{Provider: a.Name(), Model: deployment, LatencyMS: latencyMS}, err
	}
	content, inTok, outTok := parseOpenAIResponse(parsed)
	if content == "" {
		return ProviderResponse{Provider: a.Name(), Model: deployment, LatencyMS: latencyMS}, fmt.Errorf("azure-openai returned empty choices content")
	}
	modelName := a.Model
	if modelName == "" {
		modelName = deployment
	}
	return ProviderResponse{
		Provider:  a.Name(),
		Model:     modelName,
		Content:   content,
		TokensIn:  inTok,
		TokensOut: outTok,
		LatencyMS: latencyMS,
	}, nil
}
