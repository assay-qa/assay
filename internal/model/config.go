package model

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// ConfigSchemaVersionV1 is the canonical schemaVersion for assay.config.json files.
const ConfigSchemaVersionV1 = "assay.config.v1"

// ConfigValidationError represents one ASY-SCHEMA-001 diagnostic pointing to an exact JSON pointer path.
type ConfigValidationError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (e ConfigValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Path, e.Message)
}

// ConfigSchemaError aggregates ASY-SCHEMA-001 schema validation diagnostics for assay.config.json.
type ConfigSchemaError struct {
	Code   string                  `json:"code"`
	Errors []ConfigValidationError `json:"errors"`
}

func (e *ConfigSchemaError) Error() string {
	if len(e.Errors) == 0 {
		return e.Code + ": invalid assay.config.json"
	}
	parts := make([]string, len(e.Errors))
	for i, ve := range e.Errors {
		parts[i] = ve.Error()
	}
	return fmt.Sprintf("%s: %s", e.Code, strings.Join(parts, "; "))
}

// Config represents `assay.config.json` model routing and cost budget settings (TSD-MOD-05).
type Config struct {
	SchemaVersion string                     `json:"schemaVersion,omitempty"`
	Providers     map[string]ProviderConfig  `json:"providers"`
	Roles         map[RoleID]RoleRouteConfig `json:"roles"`
	Budget        BudgetConfig               `json:"budget"`
	Integrations  *IntegrationsConfig        `json:"integrations,omitempty"`
}

// IntegrationsConfig configures optional external integrations (Figma, GitHub PR creation) in assay.config.json.
type IntegrationsConfig struct {
	Figma  *FigmaIntegrationConfig  `json:"figma,omitempty"`
	GitHub *GitHubIntegrationConfig `json:"github,omitempty"`
}

// FigmaIntegrationConfig configures Figma REST API design imports.
type FigmaIntegrationConfig struct {
	APIBaseURL string  `json:"apiBaseUrl,omitempty"`
	TokenEnv   string  `json:"tokenEnv,omitempty"`
	Scale      float64 `json:"scale,omitempty"`
}

// GitHubIntegrationConfig configures 1-click GitHub Heal PR creation.
type GitHubIntegrationConfig struct {
	APIBaseURL string `json:"apiBaseUrl,omitempty"`
	TokenEnv   string `json:"tokenEnv,omitempty"`
	Repo       string `json:"repo,omitempty"`
	BaseBranch string `json:"baseBranch,omitempty"`
}

// ProviderConfig defines one named model backend entry in `assay.config.json`.
type ProviderConfig struct {
	Type           string  `json:"type"` // "ollama" | "openai-compat" | "vllm" | "azure-openai" | "gemini" | "vertex" | "anthropic" | "bedrock"
	Model          string  `json:"model"`
	BaseURL        string  `json:"baseUrl,omitempty"`
	VPCEndpoint    string  `json:"vpcEndpoint,omitempty"` // Private VPC / Private Service Connect endpoint override (PRD-024)
	APIKeyEnv      string  `json:"apiKeyEnv,omitempty"`
	Deployment     string  `json:"deployment,omitempty"` // Azure OpenAI deployment name
	APIVersion     string  `json:"apiVersion,omitempty"` // Azure OpenAI API version
	Mode           string  `json:"mode,omitempty"`
	Project        string  `json:"project,omitempty"`
	Location       string  `json:"location,omitempty"`
	Region         string  `json:"region,omitempty"`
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

// LoadConfig reads, schema-validates (ASY-SCHEMA-001), and parses `assay.config.json` from disk.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read model config %s: %w", path, err)
	}
	cfg, errs := ValidateConfigBytes(data)
	if len(errs) > 0 {
		return nil, &ConfigSchemaError{
			Code:   "ASY-SCHEMA-001",
			Errors: errs,
		}
	}
	cfg.Budget = applyBudgetDefaults(cfg.Budget)
	return cfg, nil
}

