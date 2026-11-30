package model

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// Config represents `assay.config.json` model routing and cost budget settings (TSD-MOD-05).
type Config struct {
	SchemaVersion string                     `json:"schemaVersion,omitempty"`
	Providers     map[string]ProviderConfig  `json:"providers"`
	Roles         map[RoleID]RoleRouteConfig `json:"roles"`
	Budget        BudgetConfig               `json:"budget"`
}

// ProviderConfig defines one named model backend entry in `assay.config.json`.
type ProviderConfig struct {
	Type           string  `json:"type"` // "ollama" | "openai-compat" | "gemini" | "vertex" | "anthropic"
	Model          string  `json:"model"`
	BaseURL        string  `json:"baseUrl,omitempty"`
	APIKeyEnv      string  `json:"apiKeyEnv,omitempty"`
	Mode           string  `json:"mode,omitempty"`
	Project        string  `json:"project,omitempty"`
	Location       string  `json:"location,omitempty"`
	UseProjectPath bool    `json:"useProjectPath,omitempty"`
	UseJSONSchema  bool    `json:"useJsonSchema,omitempty"`
	Think          bool    `json:"think,omitempty"`
	TimeoutMS      int     `json:"timeoutMs,omitempty"`
	Pricing        Pricing `json:"pricing,omitempty"`
}

// RoleRouteConfig binds a ROLE-01..07 ID to a primary provider name and ordered fallbacks.
type RoleRouteConfig struct {
	Primary   string   `json:"primary"`
	Fallbacks []string `json:"fallbacks,omitempty"`
}

// BudgetConfig enforces per-run LLM cost and triage circuit breakers (TSD-Spec §10.2).
type BudgetConfig struct {
	MaxUSDPerRun     float64 `json:"maxUsdPerRun,omitempty"`
	MaxTriagePerRun  int     `json:"maxTriagePerRun,omitempty"`
	MaxTokensPerCall int     `json:"maxTokensPerCall,omitempty"`
}

func applyBudgetDefaults(b BudgetConfig) BudgetConfig {
	if b.MaxUSDPerRun <= 0 {
		b.MaxUSDPerRun = 1.00
	}
	if b.MaxTriagePerRun <= 0 {
		b.MaxTriagePerRun = 10
	}
	if b.MaxTokensPerCall <= 0 {
		b.MaxTokensPerCall = DefaultMaxTokens
	}
	return b
}

// LoadConfig reads and parses `assay.config.json` from disk.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read model config %s: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse model config %s: %w", path, err)
	}
	cfg.Budget = applyBudgetDefaults(cfg.Budget)
	return &cfg, nil
}

// BuildRouterFromConfig constructs a RoleRouter and its ModelProvider instances from cfg.
func BuildRouterFromConfig(cfg *Config) (*RoleRouter, error) {
	if cfg == nil {
		return nil, fmt.Errorf("model config cannot be nil")
	}

	built := make(map[string]ModelProvider, len(cfg.Providers))
	pricing := make(map[string]Pricing, len(cfg.Providers))
	for name, pc := range cfg.Providers {
		p, err := buildProvider(name, pc)
		if err != nil {
			return nil, err
		}
		built[name] = p
		pricing[p.Name()] = pc.Pricing
		pricing[name] = pc.Pricing
	}

	routes := make(map[RoleID][]ModelProvider, len(cfg.Roles))
	for roleID, rc := range cfg.Roles {
		var chain []ModelProvider
		if rc.Primary != "" {
			p, ok := built[rc.Primary]
			if !ok {
				return nil, fmt.Errorf("role %s references unknown primary provider %q", roleID, rc.Primary)
			}
			chain = append(chain, p)
		}
		for _, fb := range rc.Fallbacks {
			p, ok := built[fb]
			if !ok {
				return nil, fmt.Errorf("role %s references unknown fallback provider %q", roleID, fb)
			}
			chain = append(chain, p)
		}
		routes[roleID] = chain
	}

	return NewRoleRouter(RouterOptions{
		Providers:         routes,
		PricingByProvider: pricing,
		Budget:            applyBudgetDefaults(cfg.Budget),
	}), nil
}

func buildProvider(name string, pc ProviderConfig) (ModelProvider, error) {
	timeout := 60 * time.Second
	if pc.TimeoutMS > 0 {
		timeout = time.Duration(pc.TimeoutMS) * time.Millisecond
	}
	client := &http.Client{Timeout: timeout}

	switch strings.ToLower(strings.TrimSpace(pc.Type)) {
	case "ollama":
		return &OllamaProvider{
			Model:      pc.Model,
			BaseURL:    pc.BaseURL,
			Mode:       pc.Mode,
			Think:      pc.Think,
			HTTPClient: client,
		}, nil
	case "openai", "openai-compat", "vllm", "lmstudio", "vercel-ai-gateway":
		label := pc.Type
		if label == "openai-compat" {
			label = name
		}
		return &OpenAICompatProvider{
			ProviderLabel: label,
			Model:         pc.Model,
			BaseURL:       pc.BaseURL,
			APIKeyEnv:     pc.APIKeyEnv,
			UseJSONSchema: pc.UseJSONSchema,
			HTTPClient:    client,
		}, nil
	case "gemini":
		g := NewGeminiProvider(pc.Model)
		if pc.BaseURL != "" {
			g.BaseURL = pc.BaseURL
		}
		if pc.APIKeyEnv != "" {
			g.APIKeyEnv = pc.APIKeyEnv
		}
		g.UseJSONSchema = pc.UseJSONSchema
		g.HTTPClient = client
		return g, nil
	case "vertex":
		return &VertexAPIKeyProvider{
			Model:          pc.Model,
			BaseURL:        pc.BaseURL,
			APIKeyEnv:      pc.APIKeyEnv,
			Project:        pc.Project,
			Location:       pc.Location,
			UseProjectPath: pc.UseProjectPath,
			HTTPClient:     client,
		}, nil
	case "anthropic":
		return &AnthropicProvider{
			Model:      pc.Model,
			BaseURL:    pc.BaseURL,
			APIKeyEnv:  pc.APIKeyEnv,
			HTTPClient: client,
		}, nil
	default:
		return nil, fmt.Errorf("provider %q has unsupported type %q", name, pc.Type)
	}
}
