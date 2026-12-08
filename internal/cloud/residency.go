package cloud

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
)

const (
	// RegionUS and RegionEU define canonical Enterprise data residency regions (PRD-024, SRS-028).
	RegionUS = "us"
	RegionEU = "eu"

	// MinWORMRetentionDays and MaxWORMRetentionDays enforce TSD §6.2 365-day to 7-year Enterprise WORM retention.
	MinWORMRetentionDays = 365
	MaxWORMRetentionDays = 2555 // 7 years
)

// DataResidencyPolicy pins a tenant's Evidence Bundles and retention controls to an approved region.
type DataResidencyPolicy struct {
	TenantID          string `json:"tenantId"`
	Region            string `json:"region"`                      // "us" | "eu"
	CloudRegion       string `json:"cloudRegion,omitempty"`       // e.g. "eu-central-1", "us-east-1"
	PinnedBucket      string `json:"pinnedBucket,omitempty"`      // Optional override bucket for tenant/region
	PinnedEndpoint    string `json:"pinnedEndpoint,omitempty"`    // Optional regional VPC endpoint override
	WORMLocked        bool   `json:"wormLocked,omitempty"`        // When true, prevents premature deletion
	WORMRetentionDays int    `json:"wormRetentionDays,omitempty"` // 365..2555 when WORM enabled
}

// RegionalStorageRouter enforces EU/US regional object store pinning and TSD §6.2 WORM retention policies.
type RegionalStorageRouter struct {
	mu       sync.RWMutex
	regions  map[string]ObjectStorageConfig
	policies map[string]DataResidencyPolicy
}

// NewRegionalStorageRouter constructs a router seeded with regional storage presets.
func NewRegionalStorageRouter(regionPresets map[string]ObjectStorageConfig) *RegionalStorageRouter {
	r := &RegionalStorageRouter{
		regions:  make(map[string]ObjectStorageConfig),
		policies: make(map[string]DataResidencyPolicy),
	}
	for k, cfg := range regionPresets {
		r.regions[strings.ToLower(strings.TrimSpace(k))] = cfg
	}
	return r
}

// SetRegionStorage registers default ObjectStorageConfig for "us" or "eu".
func (r *RegionalStorageRouter) SetRegionStorage(region string, cfg ObjectStorageConfig) error {
	norm, err := normalizeMacroRegion(region)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Region) != "" && !cloudRegionBelongsToMacro(cfg.Region, norm) {
		return &CloudError{
			Code:       ErrCodeResidencyViolation,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("storage region %q violates macro region pinning %q", cfg.Region, norm),
		}
	}
	r.mu.Lock()
	r.regions[norm] = cfg
	r.mu.Unlock()
	return nil
}

// SetPolicy validates and persists a tenant's regional residency and WORM retention policy (TSD §6.2).
func (r *RegionalStorageRouter) SetPolicy(pol DataResidencyPolicy) (DataResidencyPolicy, error) {
	tid := strings.TrimSpace(pol.TenantID)
	if tid == "" {
		return DataResidencyPolicy{}, &CloudError{
			Code:       ErrCodeTenantRequired,
			HTTPStatus: http.StatusBadRequest,
			Message:    "tenantId is required for data residency policy",
		}
	}
	norm, err := normalizeMacroRegion(pol.Region)
	if err != nil {
		return DataResidencyPolicy{}, err
	}
	pol.Region = norm

	if strings.TrimSpace(pol.CloudRegion) == "" {
		if norm == RegionEU {
			pol.CloudRegion = "eu-central-1"
		} else {
			pol.CloudRegion = "us-east-1"
		}
	} else if !cloudRegionBelongsToMacro(pol.CloudRegion, norm) {
		return DataResidencyPolicy{}, &CloudError{
			Code:       ErrCodeResidencyViolation,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("cloudRegion %q is incompatible with %q data residency", pol.CloudRegion, norm),
		}
	}

	if pol.WORMLocked {
		if pol.WORMRetentionDays == 0 {
			pol.WORMRetentionDays = MinWORMRetentionDays
		}
		if pol.WORMRetentionDays < MinWORMRetentionDays || pol.WORMRetentionDays > MaxWORMRetentionDays {
			return DataResidencyPolicy{}, &CloudError{
				Code:       ErrCodeBadRequest,
				HTTPStatus: http.StatusBadRequest,
				Message:    fmt.Sprintf("wormRetentionDays must be between %d (1y) and %d (7y), got %d", MinWORMRetentionDays, MaxWORMRetentionDays, pol.WORMRetentionDays),
			}
		}
	} else if pol.WORMRetentionDays != 0 && (pol.WORMRetentionDays < DefaultHostedRetentionDays || pol.WORMRetentionDays > MaxWORMRetentionDays) {
		return DataResidencyPolicy{}, &CloudError{
			Code:       ErrCodeBadRequest,
			HTTPStatus: http.StatusBadRequest,
			Message:    fmt.Sprintf("retentionDays must be between %d and %d", DefaultHostedRetentionDays, MaxWORMRetentionDays),
		}
	}

	r.mu.Lock()
	r.policies[tid] = pol
	r.mu.Unlock()
	return pol, nil
}