// ValidateConfigBytes parses and validates raw assay.config.json bytes (including unknown property checks)
// and returns structured ASY-SCHEMA-001 field-path diagnostics.
func ValidateConfigBytes(data []byte) (*Config, []ConfigValidationError) {
	var rawRoot map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawRoot); err != nil {
		return nil, []ConfigValidationError{{Path: "/", Message: fmt.Sprintf("invalid JSON: %v", err)}}
	}
	if rawRoot == nil {
		return nil, []ConfigValidationError{{Path: "/", Message: "config must be a JSON object"}}
	}

	var errs []ConfigValidationError
	allowedRoot := map[string]bool{
		"schemaVersion": true,
		"providers":     true,
		"roles":         true,
		"budget":        true,
		"integrations":  true,
	}
	for _, k := range sortedRawKeys(rawRoot) {
		if !allowedRoot[k] {
			errs = append(errs, ConfigValidationError{
				Path:    "/" + k,
				Message: fmt.Sprintf("unknown field %q", k),
			})
		}
	}

	if rawProviders, ok := rawRoot["providers"]; ok {
		var provMap map[string]json.RawMessage
		if err := json.Unmarshal(rawProviders, &provMap); err != nil {
			errs = append(errs, ConfigValidationError{Path: "/providers", Message: "providers must be a JSON object"})
		} else {
			allowedProv := map[string]bool{
				"type":           true,
				"model":          true,
				"baseUrl":        true,
				"vpcEndpoint":    true,
				"apiKeyEnv":      true,
				"deployment":     true,
				"apiVersion":     true,
				"mode":           true,
				"project":        true,
				"location":       true,
				"region":         true,
				"useProjectPath": true,
				"useJsonSchema":  true,
				"think":          true,
				"timeoutMs":      true,
				"pricing":        true,
			}
			for _, name := range sortedRawKeys(provMap) {
				var pObj map[string]json.RawMessage
				if err := json.Unmarshal(provMap[name], &pObj); err != nil || pObj == nil {
					errs = append(errs, ConfigValidationError{
						Path:    "/providers/" + name,
						Message: "provider entry must be a JSON object",
					})
					continue
				}
				for _, pk := range sortedRawKeys(pObj) {
					if !allowedProv[pk] {
						errs = append(errs, ConfigValidationError{
							Path:    "/providers/" + name + "/" + pk,
							Message: fmt.Sprintf("unknown provider field %q", pk),
						})
					}
				}
				if rawPricing, hasPricing := pObj["pricing"]; hasPricing {
					var prObj map[string]json.RawMessage
					if err := json.Unmarshal(rawPricing, &prObj); err != nil || prObj == nil {
						errs = append(errs, ConfigValidationError{
							Path:    "/providers/" + name + "/pricing",
							Message: "pricing must be a JSON object",
						})
					} else {
						for _, prk := range sortedRawKeys(prObj) {
							if prk != "inputPer1m" && prk != "outputPer1m" {
								errs = append(errs, ConfigValidationError{
									Path:    "/providers/" + name + "/pricing/" + prk,
									Message: fmt.Sprintf("unknown pricing field %q", prk),
								})
							}
						}
					}
				}
			}
		}
	}

	if rawRoles, ok := rawRoot["roles"]; ok {
		var roleMap map[string]json.RawMessage
		if err := json.Unmarshal(rawRoles, &roleMap); err != nil {
			errs = append(errs, ConfigValidationError{Path: "/roles", Message: "roles must be a JSON object"})
		} else {
			for _, rKey := range sortedRawKeys(roleMap) {
				var rObj map[string]json.RawMessage
				if err := json.Unmarshal(roleMap[rKey], &rObj); err != nil || rObj == nil {
					errs = append(errs, ConfigValidationError{
						Path:    "/roles/" + rKey,
						Message: "role route must be a JSON object",
					})
					continue
				}
				for _, rk := range sortedRawKeys(rObj) {
					if rk != "primary" && rk != "fallbacks" {
						errs = append(errs, ConfigValidationError{
							Path:    "/roles/" + rKey + "/" + rk,
							Message: fmt.Sprintf("unknown role field %q", rk),
						})
					}
				}
			}
		}
	}

	if rawBudget, ok := rawRoot["budget"]; ok {
		var bObj map[string]json.RawMessage
		if err := json.Unmarshal(rawBudget, &bObj); err != nil || bObj == nil {
			errs = append(errs, ConfigValidationError{Path: "/budget", Message: "budget must be a JSON object"})
		} else {
			for _, bk := range sortedRawKeys(bObj) {
				if bk != "maxUsdPerRun" && bk != "maxTriagePerRun" && bk != "maxTokensPerCall" {
					errs = append(errs, ConfigValidationError{
						Path:    "/budget/" + bk,
						Message: fmt.Sprintf("unknown budget field %q", bk),
					})
				}
			}
		}
	}

	if rawInt, ok := rawRoot["integrations"]; ok {
		var iObj map[string]json.RawMessage
		if err := json.Unmarshal(rawInt, &iObj); err != nil || iObj == nil {
			errs = append(errs, ConfigValidationError{Path: "/integrations", Message: "integrations must be a JSON object"})
		} else {
			for _, ik := range sortedRawKeys(iObj) {
				switch ik {
				case "figma":
					var fObj map[string]json.RawMessage
					if err := json.Unmarshal(iObj[ik], &fObj); err != nil || fObj == nil {
						errs = append(errs, ConfigValidationError{Path: "/integrations/figma", Message: "figma must be a JSON object"})
						continue
					}
					for _, fk := range sortedRawKeys(fObj) {
						if fk != "apiBaseUrl" && fk != "tokenEnv" && fk != "scale" {
							errs = append(errs, ConfigValidationError{
								Path:    "/integrations/figma/" + fk,
								Message: fmt.Sprintf("unknown figma field %q", fk),
							})
						}
					}
				case "github":
					var gObj map[string]json.RawMessage
					if err := json.Unmarshal(iObj[ik], &gObj); err != nil || gObj == nil {
						errs = append(errs, ConfigValidationError{Path: "/integrations/github", Message: "github must be a JSON object"})
						continue
					}
					for _, gk := range sortedRawKeys(gObj) {
						if gk != "apiBaseUrl" && gk != "tokenEnv" && gk != "repo" && gk != "baseBranch" {
							errs = append(errs, ConfigValidationError{
								Path:    "/integrations/github/" + gk,
								Message: fmt.Sprintf("unknown github field %q", gk),
							})
						}
					}
				default:
					errs = append(errs, ConfigValidationError{
						Path:    "/integrations/" + ik,
						Message: fmt.Sprintf("unknown integration field %q", ik),
					})
				}
			}
		}
	}

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		errs = append(errs, ConfigValidationError{Path: "/", Message: fmt.Sprintf("invalid config field types: %v", err)})
		return nil, errs
	}

	errs = append(errs, ValidateConfig(&cfg)...)
	if len(errs) > 0 {
		return nil, errs
	}
	return &cfg, nil
}

