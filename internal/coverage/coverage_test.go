package coverage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/triage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type mockRole07Provider struct {
	name    string
	content string
}

func (m *mockRole07Provider) Name() string { return m.name }

func (m *mockRole07Provider) CompleteJSON(context.Context, model.RoleRequest) (model.ProviderResponse, error) {
	return model.ProviderResponse{
		Provider:  m.name,
		Model:     "cov-test",
		Content:   m.content,
		TokensIn:  90,
		TokensOut: 40,
	}, nil
}

func writeTestSpec(t *testing.T, path, id, acRef, clauseID string, withAssertion bool) {
	t.Helper()
	assertBlock := "[]"
	if withAssertion {
		assertBlock = `[{"id":"a1","mode":"hard","kind":"visible","acClauseId":"` + clauseID + `"}]`
	}
	raw := `{
  "schemaVersion": "assay.test.v1",
  "id": "` + id + `",
  "title": "Test ` + id + `",
  "driver": "web",
  "metadata": {
    "acRefs": ["` + acRef + `"]
  },
  "steps": [
    {
      "id": "step_1",
      "order": 1,
      "intent": "Open page",
      "driverTarget": "web",
      "action": "open",
      "input": {"url": "{{BASE_URL}}"},
      "assertions": ` + assertBlock + `
    }
  ]
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir spec dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write spec %s: %v", path, err)
	}
}

func TestParseACDocumentAndRemoteSync(t *testing.T) {
	md := `
# Story PAY-142: Promo checkout
- PAY-142#AC-1: Valid 20% promo updates cart total
- AC-2: Invalid promo displays inline error
`
	parsedMD := ParseACDocument(md, "story.md")
	if len(parsedMD) != 2 || parsedMD[0].ID != "PAY-142#AC-1" || parsedMD[1].ID != "PAY-142#AC-2" {
		t.Fatalf("unexpected Markdown AC parse: %+v", parsedMD)
	}

	jsonDoc := `{"stories":[{"id":"AUTH-19","title":"SSO","acceptanceCriteria":["AC-1: OIDC login succeeds"]}]}`
	parsedJSON := ParseACDocument(jsonDoc, "stories.json")
	if len(parsedJSON) != 1 || parsedJSON[0].ID != "AUTH-19#AC-1" || parsedJSON[0].StoryID != "AUTH-19" {
		t.Fatalf("unexpected JSON AC parse: %+v", parsedJSON)
	}

	// Socket-free mock RoundTripper verifying Jira & Linear parsers cleanly inside sandbox.
	jiraClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.Contains(r.URL.Path, "/rest/api/3/search/jql") {
				t.Fatalf("unexpected Jira URL path: %s", r.URL.Path)
			}
			body := `{"issues":[{"key":"PAY-200","fields":{"summary":"Refunds","description":"AC-1: Partial refund succeeds\nAC-2: Over-refund rejected"}}]}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		}),
	}
	jiraACs, err := SyncJira(context.Background(), "https://jira.example.test", "qa@example.test", "tok", "PAY", jiraClient)
	if err != nil || len(jiraACs) != 2 || jiraACs[0].ID != "PAY-200#AC-1" {
		t.Fatalf("SyncJira unexpected: %+v err=%v", jiraACs, err)
	}

	linearClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := `{"data":{"issues":{"nodes":[{"identifier":"ENG-77","title":"Export CSV","description":"- AC-1: CSV downloads cleanly"}]}}}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		}),
	}
	linearACs, err := SyncLinear(context.Background(), "lin_api_test", "ENG", linearClient)
	if err != nil || len(linearACs) != 1 || linearACs[0].ID != "ENG-77#AC-1" {
		t.Fatalf("SyncLinear unexpected: %+v err=%v", linearACs, err)
	}
}

func TestEngineComputesAllStatusesFlakeQuarantineAndRole07Partial(t *testing.T) {
	workDir := t.TempDir()
	acPath := filepath.Join(workDir, "stories.json")
	acDoc := `{
  "stories": [
    {
      "id": "PAY-142",
      "acceptanceCriteria": [
        "AC-1: Valid promo passes on non-quarantined run",
        "AC-2: Invalid promo fails on latest run",
        "AC-3: Quarantined flaky test cannot count as green coverage",
        "AC-4: Partial assertion coverage flagged by ROLE-07",
        "AC-5: Uncovered acceptance criterion has no linked spec"
      ]
    }
  ]
}`
	if err := os.WriteFile(acPath, []byte(acDoc), 0o600); err != nil {
		t.Fatalf("write ac file: %v", err)
	}

	writeTestSpec(t, filepath.Join(workDir, "tests", "ac1.assay.json"), "tst_pass", "PAY-142#AC-1", "PAY-142#AC-1", true)
	writeTestSpec(t, filepath.Join(workDir, "tests", "ac2.assay.json"), "tst_fail", "PAY-142#AC-2", "PAY-142#AC-2", true)
	writeTestSpec(t, filepath.Join(workDir, "tests", "ac3.assay.json"), "tst_flake", "PAY-142#AC-3", "PAY-142#AC-3", true)
	writeTestSpec(t, filepath.Join(workDir, "tests", "ac4.assay.json"), "tst_partial", "PAY-142#AC-4", "PAY-142#AC-4", true)

	flakePath := filepath.Join(workDir, ".assay", "flakes.json")
	store := triage.NewFileFlakeStore(flakePath, 20)
	// Record passing run for tst_pass, failing run for tst_fail, passing run for tst_partial, and 3 consecutive flaky passes (quarantined!) for tst_flake.
	_, _ = store.RecordRun(triage.RunObservation{RunID: "r1", TestID: "tst_pass", Passed: true})
	_, _ = store.RecordRun(triage.RunObservation{RunID: "r1", TestID: "tst_fail", Passed: false})
	_, _ = store.RecordRun(triage.RunObservation{RunID: "r1", TestID: "tst_partial", Passed: true})
	for i := 0; i < 3; i++ {
		_, _ = store.RecordRun(triage.RunObservation{RunID: "rf", TestID: "tst_flake", Passed: true, FlakyPass: true, RetriesUsed: 1})
	}

	// Verify new FileFlakeStore.ListRecords helper.
	recs, err := store.ListRecords()
	if err != nil || len(recs) != 4 {
		t.Fatalf("expected 4 flake records from ListRecords, got %d err=%v", len(recs), err)
	}

	// Configure ROLE-07 to flag PAY-142#AC-4 as PARTIAL with missingClauses.
	role07JSON, _ := json.Marshal(map[string]any{
		"mappings": []map[string]any{
			{
				"acId":           "PAY-142#AC-4",
				"coverageState":  "PARTIAL",
				"matchedTestIds": []string{"tst_partial"},
				"missingClauses": []string{"expired coupon error banner text"},
			},
		},
	})
	router := model.NewRoleRouter(model.RouterOptions{
		Providers: map[model.RoleID][]model.ModelProvider{
			model.RoleCoverageMapper: {&mockRole07Provider{name: "r7-mock", content: string(role07JSON)}},
		},
		PricingByProvider: map[string]model.Pricing{
			"r7-mock": {InputPer1M: 1.0, OutputPer1M: 2.0},
		},
	})

	matrix, err := NewEngine(router).Compute(context.Background(), Options{
		SpecDir:        workDir,
		ACFiles:        []string{acPath},
		FlakeStorePath: flakePath,
	})
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}

	if matrix.MapperSource != "role-07" || matrix.CostUSD <= 0 {
		t.Fatalf("expected role-07 mapper with cost > 0, got %s cost=%f", matrix.MapperSource, matrix.CostUSD)
	}
	s := matrix.Summary
	if s.TotalACs != 5 || s.CoveredPassing != 1 || s.CoveredFailing != 1 ||
		s.CoveredFlakyQuarantined != 1 || s.Partial != 1 || s.Uncovered != 1 {
		t.Fatalf("unexpected coverage summary counts: %+v", s)
	}
	if s.CoveragePct != 20.0 || s.QuarantinedTests != 1 {
		t.Fatalf("expected CoveragePct=20.0 (only non-quarantined passing) and QuarantinedTests=1, got %+v", s)
	}

	byID := make(map[string]Entry, len(matrix.Entries))
	for _, e := range matrix.Entries {
		byID[e.ACID] = e
	}
	if byID["PAY-142#AC-3"].Status != StatusCoveredFlakyQuarantined {
		t.Fatalf("quarantined test must produce COVERED_FLAKY_QUARANTINED, got %+v", byID["PAY-142#AC-3"])
	}
	if byID["PAY-142#AC-4"].Status != StatusPartial || len(byID["PAY-142#AC-4"].MissingClauses) != 1 {
		t.Fatalf("expected PARTIAL with missingClauses from ROLE-07, got %+v", byID["PAY-142#AC-4"])
	}
	if byID["PAY-142#AC-5"].Status != StatusUncovered {
		t.Fatalf("expected UNCOVERED, got %+v", byID["PAY-142#AC-5"])
	}
}
