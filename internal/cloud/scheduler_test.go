package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDistributed10SpecSuiteSpeedupAtLeast3_2x(t *testing.T) {
	durationsMS := []int64{120, 120, 100, 100, 90, 90, 80, 80, 60, 60} // 900ms sequential sum; 4 workers LPT = 240ms => ~3.7x
	var seqTotal time.Duration
	for _, d := range durationsMS {
		seqTotal += time.Duration(d) * time.Millisecond
	}

	store := NewMemoryStore(0)
	sched := NewScheduler(store, SchedulerConfig{
		SessionRoot: t.TempDir(),
	})

	specs := make([]ShardSpecInput, len(durationsMS))
	for i, d := range durationsMS {
		specs[i] = ShardSpecInput{
			TestID:              fmt.Sprintf("tst_speed_%02d", i+1),
			SpecPath:            fmt.Sprintf("tests/spec_%02d.assay.json", i+1),
			Driver:              "web",
			TargetOS:            "linux",
			EstimatedDurationMS: d,
		}
	}
	batch, err := sched.EnqueueBatch("tenant-speed", EnqueueBatchRequest{
		BatchID: "batch_speed_10",
		Specs:   specs,
	})
	if err != nil || batch.Total != 10 {
		t.Fatalf("EnqueueBatch: batch=%+v err=%v", batch, err)
	}

	baseSessionDir := t.TempDir()
	pools := make([]*WorkerPool, 0, 4)
	for w := 1; w <= 4; w++ {
		wp, wErr := NewWorkerPool(sched, WorkerPoolConfig{
			Registration: WorkerRegistrationRequest{
				WorkerID:       fmt.Sprintf("linux-pod-%d", w),
				OS:             "linux",
				Drivers:        []string{"web"},
				VCPUs:          4,
				MemoryGB:       8,
				MaxConcurrency: 1, // 4 separate parallel workers -> total concurrency 4
			},
			SessionBaseDir: baseSessionDir,
			PollInterval:   2 * time.Millisecond,
			Executor: func(ctx context.Context, shard ShardJob, _ IsolatedSession) (RunRecord, error) {
				timer := time.NewTimer(time.Duration(shard.EstimatedDurationMS) * time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return RunRecord{}, ctx.Err()
				case <-timer.C:
				}
				return RunRecord{
					RunID:      "run_" + shard.JobID,
					TestID:     shard.TestID,
					FinalState: "PASS_RECORD",
					Passed:     true,
					DurationMS: shard.EstimatedDurationMS,
				}, nil
			},
		})
		if wErr != nil {
			t.Fatalf("NewWorkerPool %d: %v", w, wErr)
		}
		pools = append(pools, wp)
	}

	start := time.Now()
	var wg sync.WaitGroup
	for _, wp := range pools {
		pool := wp
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rErr := pool.RunUntilIdle(context.Background()); rErr != nil {
				t.Errorf("RunUntilIdle: %v", rErr)
			}
		}()
	}
	wg.Wait()
	parallelDur := time.Since(start)

	speedup := float64(seqTotal) / float64(parallelDur)
	t.Logf("BR-011 distributed 10-spec speedup: sequential=%s parallel(4w)=%s speedup=%.2fx (target >= 3.20x)",
		seqTotal, parallelDur, speedup)
	if speedup < 3.2 {
		t.Fatalf("expected >= 3.20x wall-clock speedup, got %.2fx (seq=%s parallel=%s)", speedup, seqTotal, parallelDur)
	}

	finalBatch, err := sched.GetBatchStatus("tenant-speed", "batch_speed_10")
	if err != nil || !finalBatch.Done || finalBatch.Completed != 10 || finalBatch.Failed != 0 {
		t.Fatalf("expected all 10 shards completed, got %+v err=%v", finalBatch, err)
	}
	runs, _ := store.ListRuns(context.Background(), "tenant-speed", "", 20)
	if len(runs) != 10 {
		t.Fatalf("expected 10 recorded runs, got %d", len(runs))
	}
}

