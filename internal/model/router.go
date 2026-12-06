package model

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/assay-qa/assay/internal/telemetry"
)

// RouterOptions configures RoleRouter provider chains, token pricing, and budget caps.
type RouterOptions struct {
	Providers         map[RoleID][]ModelProvider
	PricingByProvider map[string]Pricing
	Budget            BudgetConfig
	Tracer            *telemetry.Tracer
}

// InvokeRequest encapsulates one role invocation with untrusted DOM/AX evidence to nonce-wrap (ADR-009).
type InvokeRequest struct {
	RoleID           RoleID
	System           string
	Origin           string
	UntrustedPayload any
	Images           []ImageAttachment
	UserInstruction  string
	ValidEvidenceIDs map[string]bool
	JSONSchema       json.RawMessage
	MaxTokens        int
	Temperature      float64
	MaxOutputChars   int
}

// InvocationRecord logs per-attempt telemetry, nonces, and token/USD accounting.
type InvocationRecord struct {
	RoleID      RoleID  `json:"roleId"`
	Provider    string  `json:"provider"`
	Model       string  `json:"model"`
	Attempt     int     `json:"attempt"`
	RetriesUsed int     `json:"retriesUsed"`
	TokensIn    int     `json:"tokensIn"`
	TokensOut   int     `json:"tokensOut"`
	CostUSD     float64 `json:"costUsd"`
	LatencyMS   float64 `json:"latencyMs"`
	Nonce       string  `json:"nonce,omitempty"`
	Status      string  `json:"status"`
	Error       string  `json:"error,omitempty"`
}

// InvokeResult holds the validated JSON output and cost telemetry for a completed role invocation.
type InvokeResult struct {
	Data        map[string]any `json:"data"`
	RawContent  string         `json:"rawContent"`
	Provider    string         `json:"provider"`
	Model       string         `json:"model"`
	Nonce       string         `json:"nonce"`
	TokensIn    int            `json:"tokensIn"`
	TokensOut   int            `json:"tokensOut"`
	CostUSD     float64        `json:"costUsd"`
	LatencyMS   float64        `json:"latencyMs"`
	RetriesUsed int            `json:"retriesUsed"`
}

// RoleRouter orchestrates per-role routing, ADR-009 boundaries, ASY-MOD-SCHEMA retries, and ASY-COST-CAP breakers.
type RoleRouter struct {
	mu          sync.Mutex
	providers   map[RoleID][]ModelProvider
	pricing     map[string]Pricing
	budget      BudgetConfig
	tracer      *telemetry.Tracer
	tokensIn    int
	tokensOut   int
	totalCost   float64
	triageCalls int
	invocations []InvocationRecord
}

// NewRoleRouter constructs a RoleRouter with safe budget defaults.
func NewRoleRouter(opts RouterOptions) *RoleRouter {
	return &RoleRouter{
		providers: opts.Providers,
		pricing:   opts.PricingByProvider,
		budget:    applyBudgetDefaults(opts.Budget),
		tracer:    opts.Tracer,
	}
}

// SetTracer attaches or replaces the OpenTelemetry tracer used by InvokeRole spans.
func (r *RoleRouter) SetTracer(t *telemetry.Tracer) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.tracer = t
	r.mu.Unlock()
}

// Tracer returns the configured OpenTelemetry tracer (nil if unset).
func (r *RoleRouter) Tracer() *telemetry.Tracer {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tracer
}

// HasRole reports whether at least one provider is configured for role.
func (r *RoleRouter) HasRole(role RoleID) bool {
	if r == nil {
		return false
	}
	return len(r.providers[role]) > 0
}

// Totals returns accumulated input tokens, output tokens, USD spend, and triage calls.
func (r *RoleRouter) Totals() (tokensIn, tokensOut int, costUSD float64, triageCalls int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tokensIn, r.tokensOut, r.totalCost, r.triageCalls
}

// Invocations returns a copy of all recorded provider attempts.
func (r *RoleRouter) Invocations() []InvocationRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]InvocationRecord, len(r.invocations))
	copy(out, r.invocations)
	return out
}

