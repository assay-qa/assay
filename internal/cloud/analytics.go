package cloud

import (
	"context"
	"sort"
	"strings"
	"time"
)

// TrendPoint captures one daily bucket in the 90-day pass/flake/cost analytics series (PRD §9).
type TrendPoint struct {
	Date         string  `json:"date"`
	TotalRuns    int     `json:"totalRuns"`
	PassedRuns   int     `json:"passedRuns"`
	FailedRuns   int     `json:"failedRuns"`
	PassRatePct  float64 `json:"passRatePct"`
	FlakyRuns    int     `json:"flakyRuns"`
	FlakeRatePct float64 `json:"flakeRatePct"`
	LLMCostUSD   float64 `json:"llmCostUsd"`
	LLMCalls     int     `json:"llmCalls"`
}

// ProjectSummary summarizes health metrics per project/suite in Hosted Team Workspaces.
type ProjectSummary struct {
	SuiteID          string  `json:"suiteId"`
	Name             string  `json:"name"`
	TotalRuns        int     `json:"totalRuns"`
	PassRatePct      float64 `json:"passRatePct"`
	QuarantinedTests int     `json:"quarantinedTests"`
}

// AnalyticsSummary summarizes 90-day pass rate, flake stability, MTTR, AC coverage, and LLM cost attribution.
type AnalyticsSummary struct {
	WindowDays         int                `json:"windowDays"`
	TotalRuns          int                `json:"totalRuns"`
	OverallPassRatePct float64            `json:"overallPassRatePct"`
	MeanFlakeScore     float64            `json:"meanFlakeScore"`
	QuarantinedTests   int                `json:"quarantinedTests"`
	MTTRMinutes        float64            `json:"mttrMinutes"`
	TotalLLMCostUSD    float64            `json:"totalLlmCostUsd"`
	CostByRole         map[string]float64 `json:"costByRole,omitempty"`
	CostByProvider     map[string]float64 `json:"costByProvider,omitempty"`
	ACCoveragePct      float64            `json:"acCoveragePct"`
	TotalACs           int                `json:"totalAcs"`
	CoveredACs         int                `json:"coveredAcs"`
}

// TrendAnalyticsReport is returned by GET /api/v1/analytics/trends (hosted Control Plane & local Studio).
type TrendAnalyticsReport struct {
	TenantID         string           `json:"tenantId"`
	SuiteID          string           `json:"suiteId,omitempty"`
	SeatRole         string           `json:"seatRole"`
	IsFreeViewerSeat bool             `json:"isFreeViewerSeat"`
	GeneratedAtUTC   string           `json:"generatedAtUtc"`
	Summary          AnalyticsSummary `json:"summary"`
	Projects         []ProjectSummary `json:"projects,omitempty"`
	DailyTrends      []TrendPoint     `json:"dailyTrends"`
}

