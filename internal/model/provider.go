// Package model defines the pluggable Decision-Model SPI contracts (TSD-MOD-05).
package model

import (
	"context"
	"encoding/json"
)

// RoleID identifies one of Assay's seven scoped intelligence roles.
type RoleID string

const (
	RolePlanner         RoleID = "ROLE-01"
	RoleActor           RoleID = "ROLE-02"
	RoleVisualVerifier  RoleID = "ROLE-03"
	RoleAssertionJudge  RoleID = "ROLE-04"
	RoleFailureTriager  RoleID = "ROLE-05"
	RoleSelfHealer      RoleID = "ROLE-06"
	RoleCoverageMapper  RoleID = "ROLE-07"
)

// RoleRequest carries a schema-constrained prompt payload wrapped with ADR-009 content boundaries.
type RoleRequest struct {
	RoleID      RoleID          `json:"roleId"`
	System      string          `json:"system"`
	UserPrompt  string          `json:"userPrompt"`
	JSONSchema  json.RawMessage `json:"jsonSchema"`
	MaxTokens   int             `json:"maxTokens"`
	Temperature float64         `json:"temperature"`
}

// ProviderResponse normalizes token usage, latency, and JSON content across local and cloud backends.
type ProviderResponse struct {
	Content   string  `json:"content"`
	TokensIn  int     `json:"tokensIn"`
	TokensOut int     `json:"tokensOut"`
	LatencyMS float64 `json:"latencyMs"`
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
}

// ModelProvider is implemented by every local (Ollama/vLLM) and commercial (Vertex/Gemini/OpenAI/Anthropic) adapter.
type ModelProvider interface {
	Name() string
	CompleteJSON(ctx context.Context, req RoleRequest) (ProviderResponse, error)
}