// ValidateConfig checks structural, type, reference, and budget invariants for a parsed Config.
func ValidateConfig(cfg *Config) []ConfigValidationError {
	if cfg == nil {
		return []ConfigValidationError{{Path: "/", Message: "config cannot be nil"}}
	}

	var errs []ConfigValidationError
	if strings.TrimSpace(cfg.SchemaVersion) != "" && cfg.SchemaVersion != ConfigSchemaVersionV1 {
		errs = append(errs, ConfigValidationError{
			Path:    "/schemaVersion",
			Message: fmt.Sprintf("must equal %q (got %q)", ConfigSchemaVersionV1, cfg.SchemaVersion),
		})
	}

	if len(cfg.Providers) == 0 {
		errs = append(errs, ConfigValidationError{
			Path:    "/providers",
			Message: "at least one provider must be configured",
		})
	} else {
		provNames := make([]string, 0, len(cfg.Providers))
		for name := range cfg.Providers {
			provNames = append(provNames, name)
		}
		sort.Strings(provNames)
		for _, name := range provNames {
			pc := cfg.Providers[name]
			if strings.TrimSpace(name) == "" {
				errs = append(errs, ConfigValidationError{Path: "/providers", Message: "provider key must not be empty"})
				continue
			}
			provType := strings.ToLower(strings.TrimSpace(pc.Type))
			if !isValidProviderType(provType) {
				errs = append(errs, ConfigValidationError{
					Path:    "/providers/" + name + "/type",
					Message: fmt.Sprintf("unsupported provider type %q (expected ollama, openai-compat, gemini, vertex, anthropic, or bedrock)", pc.Type),
				})
			}
			if strings.TrimSpace(pc.Model) == "" {
				errs = append(errs, ConfigValidationError{
					Path:    "/providers/" + name + "/model",
					Message: "model must be a non-empty string",
				})
			}
			if strings.TrimSpace(pc.BaseURL) != "" {
				u, uErr := url.Parse(strings.TrimSpace(pc.BaseURL))
				if uErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					errs = append(errs, ConfigValidationError{
						Path:    "/providers/" + name + "/baseUrl",
						Message: fmt.Sprintf("invalid baseUrl %q: expected http:// or https:// URL", pc.BaseURL),
					})
				}
			}
			if strings.TrimSpace(pc.VPCEndpoint) != "" {
				u, uErr := url.Parse(strings.TrimSpace(pc.VPCEndpoint))
				if uErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					errs = append(errs, ConfigValidationError{
						Path:    "/providers/" + name + "/vpcEndpoint",
						Message: fmt.Sprintf("invalid vpcEndpoint %q: expected http:// or https:// URL", pc.VPCEndpoint),
					})
				}
			}
			if strings.TrimSpace(pc.Mode) != "" {
				mode := strings.ToLower(strings.TrimSpace(pc.Mode))
				if mode != "native" && mode != "openai-compat" {
					errs = append(errs, ConfigValidationError{
						Path:    "/providers/" + name + "/mode",
						Message: fmt.Sprintf("invalid mode %q (expected native or openai-compat)", pc.Mode),
					})
				}
			}
			if pc.TimeoutMS < 0 {
				errs = append(errs, ConfigValidationError{
					Path:    "/providers/" + name + "/timeoutMs",
					Message: "timeoutMs must be >= 0",
				})
			}
			if pc.Pricing.InputPer1M < 0 {
				errs = append(errs, ConfigValidationError{
					Path:    "/providers/" + name + "/pricing/inputPer1m",
					Message: "inputPer1m must be >= 0",
				})
			}
			if pc.Pricing.OutputPer1M < 0 {
				errs = append(errs, ConfigValidationError{
					Path:    "/providers/" + name + "/pricing/outputPer1m",
					Message: "outputPer1m must be >= 0",
				})
			}
		}
	}

	validRoles := map[RoleID]bool{
		RolePlanner:        true,
		RoleActor:          true,
		RoleVisualVerifier: true,
		RoleAssertionJudge: true,
		RoleFailureTriager: true,
		RoleSelfHealer:     true,
		RoleCoverageMapper: true,
	}
	roleKeys := make([]string, 0, len(cfg.Roles))
	for rID := range cfg.Roles {
		roleKeys = append(roleKeys, string(rID))
	}
	sort.Strings(roleKeys)
	for _, rKey := range roleKeys {
		rID := RoleID(rKey)
		rc := cfg.Roles[rID]
		if !validRoles[rID] {
			errs = append(errs, ConfigValidationError{
				Path:    "/roles/" + rKey,
				Message: fmt.Sprintf("unknown roleId %q (expected ROLE-01..ROLE-07)", rKey),
			})
		}
		if strings.TrimSpace(rc.Primary) == "" {
			errs = append(errs, ConfigValidationError{
				Path:    "/roles/" + rKey + "/primary",
				Message: "primary provider is required",
			})
		} else if _, ok := cfg.Providers[rc.Primary]; !ok {
			errs = append(errs, ConfigValidationError{
				Path:    "/roles/" + rKey + "/primary",
				Message: fmt.Sprintf("references unknown provider %q", rc.Primary),
			})
		}
		seen := map[string]bool{}
		if strings.TrimSpace(rc.Primary) != "" {
			seen[rc.Primary] = true
		}
		for i, fb := range rc.Fallbacks {
			fbPath := fmt.Sprintf("/roles/%s/fallbacks/%d", rKey, i)
			if strings.TrimSpace(fb) == "" {
				errs = append(errs, ConfigValidationError{Path: fbPath, Message: "fallback provider name must not be empty"})
				continue
			}
			if _, ok := cfg.Providers[fb]; !ok {
				errs = append(errs, ConfigValidationError{Path: fbPath, Message: fmt.Sprintf("references unknown provider %q", fb)})
			} else if seen[fb] {
				errs = append(errs, ConfigValidationError{Path: fbPath, Message: fmt.Sprintf("duplicate provider %q in role chain", fb)})
			}
			seen[fb] = true
		}
	}

	if cfg.Budget.MaxUSDPerRun < 0 {
		errs = append(errs, ConfigValidationError{Path: "/budget/maxUsdPerRun", Message: "maxUsdPerRun must be >= 0"})
	}
	if cfg.Budget.MaxTriagePerRun < 0 {
		errs = append(errs, ConfigValidationError{Path: "/budget/maxTriagePerRun", Message: "maxTriagePerRun must be >= 0"})
	}
	if cfg.Budget.MaxTokensPerCall < 0 {
		errs = append(errs, ConfigValidationError{Path: "/budget/maxTokensPerCall", Message: "maxTokensPerCall must be >= 0"})
	}

	if cfg.Integrations != nil {
		if cfg.Integrations.Figma != nil {
			if rawBase := strings.TrimSpace(cfg.Integrations.Figma.APIBaseURL); rawBase != "" {
				u, uErr := url.Parse(rawBase)
				if uErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					errs = append(errs, ConfigValidationError{
						Path:    "/integrations/figma/apiBaseUrl",
						Message: fmt.Sprintf("invalid apiBaseUrl %q: expected http:// or https:// URL", cfg.Integrations.Figma.APIBaseURL),
					})
				}
			}
			if cfg.Integrations.Figma.Scale != 0 && (cfg.Integrations.Figma.Scale < 1 || cfg.Integrations.Figma.Scale > 4) {
				errs = append(errs, ConfigValidationError{
					Path:    "/integrations/figma/scale",
					Message: "scale must be between 1 and 4",
				})
			}
		}
		if cfg.Integrations.GitHub != nil {
			if rawBase := strings.TrimSpace(cfg.Integrations.GitHub.APIBaseURL); rawBase != "" {
				u, uErr := url.Parse(rawBase)
				if uErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					errs = append(errs, ConfigValidationError{
						Path:    "/integrations/github/apiBaseUrl",
						Message: fmt.Sprintf("invalid apiBaseUrl %q: expected http:// or https:// URL", cfg.Integrations.GitHub.APIBaseURL),
					})
				}
			}
			if repo := strings.TrimSpace(cfg.Integrations.GitHub.Repo); repo != "" {
				parts := strings.Split(repo, "/")
				if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
					errs = append(errs, ConfigValidationError{
						Path:    "/integrations/github/repo",
						Message: fmt.Sprintf("invalid repo %q: expected owner/repo", cfg.Integrations.GitHub.Repo),
					})
				}
			}
		}
	}

	return errs
}