// InvokeRole wraps untrusted evidence with ADR-009 nonces, enforces ASY-COST-CAP pre-flight,
// validates output against schemas/roles.v1.json (with 1x ASY-MOD-SCHEMA repair retry), and fails over across providers.
func (r *RoleRouter) InvokeRole(ctx context.Context, req InvokeRequest) (res InvokeResult, retErr error) {
	tr := r.Tracer()
	if tr.Enabled() {
		var sp *telemetry.Span
		ctx, sp = tr.StartSpan(ctx, "assay.model.invoke", map[string]any{
			telemetry.AttrRoleID:    string(req.RoleID),
			telemetry.AttrAIInvoked: true,
		})
		defer func() {
			sp.SetAttributes(map[string]any{
				telemetry.AttrProvider:   res.Provider,
				telemetry.AttrModelID:    res.Model,
				telemetry.AttrTokensIn:   res.TokensIn,
				telemetry.AttrTokensOut:  res.TokensOut,
				telemetry.AttrCostUSD:    res.CostUSD,
				telemetry.AttrRetryCount: res.RetriesUsed,
			})
			if retErr != nil {
				sp.SetStatus(telemetry.StatusError, retErr.Error())
			} else {
				sp.SetStatus(telemetry.StatusOK, "")
			}
			sp.End()
		}()
	}

	validatedImages, err := ValidateImageAttachments(req.RoleID, req.Images)
	if err != nil {
		return InvokeResult{}, err
	}

	if err := r.checkBudgetPreflight(req.RoleID); err != nil {
		return InvokeResult{}, err
	}

	chain := r.providers[req.RoleID]
	if len(chain) == 0 {
		return InvokeResult{}, &ProviderConfigError{
			Provider: string(req.RoleID),
			Message:  fmt.Sprintf("no providers configured for %s", req.RoleID),
		}
	}

	nonce, wrapped, err := WrapUntrustedEvidence(req.Origin, req.UntrustedPayload, req.MaxOutputChars)
	if err != nil {
		return InvokeResult{}, err
	}

	instr := strings.TrimSpace(req.UserInstruction)
	if instr == "" {
		instr = fmt.Sprintf("Analyze the untrusted evidence inside nonce=%s and respond ONLY with valid JSON.", nonce)
	}
	userPrompt := instr + "\n\n" + wrapped

	schema := req.JSONSchema
	if len(schema) == 0 {
		schema = RoleSchema(req.RoleID)
	}
	systemPrompt := strings.TrimSpace(req.System)
	if len(schema) > 0 && !strings.Contains(systemPrompt, "Required JSON Schema:") {
		if systemPrompt != "" {
			systemPrompt += "\n\n"
		}
		systemPrompt += "Return ONLY a single raw JSON object (no markdown fences, no commentary). Required JSON Schema:\n" + string(schema)
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 || maxTok > r.budget.MaxTokensPerCall {
		maxTok = r.budget.MaxTokensPerCall
	}

	if req.RoleID == RoleFailureTriager {
		r.mu.Lock()
		r.triageCalls++
		r.mu.Unlock()
	}

	var lastErr error
	for _, prov := range chain {
		messages := []ChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt, Images: validatedImages},
		}

		retriesUsed := 0
		for attempt := 0; attempt < 2; attempt++ {
			var reqImages []ImageAttachment
			if attempt == 0 {
				reqImages = validatedImages
			}
			pReq := RoleRequest{
				RoleID:      req.RoleID,
				System:      systemPrompt,
				UserPrompt:  userPrompt,
				Messages:    messages,
				Images:      reqImages,
				JSONSchema:  schema,
				MaxTokens:   maxTok,
				Temperature: req.Temperature,
			}

			resp, callErr := prov.CompleteJSON(ctx, pReq)
			if callErr != nil {
				lastErr = callErr
				r.recordInvocation(InvocationRecord{
					RoleID:      req.RoleID,
					Provider:    prov.Name(),
					Attempt:     attempt + 1,
					RetriesUsed: retriesUsed,
					Nonce:       nonce,
					Status:      "PROVIDER_ERROR",
					Error:       callErr.Error(),
				})
				break // move to next fallback provider
			}

			cost := r.computeCost(prov.Name(), resp.TokensIn, resp.TokensOut)
			r.addUsage(resp.TokensIn, resp.TokensOut, cost)

			cleaned := StripThinkingAndFences(resp.Content)
			validated, valErr := ValidateRoleOutput(req.RoleID, []byte(cleaned), req.ValidEvidenceIDs)
			if valErr == nil {
				r.recordInvocation(InvocationRecord{
					RoleID:      req.RoleID,
					Provider:    resp.Provider,
					Model:       resp.Model,
					Attempt:     attempt + 1,
					RetriesUsed: retriesUsed,
					TokensIn:    resp.TokensIn,
					TokensOut:   resp.TokensOut,
					CostUSD:     cost,
					LatencyMS:   resp.LatencyMS,
					Nonce:       nonce,
					Status:      "OK",
				})
				return InvokeResult{
					Data:        validated,
					RawContent:  cleaned,
					Provider:    resp.Provider,
					Model:       resp.Model,
					Nonce:       nonce,
					TokensIn:    resp.TokensIn,
					TokensOut:   resp.TokensOut,
					CostUSD:     cost,
					LatencyMS:   resp.LatencyMS,
					RetriesUsed: retriesUsed,
				}, nil
			}

			lastErr = valErr
			retriesUsed++
			status := "SCHEMA_RETRY"
			if attempt == 1 {
				status = "SCHEMA_FAILED"
			}
			r.recordInvocation(InvocationRecord{
				RoleID:      req.RoleID,
				Provider:    resp.Provider,
				Model:       resp.Model,
				Attempt:     attempt + 1,
				RetriesUsed: retriesUsed,
				TokensIn:    resp.TokensIn,
				TokensOut:   resp.TokensOut,
				CostUSD:     cost,
				LatencyMS:   resp.LatencyMS,
				Nonce:       nonce,
				Status:      status,
				Error:       valErr.Error(),
			})

			if attempt == 0 {
				messages = append(messages,
					ChatMessage{Role: "assistant", Content: resp.Content},
					ChatMessage{
						Role:    "user",
						Content: fmt.Sprintf("Your previous JSON failed schema validation (%s). Fix and return valid JSON only.", valErr.Error()),
					},
				)
			}
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("all providers failed for %s", req.RoleID)
	}
	return InvokeResult{}, lastErr
}