func TestWorkerCrashReassignsWithin30sWithoutDuplicates(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curTime := now
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	store := NewMemoryStore(0)
	sched := NewScheduler(store, SchedulerConfig{
		HeartbeatTimeout: 30 * time.Second,
		SessionRoot:      t.TempDir(),
		NowFn:            getNow,
	})

	_, _ = sched.RegisterWorker(WorkerRegistrationRequest{WorkerID: "pod-crash", OS: "linux", Drivers: []string{"web"}})
	_, _ = sched.RegisterWorker(WorkerRegistrationRequest{WorkerID: "pod-healthy", OS: "linux", Drivers: []string{"web"}})

	_, err := sched.EnqueueBatch("tenant-resilience", EnqueueBatchRequest{
		BatchID: "batch_crash",
		Specs: []ShardSpecInput{
			{TestID: "tst_a", SpecPath: "tests/a.assay.json", Driver: "web", TargetOS: "linux"},
			{TestID: "tst_b", SpecPath: "tests/b.assay.json", Driver: "web", TargetOS: "linux"},
		},
	})
	if err != nil {
		t.Fatalf("EnqueueBatch: %v", err)
	}

	// Pod-crash claims both shards and crashes without finishing them.
	crashedLeases, err := sched.ClaimShards("pod-crash", 2)
	if err != nil || len(crashedLeases) != 2 {
		t.Fatalf("expected 2 leased shards on pod-crash, got %d err=%v", len(crashedLeases), err)
	}

	// Advance clock by 20s: pod-healthy still heartbeats, pod-crash is silent; still within 30s timeout -> 0 reassigned.
	advance(20 * time.Second)
	if _, hbErr := sched.Heartbeat("pod-healthy", nil); hbErr != nil {
		t.Fatalf("healthy heartbeat: %v", hbErr)
	}
	if rep20 := sched.ReapStaleWorkers(getNow()); len(rep20.ReassignedJobs) != 0 {
		t.Fatalf("expected 0 reassigned before 30s timeout, got %+v", rep20)
	}

	// Advance 11 more seconds (31s elapsed for pod-crash, 11s for pod-healthy): pod-crash marked STALE, both shards requeued cleanly!
	advance(11 * time.Second)
	rep31 := sched.ReapStaleWorkers(getNow())
	if len(rep31.ReassignedJobs) != 2 || len(rep31.StaleWorkers) != 1 || rep31.StaleWorkers[0] != "pod-crash" {
		t.Fatalf("expected 2 reassigned jobs and stale pod-crash at 31s, got %+v", rep31)
	}

	// Healthy pod claims and finishes both reassigned shards (attempt == 2).
	healthyLeases, err := sched.ClaimShards("pod-healthy", 2)
	if err != nil || len(healthyLeases) != 2 {
		t.Fatalf("expected pod-healthy to claim 2 reassigned shards, got %d err=%v", len(healthyLeases), err)
	}
	for _, sh := range healthyLeases {
		if sh.Attempt != 2 {
			t.Fatalf("expected attempt=2 after reassignment, got %d", sh.Attempt)
		}
		if _, err := sched.CompleteShard(context.Background(), CompleteShardRequest{
			JobID:      sh.JobID,
			WorkerID:   "pod-healthy",
			LeaseToken: sh.LeaseToken,
			Run:        RunRecord{TestID: sh.TestID, FinalState: "PASS_RECORD", Passed: true},
		}); err != nil {
			t.Fatalf("healthy CompleteShard failed: %v", err)
		}
	}

	// Zombie pod-crash wakes up with its old LeaseToken -> MUST be rejected with 409 ASY-CLOUD-STALE_LEASE!
	for _, oldShard := range crashedLeases {
		_, lateErr := sched.CompleteShard(context.Background(), CompleteShardRequest{
			JobID:      oldShard.JobID,
			WorkerID:   "pod-crash",
			LeaseToken: oldShard.LeaseToken,
			Run:        RunRecord{TestID: oldShard.TestID, FinalState: "FAIL_RECORD", Passed: false},
		})
		var ce *CloudError
		if !errors.As(lateErr, &ce) || ce.Code != ErrCodeStaleLease || ce.HTTPStatus != http.StatusConflict {
			t.Fatalf("expected 409 ASY-CLOUD-STALE_LEASE for zombie worker, got %v", lateErr)
		}
	}

	runs, _ := store.ListRuns(context.Background(), "tenant-resilience", "", 10)
	if len(runs) != 2 || !runs[0].Passed || !runs[1].Passed {
		t.Fatalf("expected exactly 2 clean passing runs with zero zombie corruption, got %+v", runs)
	}
}

