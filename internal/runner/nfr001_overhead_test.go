package runner

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/verifier"
)

func nfr001BenchmarkSpec() *spec.TestSpec {
	return &spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "nfr001_checkout_replay",
		Title:     "NFR-001 Deterministic Replay Overhead Benchmark",
		Driver:    "web",
		Steps: []spec.Step{
			{
				ID:           "step_open",
				Order:        1,
				Intent:       "Open checkout page",
				DriverTarget: "web",
				Action:       "open",
				Input:        &spec.StepInput{URL: "http://127.0.0.1:4173/checkout"},
				Assertions: []spec.Assertion{
					{ID: "a_url", Mode: "hard", Kind: "url_matches", Expected: "http://127.0.0.1:4173/checkout"},
				},
			},
			{
				ID:           "step_email",
				Order:        2,
				Intent:       "Enter customer email",
				DriverTarget: "web",
				Action:       "fill",
				Target:       &spec.Target{Primary: spec.Locator{By: "testid", Value: "email-input"}},
				Input:        &spec.StepInput{Value: "qa@example.com"},
			},
			{
				ID:           "step_promo",
				Order:        3,
				Intent:       "Enter promo code",
				DriverTarget: "web",
				Action:       "fill",
				Target:       &spec.Target{Primary: spec.Locator{By: "testid", Value: "promo-input"}},
				Input:        &spec.StepInput{Value: "SAVE20"},
			},
			{
				ID:           "step_apply",
				Order:        4,
				Intent:       "Apply promo code",
				DriverTarget: "web",
				Action:       "click",
				Target:       &spec.Target{Primary: spec.Locator{By: "testid", Value: "apply-btn"}},
			},
			{
				ID:           "step_submit",
				Order:        5,
				Intent:       "Submit checkout order and verify confirmation",
				DriverTarget: "web",
				Action:       "click",
				Target:       &spec.Target{Primary: spec.Locator{By: "testid", Value: "submit-btn"}},
				Assertions: []spec.Assertion{
					{
						ID:       "a_total",
						Mode:     "hard",
						Kind:     "text_contains",
						Target:   &spec.Target{Primary: spec.Locator{By: "testid", Value: "cart-total"}},
						Expected: "$80.00",
					},
				},
			},
		},
		Budget: &spec.Budget{MaxStepRetries: 0, TimeoutMS: 5000},
	}
}

func makeSimulatedAgentBrowserRunner(perCallLatency time.Duration) driver.CommandRunner {
	return func(ctx context.Context, _ string, args []string, _ []string) (driver.CommandOutput, error) {
		if perCallLatency > 0 {
			timer := time.NewTimer(perCallLatency)
			select {
			case <-ctx.Done():
				timer.Stop()
				return driver.CommandOutput{}, ctx.Err()
			case <-timer.C:
			}
		}

		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "get count"):
			b, _ := json.Marshal(map[string]any{
				"success": true,
				"data":    map[string]any{"count": 1},
			})
			return driver.CommandOutput{Stdout: string(b), ExitCode: 0}, nil
		case strings.Contains(joined, "get url"):
			b, _ := json.Marshal(map[string]any{
				"success": true,
				"data":    map[string]any{"url": "http://127.0.0.1:4173/checkout"},
			})
			return driver.CommandOutput{Stdout: string(b), ExitCode: 0}, nil
		case strings.Contains(joined, "get text"):
			b, _ := json.Marshal(map[string]any{
				"success": true,
				"data":    map[string]any{"text": "Total: $80.00"},
			})
			return driver.CommandOutput{Stdout: string(b), ExitCode: 0}, nil
		default:
			b, _ := json.Marshal(map[string]any{
				"success": true,
				"data":    map[string]any{"ok": true},
			})
			return driver.CommandOutput{Stdout: string(b), ExitCode: 0}, nil
		}
	}
}

func runRawAgentBrowserSequence(ctx context.Context, cmdRunner driver.CommandRunner, sessionID string) error {
	cmds := [][]string{
		{"--session", sessionID, "--json", "open", "http://127.0.0.1:4173/checkout"},
		{"--session", sessionID, "--json", "wait", "--url", "**/checkout"},
		{"--session", sessionID, "--json", "get", "url"},
		{"--session", sessionID, "--json", "fill", `[data-testid="email-input"]`, "qa@example.com"},
		{"--session", sessionID, "--json", "fill", `[data-testid="promo-input"]`, "SAVE20"},
		{"--session", sessionID, "--json", "click", `[data-testid="apply-btn"]`},
		{"--session", sessionID, "--json", "click", `[data-testid="submit-btn"]`},
		{"--session", sessionID, "--json", "get", "text", `[data-testid="cart-total"]`},
		{"--session", sessionID, "--json", "close"},
	}
	for _, args := range cmds {
		if _, err := cmdRunner(ctx, "agent-browser", args, nil); err != nil {
			return err
		}
	}
	return nil
}