// ComputeTrendAnalytics builds multi-project 90-day pass/flake/MTTR/LLM-cost analytics for ident's tenant.
func ComputeTrendAnalytics(
	ctx context.Context,
	store Store,
	ident TenantIdentity,
	suiteID string,
	windowDays int,
	now time.Time,
) (TrendAnalyticsReport, error) {
	if windowDays <= 0 || windowDays > DefaultHostedRetentionDays {
		windowDays = DefaultHostedRetentionDays
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-time.Duration(windowDays) * 24 * time.Hour)
	filterSuite := strings.TrimSpace(suiteID)

	suites, err := store.ListSuites(ctx, ident.TenantID)
	if err != nil {
		return TrendAnalyticsReport{}, err
	}
	runs, err := store.ListRuns(ctx, ident.TenantID, "", 10000)
	if err != nil {
		return TrendAnalyticsReport{}, err
	}
	flakes, err := store.ListFlakeRecords(ctx, ident.TenantID)
	if err != nil {
		return TrendAnalyticsReport{}, err
	}
	acs, err := store.ListAcceptanceCriteria(ctx, ident.TenantID, filterSuite)
	if err != nil {
		return TrendAnalyticsReport{}, err
	}
	invs, err := store.ListModelInvocations(ctx, ident.TenantID, "")
	if err != nil {
		return TrendAnalyticsReport{}, err
	}

	// Build project summaries across all suites + filtered runs.
	suiteNames := map[string]string{}
	for _, s := range suites {
		suiteNames[s.SuiteID] = s.Name
	}
	suiteTotals := map[string]int{}
	suitePasses := map[string]int{}

	dayBuckets := map[string]*TrendPoint{}
	getDay := func(ts time.Time) *TrendPoint {
		d := ts.UTC().Format("2006-01-02")
		if b, ok := dayBuckets[d]; ok {
			return b
		}
		b := &TrendPoint{Date: d}
		dayBuckets[d] = b
		return b
	}

	var filteredRuns []RunRecord
	runSuite := map[string]string{}
	totalPassed := 0
	for _, r := range runs {
		if r.RecordedAt.Before(cutoff) {
			continue
		}
		sid := strings.TrimSpace(r.SuiteID)
		if sid == "" {
			sid = "default"
		}
		runSuite[r.RunID] = sid
		suiteTotals[sid]++
		if r.Passed {
			suitePasses[sid]++
		}
		if filterSuite != "" && r.SuiteID != filterSuite {
			continue
		}
		filteredRuns = append(filteredRuns, r)
		b := getDay(r.RecordedAt)
		b.TotalRuns++
		if r.Passed {
			b.PassedRuns++
			totalPassed++
		} else {
			b.FailedRuns++
		}
		if r.FlakyPass || r.RetriesUsed > 0 {
			b.FlakyRuns++
		}
		b.LLMCostUSD += r.LLMCostUSD
		b.LLMCalls += r.LLMCalls
	}

	costByRole := map[string]float64{}
	costByProvider := map[string]float64{}
	totalCost := 0.0
	for _, inv := range invs {
		if inv.RecordedAt.Before(cutoff) {
			continue
		}
		if filterSuite != "" {
			if rs := runSuite[inv.RunID]; rs != "" && rs != filterSuite {
				continue
			}
		}
		totalCost += inv.CostUSD
		costByRole[inv.RoleID] += inv.CostUSD
		costByProvider[inv.Provider] += inv.CostUSD
		b := getDay(inv.RecordedAt)
		b.LLMCostUSD += inv.CostUSD
		b.LLMCalls++
	}
	if totalCost == 0 {
		for _, r := range filteredRuns {
			totalCost += r.LLMCostUSD
		}
	}

	// Compute chronological MTTR across FAIL -> PASS recovery pairs per testId.
	sort.Slice(filteredRuns, func(i, j int) bool {
		return filteredRuns[i].RecordedAt.Before(filteredRuns[j].RecordedAt)
	})
	firstFailAt := map[string]time.Time{}
	var recoveryDurs []float64
	for _, r := range filteredRuns {
		if !r.Passed {
			if _, failing := firstFailAt[r.TestID]; !failing {
				firstFailAt[r.TestID] = r.RecordedAt
			}
			continue
		}
		if failTS, failing := firstFailAt[r.TestID]; failing {
			mins := r.RecordedAt.Sub(failTS).Minutes()
			if mins < 0 {
				mins = 0
			}
			recoveryDurs = append(recoveryDurs, mins)
			delete(firstFailAt, r.TestID)
		}
	}
	mttrMinutes := 0.0
	if len(recoveryDurs) > 0 {
		sum := 0.0
		for _, m := range recoveryDurs {
			sum += m
		}
		mttrMinutes = sum / float64(len(recoveryDurs))
	}

	meanFlake := 0.0
	quarantined := 0
	for _, f := range flakes {
		meanFlake += f.FlakeScore
		if f.Quarantined {
			quarantined++
		}
	}
	if len(flakes) > 0 {
		meanFlake /= float64(len(flakes))
	}

	coveredACs := 0
	for _, ac := range acs {
		if strings.EqualFold(ac.Status, "COVERED_PASSING") || strings.EqualFold(ac.Status, "PASS") {
			coveredACs++
		}
	}
	acPct := 0.0
	if len(acs) > 0 {
		acPct = (float64(coveredACs) / float64(len(acs))) * 100.0
	}

	overallPassPct := 0.0
	if len(filteredRuns) > 0 {
		overallPassPct = (float64(totalPassed) / float64(len(filteredRuns))) * 100.0
	}

	daily := make([]TrendPoint, 0, len(dayBuckets))
	for _, b := range dayBuckets {
		if b.TotalRuns > 0 {
			b.PassRatePct = (float64(b.PassedRuns) / float64(b.TotalRuns)) * 100.0
			b.FlakeRatePct = (float64(b.FlakyRuns) / float64(b.TotalRuns)) * 100.0
		}
		daily = append(daily, *b)
	}
	sort.Slice(daily, func(i, j int) bool { return daily[i].Date < daily[j].Date })

	projIDs := map[string]bool{}
	for sid := range suiteNames {
		projIDs[sid] = true
	}
	for sid := range suiteTotals {
		projIDs[sid] = true
	}
	var projects []ProjectSummary
	for sid := range projIDs {
		tot := suiteTotals[sid]
		passPct := 0.0
		if tot > 0 {
			passPct = (float64(suitePasses[sid]) / float64(tot)) * 100.0
		}
		name := suiteNames[sid]
		if name == "" {
			name = sid
		}
		projects = append(projects, ProjectSummary{
			SuiteID:          sid,
			Name:             name,
			TotalRuns:        tot,
			PassRatePct:      passPct,
			QuarantinedTests: quarantined,
		})
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].SuiteID < projects[j].SuiteID })

	seatRole := ident.Role
	if seatRole == "" {
		seatRole = RoleViewer
	}

	return TrendAnalyticsReport{
		TenantID:         ident.TenantID,
		SuiteID:          filterSuite,
		SeatRole:         seatRole,
		IsFreeViewerSeat: ident.IsViewerOnly(),
		GeneratedAtUTC:   now.UTC().Format(time.RFC3339),
		Summary: AnalyticsSummary{
			WindowDays:         windowDays,
			TotalRuns:          len(filteredRuns),
			OverallPassRatePct: overallPassPct,
			MeanFlakeScore:     meanFlake,
			QuarantinedTests:   quarantined,
			MTTRMinutes:        mttrMinutes,
			TotalLLMCostUSD:    totalCost,
			CostByRole:         costByRole,
			CostByProvider:     costByProvider,
			ACCoveragePct:      acPct,
			TotalACs:           len(acs),
			CoveredACs:         coveredACs,
		},
		Projects:    projects,
		DailyTrends: daily,
	}, nil
}
