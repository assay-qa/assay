-- SRS-023 / BR-011 / UNV-02 Distributed Parallel Runner Scheduler & Multi-OS Worker Pool Schema

CREATE TABLE IF NOT EXISTS worker_nodes (
  worker_id TEXT PRIMARY KEY,
  tenant_id TEXT NOT NULL DEFAULT '',
  pool TEXT NOT NULL DEFAULT 'linux-web',
  os TEXT NOT NULL CHECK (os IN ('linux', 'darwin', 'windows')),
  drivers_json JSONB NOT NULL DEFAULT '["web"]'::jsonb,
  vcpus INTEGER NOT NULL DEFAULT 4 CHECK (vcpus > 0),
  memory_gb INTEGER NOT NULL DEFAULT 8 CHECK (memory_gb > 0),
  max_concurrency INTEGER NOT NULL DEFAULT 4 CHECK (max_concurrency > 0 AND max_concurrency <= 4),
  active_shards INTEGER NOT NULL DEFAULT 0 CHECK (active_shards >= 0),
  status TEXT NOT NULL DEFAULT 'ONLINE',
  last_heartbeat TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  registered_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_workers_os_status
  ON worker_nodes (os, status, last_heartbeat);

CREATE TABLE IF NOT EXISTS shard_jobs (
  job_id TEXT PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  batch_id TEXT NOT NULL,
  suite_id TEXT NOT NULL DEFAULT '',
  test_id TEXT NOT NULL,
  spec_path TEXT NOT NULL,
  driver TEXT NOT NULL DEFAULT 'web',
  target_os TEXT NOT NULL DEFAULT 'linux',
  estimated_duration_ms BIGINT NOT NULL DEFAULT 0,
  session_id TEXT NOT NULL DEFAULT '',
  storage_dir TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'QUEUED',
  assigned_worker TEXT NOT NULL DEFAULT '',
  attempt INTEGER NOT NULL DEFAULT 0,
  max_attempts INTEGER NOT NULL DEFAULT 3,
  lease_token TEXT NOT NULL DEFAULT '',
  leased_at TIMESTAMPTZ,
  last_heartbeat TIMESTAMPTZ,
  completed_at TIMESTAMPTZ,
  result_json JSONB
);

CREATE INDEX IF NOT EXISTS idx_shards_tenant_queue
  ON shard_jobs (tenant_id, status, target_os, driver, estimated_duration_ms DESC);

CREATE INDEX IF NOT EXISTS idx_shards_leased_heartbeat
  ON shard_jobs (status, last_heartbeat);

CREATE INDEX IF NOT EXISTS idx_shards_tenant_batch
  ON shard_jobs (tenant_id, batch_id);