func runAssayWrappedSequence(ctx context.Context, cmdRunner driver.CommandRunner, sp *spec.TestSpec) (RunResult, error) {
	drv := driver.NewBrowserDriver(driver.WithCommandRunner(cmdRunner))
	ver := verifier.NewHardVerifier(drv, verifier.HardOptions{
		PollTimeout:  500 * time.Millisecond,
		PollInterval: 5 * time.Millisecond,
	})
	r := NewDeterministicRunner(drv, ver, Options{
		SessionID:    "nfr001_sess",
		RetryBackoff: time.Millisecond,
	})
	return r.Execute(ctx, sp)
}

func medianDuration(durs []time.Duration) time.Duration {
	cp := make([]time.Duration, len(durs))
	copy(cp, durs)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	return cp[len(cp)/2]
}

// TestNFR001ReplayOverheadWithin30Percent verifies NFR-001: Assay deterministic replay
// wrapper overhead stays <= 30% above raw agent-browser CLI invocation with $0 LLM calls.
func TestNFR001ReplayOverheadWithin30Percent(t *testing.T) {
	const (
		perCallLatency = 8 * time.Millisecond
		warmup         = 2
		iterations     = 7
	)
	ctx := context.Background()
	sp := nfr001BenchmarkSpec()
	simRunner := makeSimulatedAgentBrowserRunner(perCallLatency)

	for i := 0; i < warmup; i++ {
		if err := runRawAgentBrowserSequence(ctx, simRunner, "warm_raw"); err != nil {
			t.Fatalf("warmup raw failed: %v", err)
		}
		res, err := runAssayWrappedSequence(ctx, simRunner, sp)
		if err != nil || !res.Passed || res.LLMCalls != 0 {
			t.Fatalf("warmup assay failed: res=%+v err=%v", res, err)
		}
	}

	rawTimes := make([]time.Duration, 0, iterations)
	assayTimes := make([]time.Duration, 0, iterations)

	for i := 0; i < iterations; i++ {
		t0 := time.Now()
		if err := runRawAgentBrowserSequence(ctx, simRunner, "bench_raw"); err != nil {
			t.Fatalf("raw run failed: %v", err)
		}
		rawTimes = append(rawTimes, time.Since(t0))

		t1 := time.Now()
		res, err := runAssayWrappedSequence(ctx, simRunner, sp)
		if err != nil {
			t.Fatalf("assay run failed: %v", err)
		}
		assayTimes = append(assayTimes, time.Since(t1))

		if !res.Passed || res.FinalState != StatePassRecord {
			t.Fatalf("expected PASS_RECORD, got %+v", res)
		}
		if res.LLMCalls != 0 || res.LLMCostUSD != 0 {
			t.Fatalf("expected $0 LLM on deterministic replay, got calls=%d cost=%.4f", res.LLMCalls, res.LLMCostUSD)
		}
	}

	rawMedian := medianDuration(rawTimes)
	assayMedian := medianDuration(assayTimes)
	overheadPct := (float64(assayMedian-rawMedian) / float64(rawMedian)) * 100.0
	t.Logf("NFR-001 replay benchmark: raw_median=%s assay_median=%s overhead=%.2f%% (limit <= 30.00%%)",
		rawMedian, assayMedian, overheadPct)

	if overheadPct > 30.0 {
		t.Fatalf("NFR-001 violation: Assay wrapper overhead %.2f%% exceeds 30%% budget (raw=%s, assay=%s)",
			overheadPct, rawMedian, assayMedian)
	}
}

func BenchmarkNFR001DeterministicReplayOverhead(b *testing.B) {
	ctx := context.Background()
	sp := nfr001BenchmarkSpec()
	simRunner := makeSimulatedAgentBrowserRunner(5 * time.Millisecond)

	var totalRaw time.Duration
	var totalAssay time.Duration

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		if err := runRawAgentBrowserSequence(ctx, simRunner, "bench_raw"); err != nil {
			b.Fatalf("raw run: %v", err)
		}
		totalRaw += time.Since(t0)

		t1 := time.Now()
		res, err := runAssayWrappedSequence(ctx, simRunner, sp)
		if err != nil || !res.Passed || res.LLMCalls != 0 {
			b.Fatalf("assay run failed: res=%+v err=%v", res, err)
		}
		totalAssay += time.Since(t1)
	}
	b.StopTimer()

	if b.N > 0 && totalRaw > 0 {
		rawAvgMS := float64(totalRaw.Microseconds()) / float64(b.N) / 1000.0
		assayAvgMS := float64(totalAssay.Microseconds()) / float64(b.N) / 1000.0
		overheadPct := (float64(totalAssay-totalRaw) / float64(totalRaw)) * 100.0
		b.ReportMetric(rawAvgMS, "raw_ms/op")
		b.ReportMetric(assayAvgMS, "assay_ms/op")
		b.ReportMetric(overheadPct, "overhead_%")
	}
}
