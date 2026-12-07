package cloud

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/assay-qa/assay/internal/heal"
)

// Permission identifies a fine-grained Control Plane capability guarded by 4-role RBAC (SRS-026).
type Permission string

const (
	PermRead                   Permission = "read"
	PermSuitesWrite            Permission = "suites:write"
	PermTestsWrite             Permission = "tests:write"
	PermRunsWrite              Permission = "runs:write"
	PermEvidenceWrite          Permission = "evidence:write"
	PermEvidencePurge          Permission = "evidence:purge"
	PermShardsWrite            Permission = "shards:write"
	PermWorkersWrite           Permission = "workers:write"
	PermAIInvoke               Permission = "ai:invoke"
	PermAIBudgetWrite          Permission = "ai:budget"
	PermIntegrationsWrite      Permission = "integrations:write"
	PermHealApproveLocator     Permission = "approvals:locator"
	PermHealApproveExpectation Permission = "approvals:lead"
	PermHealEscalate           Permission = "approvals:escalate"
	PermAuditRead              Permission = "audit:read"
	PermSignOffExport          Permission = "signoff:export"
	PermSSOAdmin               Permission = "sso:admin"
	PermSCIMAdmin              Permission = "scim:admin"
	PermRBACAdmin              Permission = "rbac:admin"
)

// RoleRank orders the canonical 4 RBAC roles from least to most privileged (SRS-026).
func RoleRank(role string) (int, bool) {
	norm, ok := NormalizeRole(role)
	if !ok {
		return 0, false
	}
	switch norm {
	case RoleViewer:
		return 1, true
	case RoleAuthor:
		return 2, true
	case RoleLead:
		return 3, true
	case RoleAdmin:
		return 4, true
	default:
		return 0, false
	}
}

// NormalizeRole canonicalizes RBAC role strings ("viewer", "author"/"analyst", "lead", "admin")
// and fails closed on empty or unrecognized roles.
func NormalizeRole(role string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case RoleViewer, "pm":
		return RoleViewer, true
	case RoleAuthor, RoleAnalyst:
		return RoleAuthor, true
	case RoleLead:
		return RoleLead, true
	case RoleAdmin:
		return RoleAdmin, true
	default:
		return "", false
	}
}

// ClampRole returns requested constrained so an authenticated caller can never elevate beyond their token/session role.
func ClampRole(authenticatedRole, requested string) (string, bool) {
	authNorm, ok := NormalizeRole(authenticatedRole)
	if !ok {
		return "", false
	}
	if strings.TrimSpace(requested) == "" {
		return authNorm, true
	}
	reqNorm, ok := NormalizeRole(requested)
	if !ok {
		return "", false
	}
	authRank, _ := RoleRank(authNorm)
	reqRank, _ := RoleRank(reqNorm)
	if reqRank > authRank {
		return authNorm, true
	}
	return reqNorm, true
}

// HighestRole returns the higher-privilege role among two candidates.
func HighestRole(a, b string) string {
	ra, oka := RoleRank(a)
	rb, okb := RoleRank(b)
	switch {
	case !oka && !okb:
		return ""
	case !oka:
		nb, _ := NormalizeRole(b)
		return nb
	case !okb:
		na, _ := NormalizeRole(a)
		return na
	case rb > ra:
		nb, _ := NormalizeRole(b)
		return nb
	default:
		na, _ := NormalizeRole(a)
		return na
	}
}

// RequiredRoleForPermission returns the minimum canonical RBAC role required for perm.
func RequiredRoleForPermission(perm Permission) string {
	switch perm {
	case PermRead:
		return RoleViewer
	case PermSuitesWrite, PermTestsWrite, PermRunsWrite, PermEvidenceWrite,
		PermShardsWrite, PermWorkersWrite, PermAIInvoke, PermIntegrationsWrite,
		PermHealApproveLocator, PermHealEscalate:
		return RoleAuthor
	case PermHealApproveExpectation, PermEvidencePurge, PermAIBudgetWrite,
		PermAuditRead, PermSignOffExport:
		return RoleLead
	case PermSSOAdmin, PermSCIMAdmin, PermRBACAdmin:
		return RoleAdmin
	default:
		return RoleAdmin
	}
}