func (r *RoleRouter) checkBudgetPreflight(role RoleID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.budget.MaxUSDPerRun > 0 && r.totalCost >= r.budget.MaxUSDPerRun {
		return &CostCapError{
			Message: fmt.Sprintf("run cost $%.6f reached maxUsdPerRun $%.6f before %s", r.totalCost, r.budget.MaxUSDPerRun, role),
		}
	}
	if role == RoleFailureTriager && r.budget.MaxTriagePerRun > 0 && r.triageCalls >= r.budget.MaxTriagePerRun {
		return &CostCapError{
			Message: fmt.Sprintf("triage calls %d reached maxTriagePerRun %d", r.triageCalls, r.budget.MaxTriagePerRun),
		}
	}
	return nil
}

func (r *RoleRouter) computeCost(providerName string, tokIn, tokOut int) float64 {
	p, ok := r.pricing[providerName]
	if !ok {
		return 0
	}
	return (float64(tokIn)*p.InputPer1M + float64(tokOut)*p.OutputPer1M) / 1_000_000.0
}

func (r *RoleRouter) addUsage(tokIn, tokOut int, cost float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokensIn += tokIn
	r.tokensOut += tokOut
	r.totalCost += cost
}

func (r *RoleRouter) recordInvocation(rec InvocationRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.invocations = append(r.invocations, rec)
}