// GetPolicy retrieves a tenant's DataResidencyPolicy, if configured.
func (r *RegionalStorageRouter) GetPolicy(tenantID string) (DataResidencyPolicy, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.policies[strings.TrimSpace(tenantID)]
	return p, ok
}

// ResolveForTenant returns the effective regional ObjectStorageConfig and policy for tenantID,
// failing closed with ASY-VPC-RESIDENCY if the resolved storage region conflicts with tenant pinning.
func (r *RegionalStorageRouter) ResolveForTenant(tenantID string, base ObjectStorageConfig) (ObjectStorageConfig, DataResidencyPolicy, error) {
	if r == nil {
		return base, DataResidencyPolicy{}, nil
	}
	r.mu.RLock()
	pol, hasPol := r.policies[strings.TrimSpace(tenantID)]
	preset, hasPreset := r.regions[pol.Region]
	r.mu.RUnlock()
	if !hasPol {
		return base, DataResidencyPolicy{}, nil
	}

	eff := base
	if hasPreset {
		if strings.TrimSpace(preset.Provider) != "" {
			eff.Provider = preset.Provider
		}
		if strings.TrimSpace(preset.Bucket) != "" {
			eff.Bucket = preset.Bucket
		}
		if strings.TrimSpace(preset.Region) != "" {
			eff.Region = preset.Region
		}
		if strings.TrimSpace(preset.Endpoint) != "" {
			eff.Endpoint = preset.Endpoint
		}
		if strings.TrimSpace(preset.LocalRoot) != "" {
			eff.LocalRoot = preset.LocalRoot
		}
		if strings.TrimSpace(preset.AccessKeyID) != "" {
			eff.AccessKeyID = preset.AccessKeyID
			eff.SecretAccessKey = preset.SecretAccessKey
		}
	}
	if strings.TrimSpace(pol.CloudRegion) != "" {
		eff.Region = strings.TrimSpace(pol.CloudRegion)
	}
	if strings.TrimSpace(pol.PinnedBucket) != "" {
		eff.Bucket = strings.TrimSpace(pol.PinnedBucket)
	}
	if strings.TrimSpace(pol.PinnedEndpoint) != "" {
		eff.Endpoint = strings.TrimSpace(pol.PinnedEndpoint)
	}
	if pol.WORMRetentionDays > 0 {
		eff.RetentionDays = pol.WORMRetentionDays
	}
	if strings.TrimSpace(eff.Region) != "" && !cloudRegionBelongsToMacro(eff.Region, pol.Region) {
		return ObjectStorageConfig{}, DataResidencyPolicy{}, &CloudError{
			Code:       ErrCodeResidencyViolation,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("resolved storage region %q violates %q residency policy", eff.Region, pol.Region),
		}
	}
	return eff, pol, nil
}

func normalizeMacroRegion(region string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(region)) {
	case RegionUS, "us-east", "us-west":
		return RegionUS, nil
	case RegionEU, "eu-central", "eu-west":
		return RegionEU, nil
	default:
		return "", &CloudError{
			Code:       ErrCodeResidencyViolation,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("unsupported data residency region %q (expected %q or %q)", region, RegionUS, RegionEU),
		}
	}
}

func cloudRegionBelongsToMacro(cloudRegion, macro string) bool {
	cr := strings.ToLower(strings.TrimSpace(cloudRegion))
	switch macro {
	case RegionEU:
		return cr == RegionEU || strings.HasPrefix(cr, "eu-") || strings.HasPrefix(cr, "europe-")
	case RegionUS:
		return cr == RegionUS || strings.HasPrefix(cr, "us-") || strings.HasPrefix(cr, "northamerica-")
	default:
		return false
	}
}
