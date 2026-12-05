// Package model defines the pluggable Decision-Model SPI contracts (TSD-MOD-05).
package model

import (
	"context"
	"encoding/json"
	"fmt"
)

const (
	// ErrCodeSchema indicates model output violated the strict JSON role schema or citation grounding.
	ErrCodeSchema = "ASY-MOD-SCHEMA"
	// ErrCodeCostCap indicates per-run token, triage count, or USD ceiling was reached.
	ErrCodeCostCap = "ASY-COST-CAP"
	// DefaultMaxOutputChars caps untrusted DOM/AX payloads sent to models (ADR-009).
	DefaultMaxOutputChars = 50000
	// DefaultMaxTokens caps model completion tokens per invocation.
	DefaultMaxTokens = 2048
)

// RoleID identifies one of Assay's seven scoped intelligence roles.
type RoleID string

const (
	RolePlanner        RoleID = "ROLE-01"
	RoleActor          RoleID = "ROLE-02"
	RoleVisualVerifier RoleID = "ROLE-03"
	RoleAssertionJudge RoleID = "ROLE-04"
	RoleFailureTriager RoleID = "ROLE-05"
	RoleSelfHealer     RoleID = "ROLE-06"
	RoleCoverageMapper RoleID = "ROLE-07"
)

// ChatMessage represents a single turn in a provider conversation (used for 1x schema-repair retries).
type ChatMessage struct {
	Role    string            `json:"role"`
	Content string            `json:"content"`
	Images  []ImageAttachment `json:"images,omitempty"`
}

// RoleRequest carries a schema-constrained prompt payload wrapped with ADR-009 content boundaries.
type RoleRequest struct {
	RoleID      RoleID            `json:"roleId"`
	System      string            `json:"system"`
	UserPrompt  string            `json:"userPrompt"`
	Messages    []ChatMessage     `json:"messages,omitempty"`
	Images      []ImageAttachment `json:"images,omitempty"`
	JSONSchema  json.RawMessage   `json:"jsonSchema"`
	MaxTokens   int               `json:"maxTokens"`
	Temperature float64           `json:"temperature"`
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

// Pricing configures token costs per 1M tokens in USD for cost accounting and circuit breaking.
type Pricing struct {
	InputPer1M  float64 `json:"inputPer1m"`
	OutputPer1M float64 `json:"outputPer1m"`
}

// SchemaError reports malformed JSON or schema/citation violations (ASY-MOD-SCHEMA).
type SchemaError struct {
	RoleID  RoleID
	Message string
}

func (e *SchemaError) Error() string {
	return fmt.Sprintf("%s (%s): %s", ErrCodeSchema, e.RoleID, e.Message)
}

// CostCapError reports per-run USD or triage-call budget exhaustion (ASY-COST-CAP).
type CostCapError struct {
	Message string
}

func (e *CostCapError) Error() string {
	return fmt.Sprintf("%s: %s", ErrCodeCostCap, e.Message)
}

// ProviderConfigError reports missing credentials or invalid provider configuration.
type ProviderConfigError struct {
	Provider string
	Message  string
}

func (e *ProviderConfigError) Error() string {
	return fmt.Sprintf("provider %s config error: %s", e.Provider, e.Message)
}
