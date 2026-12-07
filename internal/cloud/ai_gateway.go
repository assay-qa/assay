package cloud

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/model"
)

const (
	// AIModeManaged bills against hosted Assay Managed AI Credits with configurable margin/spend caps.
	AIModeManaged = "managed"
	// AIModeBYOK routes tenant BYOK API keys with a strict $0-markup pass-through guarantee (BRD §5).
	AIModeBYOK = "byok"
)

// OrgAIBudgetPolicy configures per-organization Managed vs $0-markup BYOK routing and monthly spend caps (BRD §5).
type OrgAIBudgetPolicy struct {
	TenantID           string    `json:"tenantId"`
	Mode               string    `json:"mode"` // "managed" | "byok"
	MonthlySpendCapUSD float64   `json:"monthlySpendCapUsd"`
	MarkupPct          float64   `json:"markupPct"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

// OrgAIUsageSummary reports per-org spend, remaining cap, and role/provider attribution.
type OrgAIUsageSummary struct {
	TenantID       string             `json:"tenantId"`
	Policy         OrgAIBudgetPolicy  `json:"policy"`
	SpentUSD       float64            `json:"spentUsd"`
	RemainingUSD   float64            `json:"remainingUsd"`
	CapExceeded    bool               `json:"capExceeded"`
	TotalTokensIn  int                `json:"totalTokensIn"`
	TotalTokensOut int                `json:"totalTokensOut"`
	MarkupUSD      float64            `json:"markupUsd"`
	ByRole         map[string]float64 `json:"byRole,omitempty"`
	ByProvider     map[string]float64 `json:"byProvider,omitempty"`
}

// AIGatewayRequest submits a role model invocation through the Managed / BYOK AI Gateway.
type AIGatewayRequest struct {
	RunID            string  `json:"runId,omitempty"`
	TestID           string  `json:"testId,omitempty"`
	RoleID           string  `json:"roleId"`
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	EstimatedCostUSD float64 `json:"estimatedCostUsd,omitempty"`
	BYOKKey          string  `json:"byokKey,omitempty"`
	Prompt           string  `json:"prompt,omitempty"`
}

// AIGatewayResponse captures provider tokens, pass-through vs managed cost, and completion text.
type AIGatewayResponse struct {
	InvocationID    string  `json:"invocationId"`
	Mode            string  `json:"mode"`
	Provider        string  `json:"provider"`
	Model           string  `json:"model"`
	TokensIn        int     `json:"tokensIn"`
	TokensOut       int     `json:"tokensOut"`
	ProviderCostUSD float64 `json:"providerCostUsd"`
	MarkupUSD       float64 `json:"markupUsd"`
	BilledCostUSD   float64 `json:"billedCostUsd"`
	Content         string  `json:"content"`
}

// AIForwardFunc executes the upstream LLM provider call when approved by the org spend-cap gate.
type AIForwardFunc func(ctx context.Context, policy OrgAIBudgetPolicy, req AIGatewayRequest) (AIGatewayResponse, error)

// AIGateway enforces per-org monthly spend caps (ASY-COST-CAP) and $0-markup BYOK pass-through.
type AIGateway struct {
	mu        sync.Mutex
	store     Store
	policies  map[string]OrgAIBudgetPolicy
	markupByT map[string]float64
	forwardFn AIForwardFunc
}

// NewAIGateway constructs an AIGateway backed by store.
func NewAIGateway(store Store, forwardFn AIForwardFunc) *AIGateway {
	if store == nil {
		store = NewMemoryStore(0)
	}
	if forwardFn == nil {
		forwardFn = func(_ context.Context, policy OrgAIBudgetPolicy, req AIGatewayRequest) (AIGatewayResponse, error) {
			cost := req.EstimatedCostUSD
			if cost <= 0 {
				cost = 0.001
			}
			return AIGatewayResponse{
				Provider:        req.Provider,
				Model:           req.Model,
				TokensIn:        200,
				TokensOut:       60,
				ProviderCostUSD: cost,
				Content:         `{"ok":true}`,
			}, nil
		}
	}
	return &AIGateway{
		store:     store,
		policies:  make(map[string]OrgAIBudgetPolicy),
		markupByT: make(map[string]float64),
		forwardFn: forwardFn,
	}
}

// SetPolicy configures an organization's AI budget cap and billing mode, enforcing 0% markup on BYOK.
func (g *AIGateway) SetPolicy(policy OrgAIBudgetPolicy) (OrgAIBudgetPolicy, error) {
	tid := strings.TrimSpace(policy.TenantID)
	if tid == "" {
		return OrgAIBudgetPolicy{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	mode := strings.ToLower(strings.TrimSpace(policy.Mode))
	if mode == "" {
		mode = AIModeBYOK
	}
	if mode != AIModeManaged && mode != AIModeBYOK {
		return OrgAIBudgetPolicy{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: fmt.Sprintf("unsupported AI gateway mode %q (expected managed or byok)", policy.Mode)}
	}
	if policy.MonthlySpendCapUSD < 0 || policy.MarkupPct < 0 {
		return OrgAIBudgetPolicy{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "monthlySpendCapUsd and markupPct must be >= 0"}
	}
	if mode == AIModeBYOK && policy.MarkupPct > 0 {
		return OrgAIBudgetPolicy{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "$0-markup BYOK mode prohibits non-zero markupPct (BRD §5)"}
	}
	policy.TenantID = tid
	policy.Mode = mode
	policy.UpdatedAt = time.Now().UTC()

	g.mu.Lock()
	g.policies[tid] = policy
	g.mu.Unlock()
	return policy, nil
}

// GetUsage computes live per-org spend, remaining cap, and role/provider cost attribution.
func (g *AIGateway) GetUsage(ctx context.Context, tenantID string) (OrgAIUsageSummary, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return OrgAIUsageSummary{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	g.mu.Lock()
	policy := g.policyLocked(tid)
	markupUSD := g.markupByT[tid]
	g.mu.Unlock()

	invs, err := g.store.ListModelInvocations(ctx, tid, "")
	if err != nil {
		return OrgAIUsageSummary{}, err
	}
	byRole := map[string]float64{}
	byProvider := map[string]float64{}
	spent := 0.0
	tokIn, tokOut := 0, 0
	for _, inv := range invs {
		spent += inv.CostUSD
		tokIn += inv.TokensIn
		tokOut += inv.TokensOut
		byRole[inv.RoleID] += inv.CostUSD
		byProvider[inv.Provider] += inv.CostUSD
	}
	rem := 0.0
	exceeded := false
	if policy.MonthlySpendCapUSD > 0 {
		rem = policy.MonthlySpendCapUSD - spent
		if rem <= 0 {
			rem = 0
			exceeded = true
		}
	}
	return OrgAIUsageSummary{
		TenantID:       tid,
		Policy:         policy,
		SpentUSD:       spent,
		RemainingUSD:   rem,
		CapExceeded:    exceeded,
		TotalTokensIn:  tokIn,
		TotalTokensOut: tokOut,
		MarkupUSD:      markupUSD,
		ByRole:         byRole,
		ByProvider:     byProvider,
	}, nil
}

// Invoke enforces per-org spend caps (429 ASY-COST-CAP) and $0-markup BYOK pass-through, logging cost attribution.
func (g *AIGateway) Invoke(ctx context.Context, tenantID string, req AIGatewayRequest) (AIGatewayResponse, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return AIGatewayResponse{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	if strings.TrimSpace(req.RoleID) == "" || strings.TrimSpace(req.Model) == "" {
		return AIGatewayResponse{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "roleId and model are required"}
	}

	g.mu.Lock()
	policy := g.policyLocked(tid)
	g.mu.Unlock()

	usage, err := g.GetUsage(ctx, tid)
	if err != nil {
		return AIGatewayResponse{}, err
	}
	if policy.MonthlySpendCapUSD > 0 && (usage.SpentUSD+req.EstimatedCostUSD) > policy.MonthlySpendCapUSD {
		return AIGatewayResponse{}, &CloudError{
			Code:       model.ErrCodeCostCap,
			HTTPStatus: http.StatusTooManyRequests,
			Message:    fmt.Sprintf("org monthly AI spend cap reached ($%.4f + est $%.4f > cap $%.4f)", usage.SpentUSD, req.EstimatedCostUSD, policy.MonthlySpendCapUSD),
		}
	}

	if policy.Mode == AIModeBYOK && strings.TrimSpace(req.BYOKKey) == "" {
		return AIGatewayResponse{}, &CloudError{
			Code:       ErrCodeBadRequest,
			HTTPStatus: http.StatusBadRequest,
			Message:    "byokKey is required for BYOK AI gateway invocation",
		}
	}

	t0 := time.Now()
	resp, fwdErr := g.forwardFn(ctx, policy, req)
	if fwdErr != nil {
		return AIGatewayResponse{}, fwdErr
	}

	markup := 0.0
	if policy.Mode == AIModeManaged && policy.MarkupPct > 0 {
		markup = resp.ProviderCostUSD * (policy.MarkupPct / 100.0)
	}
	billed := resp.ProviderCostUSD + markup
	invID := "ai_" + randomHex(8)

	resp.InvocationID = invID
	resp.Mode = policy.Mode
	if resp.Provider == "" {
		resp.Provider = req.Provider
	}
	if resp.Model == "" {
		resp.Model = req.Model
	}
	resp.MarkupUSD = markup
	resp.BilledCostUSD = billed

	g.mu.Lock()
	g.markupByT[tid] += markup
	g.mu.Unlock()

	if _, rErr := g.store.RecordModelInvocation(ctx, ModelInvocationRecord{
		TenantID:     tid,
		InvocationID: invID,
		RunID:        req.RunID,
		TestID:       req.TestID,
		RoleID:       req.RoleID,
		Provider:     resp.Provider,
		Model:        resp.Model,
		TokensIn:     resp.TokensIn,
		TokensOut:    resp.TokensOut,
		CostUSD:      billed,
		LatencyMS:    time.Since(t0).Milliseconds(),
	}); rErr != nil {
		return AIGatewayResponse{}, rErr
	}
	return resp, nil
}

func (g *AIGateway) policyLocked(tenantID string) OrgAIBudgetPolicy {
	if p, ok := g.policies[tenantID]; ok {
		return p
	}
	return OrgAIBudgetPolicy{
		TenantID:           tenantID,
		Mode:               AIModeBYOK,
		MonthlySpendCapUSD: 100.0,
		MarkupPct:          0.0,
	}
}