func TestUNV02NodeDensityCapMultiOSRoutingAndNFR004Isolation(t *testing.T) {
	store := NewMemoryStore(0)
	sched := NewScheduler(store, SchedulerConfig{SessionRoot: t.TempDir()})

	// Requesting concurrency=10 on a 4-vCPU/8 GB node MUST clamp to 4 (UNV-02).
	linuxNode, err := sched.RegisterWorker(WorkerRegistrationRequest{
		WorkerID:       "linux-pod-capped",
		OS:             "linux",
		Drivers:        []string{"web"},
		VCPUs:          4,
		MemoryGB:       8,
		MaxConcurrency: 10,
	})
	if err != nil || linuxNode.MaxConcurrency != 4 {
		t.Fatalf("expected UNV-02 cap MaxConcurrency=4, got %+v err=%v", linuxNode, err)
	}
	macNode, err := sched.RegisterWorker(WorkerRegistrationRequest{
		WorkerID:       "mac-desktop-1",
		OS:             "darwin",
		Drivers:        []string{"desktop", "hybrid-electron"},
		VCPUs:          4,
		MemoryGB:       8,
		MaxConcurrency: 2,
	})
	if err != nil || macNode.OS != "darwin" {
		t.Fatalf("register mac node: %v", err)
	}
	winNode, err := sched.RegisterWorker(WorkerRegistrationRequest{
		WorkerID:       "win-desktop-1",
		OS:             "windows",
		Drivers:        []string{"desktop"},
		VCPUs:          4,
		MemoryGB:       8,
		MaxConcurrency: 2,
	})
	if err != nil || winNode.OS != "windows" {
		t.Fatalf("register win node: %v", err)
	}

	// Enqueue 5 web + 1 darwin desktop + 1 windows desktop shard.
	specs := []ShardSpecInput{
		{TestID: "web_1", SpecPath: "tests/w1.assay.json", Driver: "web", TargetOS: "linux"},
		{TestID: "web_2", SpecPath: "tests/w2.assay.json", Driver: "web", TargetOS: "linux"},
		{TestID: "web_3", SpecPath: "tests/w3.assay.json", Driver: "web", TargetOS: "linux"},
		{TestID: "web_4", SpecPath: "tests/w4.assay.json", Driver: "web", TargetOS: "linux"},
		{TestID: "web_5", SpecPath: "tests/w5.assay.json", Driver: "web", TargetOS: "linux"},
		{TestID: "mac_1", SpecPath: "tests/mac.assay.json", Driver: "desktop", TargetOS: "darwin"},
		{TestID: "win_1", SpecPath: "tests/win.assay.json", Driver: "desktop", TargetOS: "windows"},
	}
	if _, err := sched.EnqueueBatch("tenant-os", EnqueueBatchRequest{BatchID: "multi_os", Specs: specs}); err != nil {
		t.Fatalf("EnqueueBatch: %v", err)
	}

	// Linux worker asks for 10 shards -> gets AT MOST 4 (UNV-02) and zero desktop shards.
	claimedLinux, err := sched.ClaimShards("linux-pod-capped", 10)
	if err != nil || len(claimedLinux) != 4 {
		t.Fatalf("expected 4 clamped shards on linux worker, got %d err=%v", len(claimedLinux), err)
	}
	seenSessions := map[string]bool{}
	seenStorage := map[string]bool{}
	for _, sh := range claimedLinux {
		if sh.TargetOS != "linux" {
			t.Fatalf("linux worker received non-linux shard %+v", sh)
		}
		if seenSessions[sh.SessionID] || seenStorage[sh.StorageDir] {
			t.Fatalf("NFR-004 violation: duplicate SessionID or StorageDir %+v", sh)
		}
		seenSessions[sh.SessionID] = true
		seenStorage[sh.StorageDir] = true
	}

	// Verify Mac & Windows shards route exclusively to matching OS workers.
	claimedMac, _ := sched.ClaimShards("mac-desktop-1", 4)
	claimedWin, _ := sched.ClaimShards("win-desktop-1", 4)
	if len(claimedMac) != 1 || claimedMac[0].TestID != "mac_1" {
		t.Fatalf("expected mac-desktop-1 to claim mac_1, got %+v", claimedMac)
	}
	if len(claimedWin) != 1 || claimedWin[0].TestID != "win_1" {
		t.Fatalf("expected win-desktop-1 to claim win_1, got %+v", claimedWin)
	}

	// Verify WorkerPool creates isolated session files per shard and cleans them up completely (NFR-004).
	sessRoot := t.TempDir()
	wp, err := NewWorkerPool(sched, WorkerPoolConfig{
		Registration: WorkerRegistrationRequest{WorkerID: "linux-helper", OS: "linux", Drivers: []string{"web"}, MaxConcurrency: 2},
		SessionBaseDir: sessRoot,
		Executor: func(_ context.Context, shard ShardJob, sess IsolatedSession) (RunRecord, error) {
			if _, statErr := os.Stat(sess.CookieStorePath); !os.IsNotExist(statErr) {
				return RunRecord{}, fmt.Errorf("cookie file leaked before shard start: %s", sess.CookieStorePath)
			}
			_ = os.WriteFile(sess.CookieStorePath, []byte("secret-session="+shard.SessionID), 0o600)
			return RunRecord{TestID: shard.TestID, FinalState: "PASS_RECORD", Passed: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewWorkerPool: %v", err)
	}
	if err := wp.RunUntilIdle(context.Background()); err != nil {
		t.Fatalf("RunUntilIdle: %v", err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(sessRoot, "*"))
	if len(leftovers) != 0 {
		t.Fatalf("expected NFR-004 cleanup of temp session dirs, leftovers=%v", leftovers)
	}
}

func TestSchedulerHTTPAPIAndMeteredConcurrency(t *testing.T) {
	migrationSQL, err := MigrationSQL("002_distributed_scheduler.sql")
	if err != nil || !strings.Contains(migrationSQL, "worker_nodes") || !strings.Contains(migrationSQL, "shard_jobs") {
		t.Fatalf("unexpected 002 migration SQL: %v", err)
	}

	store := NewMemoryStore(0)
	sched := NewScheduler(store, SchedulerConfig{SessionRoot: t.TempDir()})
	sched.SetTenantConcurrencyLimit("tenant-metered", 1)

	srv, err := NewServer(ServerConfig{
		Store:     store,
		Scheduler: sched,
		TenantTokens: map[string]TenantIdentity{
			"tok-metered": {TenantID: "tenant-metered", Role: "lead", Actor: "ci"},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	regRec := doCloudReq(t, h, "tok-metered", http.MethodPost, "/api/v1/workers/register", WorkerRegistrationRequest{
		WorkerID:       "pod-http-1",
		OS:             "linux",
		Drivers:        []string{"web"},
		MaxConcurrency: 4,
	})
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register worker expected 201, got %d: %s", regRec.Code, regRec.Body.String())
	}

	enqRec := doCloudReq(t, h, "tok-metered", http.MethodPost, "/api/v1/shards/enqueue", EnqueueBatchRequest{
		BatchID: "http_batch",
		Specs: []ShardSpecInput{
			{TestID: "s1", SpecPath: "tests/s1.assay.json"},
			{TestID: "s2", SpecPath: "tests/s2.assay.json"},
		},
	})
	if enqRec.Code != http.StatusCreated {
		t.Fatalf("enqueue expected 201, got %d: %s", enqRec.Code, enqRec.Body.String())
	}

	// Metered tenant concurrency limit = 1 -> ClaimShards(4) only leases 1 shard!
	claimRec := doCloudReq(t, h, "tok-metered", http.MethodPost, "/api/v1/shards/claim", ClaimRequest{
		WorkerID: "pod-http-1",
		MaxCount: 4,
	})
	var claimOut struct {
		Shards []ShardJob `json:"shards"`
	}
	_ = json.Unmarshal(claimRec.Body.Bytes(), &claimOut)
	if len(claimOut.Shards) != 1 {
		t.Fatalf("expected metered tenant cap of 1 shard, got %d (%s)", len(claimOut.Shards), claimRec.Body.String())
	}

	// Complete first shard, then second shard becomes claimable.
	compRec := doCloudReq(t, h, "tok-metered", http.MethodPost, "/api/v1/shards/"+claimOut.Shards[0].JobID+"/complete", CompleteShardRequest{
		WorkerID:   "pod-http-1",
		LeaseToken: claimOut.Shards[0].LeaseToken,
		Run:        RunRecord{FinalState: "PASS_RECORD", Passed: true},
	})
	if compRec.Code != http.StatusOK {
		t.Fatalf("complete shard expected 200, got %d: %s", compRec.Code, compRec.Body.String())
	}
	batchRec := doCloudReq(t, h, "tok-metered", http.MethodGet, "/api/v1/shards/batches/http_batch", nil)
	if !strings.Contains(batchRec.Body.String(), `"completed":1`) {
		t.Fatalf("expected completed=1 in batch status: %s", batchRec.Body.String())
	}
}
