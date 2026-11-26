// Package triage defines failure classification models and rolling flake scoring (TSD-MOD-08).
package triage

// Category matches the canonical ROLE-05 classification taxonomy.
type Category string

const (
	CategoryProductBug Category = "PRODUCT_BUG"
	CategoryUIDrift    Category = "UI_DRIFT"
	CategoryFlake      Category = "FLAKE"
	CategoryEnvData    Category = "ENV_DATA"
	CategoryModelError Category = "MODEL_ERROR"
)

// Report mirrors ROLE-05 triage JSON output with mandatory evidence citations.
type Report struct {
	Category              Category `json:"category"`
	Confidence            float64  `json:"confidence"`
	Summary               string   `json:"summary"`
	CitedEvidenceIDs      []string `json:"citedEvidenceIds"`
	IsExpectationBroken   bool     `json:"isExpectationBroken"`
	RecommendedNextAction string   `json:"recommendedNextAction"`
}

// ComputeFlakeScore calculates Assay's rolling FlakeScore (0.0..100.0) over trailing window W:
//
//	FlakeScore = 100 * (0.65 * (flips / (window - 1)) + 0.35 * (flakyPasses / window))
func ComputeFlakeScore(flips, flakyPasses, window int) float64 {
	if window <= 1 || (flips <= 0 && flakyPasses <= 0) {
		return 0.0
	}
	if flips < 0 {
		flips = 0
	}
	if flakyPasses < 0 {
		flakyPasses = 0
	}
	if flips > window-1 {
		flips = window - 1
	}
	if flakyPasses > window {
		flakyPasses = window
	}

	flipRatio := float64(flips) / float64(window-1)
	flakyPassRatio := float64(flakyPasses) / float64(window)
	score := 100.0 * (0.65*flipRatio + 0.35*flakyPassRatio)
	if score > 100.0 {
		return 100.0
	}
	return score
}