func isValidProviderType(t string) bool {
	switch t {
	case "ollama", "openai", "openai-compat", "vllm", "lmstudio", "vercel-ai-gateway", "gemini", "vertex", "anthropic", "bedrock", "azure-openai":
		return true
	default:
		return false
	}
}

func sortedRawKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// BuildRouterFromConfig validates cfg (ASY-SCHEMA-001) and constructs a RoleRouter and its ModelProvider instances.
func BuildRouterFromConfig(cfg *Config) (*RoleRouter, error) {
	if errs := ValidateConfig(cfg); len(errs) > 0 {
		return nil, &ConfigSchemaError{
			Code:   "ASY-SCHEMA-001",
			Errors: errs,
		}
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
	effectiveBase := strings.TrimSpace(pc.VPCEndpoint)
	if effectiveBase == "" {
		effectiveBase = strings.TrimSpace(pc.BaseURL)
	}

	switch strings.ToLower(strings.TrimSpace(pc.Type)) {
	case "ollama":
		return &OllamaProvider{
			Model:      pc.Model,
			BaseURL:    effectiveBase,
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
			BaseURL:       effectiveBase,
			APIKeyEnv:     pc.APIKeyEnv,
			UseJSONSchema: pc.UseJSONSchema,
			HTTPClient:    client,
		}, nil
	case "azure-openai":
		return &AzureOpenAIProvider{
			Deployment: pc.Deployment,
			APIVersion: pc.APIVersion,
			Model:      pc.Model,
			BaseURL:    effectiveBase,
			APIKeyEnv:  pc.APIKeyEnv,
			HTTPClient: client,
		}, nil
	case "gemini":
		g := NewGeminiProvider(pc.Model)
		if effectiveBase != "" {
			g.BaseURL = effectiveBase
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
			BaseURL:        effectiveBase,
			APIKeyEnv:      pc.APIKeyEnv,
			Project:        pc.Project,
			Location:       pc.Location,
			UseProjectPath: pc.UseProjectPath,
			HTTPClient:     client,
		}, nil
	case "anthropic":
		return &AnthropicProvider{
			Model:      pc.Model,
			BaseURL:    effectiveBase,
			APIKeyEnv:  pc.APIKeyEnv,
			HTTPClient: client,
		}, nil
	case "bedrock":
		region := strings.TrimSpace(pc.Region)
		if region == "" {
			region = strings.TrimSpace(pc.Location)
		}
		return &BedrockProvider{
			Model:      pc.Model,
			Region:     region,
			BaseURL:    effectiveBase,
			APIKeyEnv:  pc.APIKeyEnv,
			HTTPClient: client,
		}, nil
	default:
		return nil, fmt.Errorf("provider %q has unsupported type %q", name, pc.Type)
	}
}
