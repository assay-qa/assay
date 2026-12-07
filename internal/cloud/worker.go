package cloud

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// IsolatedSession holds per-shard filesystem and cookie/storage paths (NFR-004)
// destroyed immediately after shard completion so zero state leaks between runs.
type IsolatedSession struct {
	SessionID       string
	WorkDir         string
	CookieStorePath string
	StoragePath     string
}

// ShardExecutorFunc executes one leased ShardJob inside an isolated session.
type ShardExecutorFunc func(ctx context.Context, shard ShardJob, sess IsolatedSession) (RunRecord, error)

// WorkerPoolConfig configures an autonomous multi-OS worker node polling Scheduler.
type WorkerPoolConfig struct {
	Registration      WorkerRegistrationRequest
	SessionBaseDir    string
	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	Executor          ShardExecutorFunc
}

// WorkerPool executes shards concurrently up to its UNV-02 density cap inside NFR-004 isolated sessions.
type WorkerPool struct {
	scheduler *Scheduler
	cfg       WorkerPoolConfig
	node      WorkerNode
}

// NewWorkerPool registers a worker on scheduler with UNV-02 session density clamping.
func NewWorkerPool(scheduler *Scheduler, cfg WorkerPoolConfig) (*WorkerPool, error) {
	if scheduler == nil {
		return nil, fmt.Errorf("scheduler cannot be nil")
	}
	if cfg.Executor == nil {
		return nil, fmt.Errorf("shard executor cannot be nil")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Millisecond
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 5 * time.Second
	}
	if strings.TrimSpace(cfg.SessionBaseDir) == "" {
		cfg.SessionBaseDir = os.TempDir()
	}
	node, err := scheduler.RegisterWorker(cfg.Registration)
	if err != nil {
		return nil, err
	}
	return &WorkerPool{
		scheduler: scheduler,
		cfg:       cfg,
		node:      node,
	}, nil
}

// Node returns the registered WorkerNode metadata (including clamped MaxConcurrency).
func (p *WorkerPool) Node() WorkerNode {
	return cloneWorker(p.node)
}

// RunUntilIdle processes queued compatible shards across MaxConcurrency slots until ctx cancels or queue empties.
func (p *WorkerPool) RunUntilIdle(ctx context.Context) error {
	var wg sync.WaitGroup
	sem := make(chan struct{}, p.node.MaxConcurrency)
	var firstErr error
	var errMu sync.Mutex

	for {
		if ctx.Err() != nil {
			break
		}
		slots := p.node.MaxConcurrency - len(sem)
		if slots <= 0 {
			select {
			case <-ctx.Done():
			case <-time.After(p.cfg.PollInterval):
			}
			continue
		}

		shards, err := p.scheduler.ClaimShards(p.node.WorkerID, slots)
		if err != nil {
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			errMu.Unlock()
			break
		}
		if len(shards) == 0 {
			if len(sem) == 0 {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(p.cfg.PollInterval):
			}
			continue
		}

		for _, sh := range shards {
			shard := sh
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer func() {
					<-sem
					wg.Done()
				}()
				if rErr := p.executeOne(ctx, shard); rErr != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = rErr
					}
					errMu.Unlock()
				}
			}()
		}
	}

	wg.Wait()
	return firstErr
}

func (p *WorkerPool) executeOne(ctx context.Context, shard ShardJob) error {
	sessDir := filepath.Join(p.cfg.SessionBaseDir, "assay-shard-"+sanitizeSegment(shard.SessionID))
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		return err
	}
	defer func() {
		_ = os.RemoveAll(sessDir)
	}()

	sess := IsolatedSession{
		SessionID:       shard.SessionID,
		WorkDir:         sessDir,
		CookieStorePath: filepath.Join(sessDir, "cookies.json"),
		StoragePath:     filepath.Join(sessDir, "storage.json"),
	}

	hbDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(p.cfg.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-hbDone:
				return
			case <-ticker.C:
				_, _ = p.scheduler.Heartbeat(p.node.WorkerID, []string{shard.LeaseToken})
			}
		}
	}()

	runRec, execErr := p.cfg.Executor(ctx, shard, sess)
	close(hbDone)

	if execErr != nil && runRec.ErrorCode == "" {
		runRec.Passed = false
		runRec.FinalState = "FAIL_RECORD"
		runRec.ErrorCode = "ASY-DRV-INFRA"
	}
	_, compErr := p.scheduler.CompleteShard(ctx, CompleteShardRequest{
		JobID:      shard.JobID,
		WorkerID:   p.node.WorkerID,
		LeaseToken: shard.LeaseToken,
		Run:        runRec,
	})
	return compErr
}