// DefaultScopesForRole returns the standard CLI/token scopes granted to a canonical RBAC role.
func DefaultScopesForRole(role string) []string {
	norm, ok := NormalizeRole(role)
	if !ok {
		return nil
	}
	switch norm {
	case RoleViewer:
		return []string{string(PermRead)}
	case RoleAuthor:
		return []string{
			string(PermRead), string(PermSuitesWrite), string(PermTestsWrite),
			string(PermRunsWrite), string(PermEvidenceWrite), string(PermShardsWrite),
			string(PermWorkersWrite), string(PermAIInvoke), string(PermIntegrationsWrite),
			string(PermHealApproveLocator), string(PermHealEscalate),
		}
	case RoleLead:
		return []string{
			string(PermRead), string(PermSuitesWrite), string(PermTestsWrite),
			string(PermRunsWrite), string(PermEvidenceWrite), string(PermEvidencePurge),
			string(PermShardsWrite), string(PermWorkersWrite), string(PermAIInvoke),
			string(PermAIBudgetWrite), string(PermIntegrationsWrite),
			string(PermHealApproveLocator), string(PermHealApproveExpectation),
			string(PermHealEscalate), string(PermAuditRead), string(PermSignOffExport),
		}
	case RoleAdmin:
		return []string{"*"}
	default:
		return nil
	}
}

// Authorize enforces fail-closed 4-role RBAC plus optional explicit token scopes.
func Authorize(ident TenantIdentity, perm Permission) *CloudError {
	if strings.TrimSpace(ident.TenantID) == "" {
		return &CloudError{
			Code:       ErrCodeTenantRequired,
			HTTPStatus: http.StatusBadRequest,
			Message:    "tenantId is required",
		}
	}
	normRole, ok := NormalizeRole(ident.Role)
	if !ok {
		return &CloudError{
			Code:       ErrCodeRoleDenied,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("unknown or missing RBAC role %q (fail-closed)", ident.Role),
		}
	}
	haveRank, _ := RoleRank(normRole)
	minRole := RequiredRoleForPermission(perm)
	needRank, _ := RoleRank(minRole)

	if haveRank < needRank {
		if perm == PermHealApproveExpectation {
			return &CloudError{
				Code:       heal.ErrCodeLeadRequired,
				HTTPStatus: http.StatusForbidden,
				Message:    fmt.Sprintf("EXPECTATION_CHANGE approval requires QA Lead or Admin role (caller role=%q)", normRole),
			}
		}
		if normRole == RoleViewer {
			return &CloudError{
				Code:       ErrCodeForbidden,
				HTTPStatus: http.StatusForbidden,
				Message:    fmt.Sprintf("viewer seat is read-only; permission %q requires %s+", perm, minRole),
			}
		}
		return &CloudError{
			Code:       ErrCodeRoleDenied,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("permission %q requires %s role (caller role=%q)", perm, minRole, normRole),
		}
	}

	if len(ident.Scopes) > 0 && !HasScope(ident.Scopes, perm) {
		return &CloudError{
			Code:       ErrCodeScopeDenied,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("token missing required scope %q", perm),
		}
	}
	return nil
}

// HasScope reports whether scopes permits perm (supports "*", "prefix:*", or exact match).
func HasScope(scopes []string, perm Permission) bool {
	target := strings.ToLower(strings.TrimSpace(string(perm)))
	prefix := strings.SplitN(target, ":", 2)[0]
	for _, raw := range scopes {
		s := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case s == "*", s == target, s == prefix+":*":
			return true
		case target == "read" && s == "read":
			return true
		}
	}
	return false
}
