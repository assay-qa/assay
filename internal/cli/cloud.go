package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/assay-qa/assay/internal/cloud"
)

func runCloud(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	if len(args) == 0 {
		printCloudUsage(stdout)
		return ExitOK
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "-h", "--help":
		printCloudUsage(stdout)
		return ExitOK
	case "serve":
		return runCloudServe(rest, stdout, stderr)
	case "migrate":
		return runCloudMigrate(rest, stdout, stderr)
	case "upload-evidence":
		return runCloudUploadEvidence(rest, stdout, stderr, deps)
	case "purge-expired":
		return runCloudPurgeExpired(rest, stdout, stderr, deps)
	case "enqueue":
		return runCloudEnqueue(rest, stdout, stderr, deps)
	case "workers":
		return runCloudWorkers(rest, stdout, stderr, deps)
	default:
		fmt.Fprintf(stderr, "cloud: unknown subcommand %q\n\n", sub)
		printCloudUsage(stderr)
		return ExitConfigOrInfra
	}
}

func printCloudUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: assay cloud <subcommand> [flags]

Subcommands:
  serve            Start the multi-tenant Team Cloud Control Plane HTTP server
  migrate          Apply or print PostgreSQL SRS §5 Control Plane schema migrations
  upload-evidence  Upload a verified Evidence Bundle (redactionVerified=true) to hosted storage
  purge-expired    Trigger 90-day hosted Evidence Bundle expiry cleanup
  enqueue          Enqueue test specs into the distributed multi-OS shard queue
  workers          List registered Linux web and macOS/Windows desktop pool workers
`)
}

func runCloudServe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cloud serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "127.0.0.1:8080", "HTTP listen address for Control Plane")
	dsn := fs.String("database-url", strings.TrimSpace(os.Getenv("ASSAY_DATABASE_URL")), "Optional PostgreSQL DSN (uses in-memory multi-tenant store when omitted)")
	storageProvider := fs.String("storage-provider", cloud.StorageProviderLocal, "Hosted artifact storage provider (local|s3|gcs)")
	bucket := fs.String("bucket", "assay-evidence", "Object storage bucket name")
	region := fs.String("region", "us-east-1", "Object storage region (for S3)")
	endpoint := fs.String("storage-endpoint", "", "Optional S3/GCS endpoint override")
	localRoot := fs.String("local-storage-dir", filepath.Join(".assay", "cloud-objects"), "Root directory when storage-provider=local")
	retentionDays := fs.Int("retention-days", cloud.DefaultHostedRetentionDays, "Hosted Evidence Bundle retention window in days (default 90)")
	var tokenPairs stringSliceFlag
	fs.Var(&tokenPairs, "tenant-token", "Bearer token mapping formatted as token=tenantId[:role[:actor]] (repeatable)")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}

	tokens := map[string]cloud.TenantIdentity{}
	for _, raw := range tokenPairs {
		tok, ident, err := parseTenantTokenSpec(raw)
		if err != nil {
			fmt.Fprintf(stderr, "cloud serve: %v\n", err)
			return ExitConfigOrInfra
		}
		tokens[tok] = ident
	}
	if len(tokens) == 0 {
		if envTok := strings.TrimSpace(os.Getenv("ASSAY_CLOUD_TOKEN")); envTok != "" {
			tokens[envTok] = cloud.TenantIdentity{TenantID: "default", Role: "lead", Actor: "env-token"}
		} else {
			fmt.Fprintln(stderr, "cloud serve: at least one --tenant-token or ASSAY_CLOUD_TOKEN is required")
			return ExitConfigOrInfra
		}
	}

	var store cloud.Store
	if strings.TrimSpace(*dsn) != "" {
		pgStore, err := cloud.NewPostgresStore(strings.TrimSpace(*dsn), 0)
		if err != nil {
			fmt.Fprintf(stderr, "cloud serve: %v\n", err)
			return ExitConfigOrInfra
		}
		if _, mErr := pgStore.ApplyMigrations(context.Background()); mErr != nil {
			fmt.Fprintf(stderr, "cloud serve: apply migrations: %v\n", mErr)
			return ExitConfigOrInfra
		}
		store = pgStore
	} else {
		store = cloud.NewMemoryStore(0)
	}

	srv, err := cloud.NewServer(cloud.ServerConfig{
		Store:        store,
		TenantTokens: tokens,
		StorageConfig: cloud.ObjectStorageConfig{
			Provider:        strings.TrimSpace(*storageProvider),
			Bucket:          strings.TrimSpace(*bucket),
			Region:          strings.TrimSpace(*region),
			Endpoint:        strings.TrimSpace(*endpoint),
			AccessKeyID:     strings.TrimSpace(os.Getenv("ASSAY_STORAGE_ACCESS_KEY")),
			SecretAccessKey: strings.TrimSpace(os.Getenv("ASSAY_STORAGE_SECRET_KEY")),
			RetentionDays:   *retentionDays,
			LocalRoot:       strings.TrimSpace(*localRoot),
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "cloud serve: %v\n", err)
		return ExitConfigOrInfra
	}

	httpSrv := &http.Server{
		Addr:              strings.TrimSpace(*addr),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	fmt.Fprintf(stdout, "Assay Team Cloud Control Plane listening on %s (provider=%s, retention=%dd)\n", httpSrv.Addr, *storageProvider, *retentionDays)
	errCh := make(chan error, 1)
	go func() {
		if lErr := httpSrv.ListenAndServe(); lErr != nil && !errors.Is(lErr, http.ErrServerClosed) {
			errCh <- lErr
		}
		close(errCh)
	}()

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case lErr := <-errCh:
		if lErr != nil {
			fmt.Fprintf(stderr, "cloud serve: %v\n", lErr)
			return ExitConfigOrInfra
		}
	case <-sigCtx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}
	return ExitOK
}

func runCloudMigrate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cloud migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dsn := fs.String("database-url", strings.TrimSpace(os.Getenv("ASSAY_DATABASE_URL")), "PostgreSQL connection DSN")
	printSQL := fs.Bool("print-sql", false, "Print embedded PostgreSQL schema SQL to stdout without connecting")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}

	if *printSQL {
		files, err := cloud.MigrationFiles()
		if err != nil {
			fmt.Fprintf(stderr, "cloud migrate: %v\n", err)
			return ExitConfigOrInfra
		}
		for _, f := range files {
			sqlBody, rErr := cloud.MigrationSQL(f)
			if rErr != nil {
				fmt.Fprintf(stderr, "cloud migrate: %v\n", rErr)
				return ExitConfigOrInfra
			}
			fmt.Fprintf(stdout, "-- %s\n%s\n", f, sqlBody)
		}
		return ExitOK
	}

	if strings.TrimSpace(*dsn) == "" {
		fmt.Fprintln(stderr, "cloud migrate: --database-url (or ASSAY_DATABASE_URL) is required unless --print-sql is set")
		return ExitConfigOrInfra
	}
	store, err := cloud.NewPostgresStore(*dsn, 0)
	if err != nil {
		fmt.Fprintf(stderr, "cloud migrate: %v\n", err)
		return ExitConfigOrInfra
	}
	applied, err := store.ApplyMigrations(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "cloud migrate: %v\n", err)
		return ExitConfigOrInfra
	}
	if *jsonOut {
		return writeJSON(stdout, map[string]any{"appliedMigrations": applied})
	}
	fmt.Fprintf(stdout, "Applied %d PostgreSQL migration(s): %s\n", len(applied), strings.Join(applied, ", "))
	return ExitOK
}

func runCloudUploadEvidence(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("cloud upload-evidence", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverURL := fs.String("server", strings.TrimSpace(os.Getenv("ASSAY_CLOUD_URL")), "Team Cloud Control Plane base URL")
	token := fs.String("token", strings.TrimSpace(os.Getenv("ASSAY_CLOUD_TOKEN")), "Bearer tenant token")
	bundleDir := fs.String("bundle", "", "Path to local Evidence Bundle directory")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if strings.TrimSpace(*bundleDir) == "" || strings.TrimSpace(*serverURL) == "" {
		fmt.Fprintln(stderr, "Usage: assay cloud upload-evidence --server <url> --token <token> --bundle <dir> [--json]")
		return ExitConfigOrInfra
	}

	rec, err := cloud.UploadEvidenceBundle(context.Background(), *serverURL, *token, *bundleDir, deps.CloudHTTPClient)
	if err != nil {
		fmt.Fprintf(stderr, "cloud upload-evidence: %v\n", err)
		return ExitConfigOrInfra
	}
	if *jsonOut {
		return writeJSON(stdout, rec)
	}
	fmt.Fprintf(stdout, "UPLOADED evidence=%s status=%s prefix=%s expiresAt=%s\n",
		rec.EvidenceID, rec.Status, rec.ObjectPrefix, rec.ExpiresAt.Format(time.RFC3339))
	return ExitOK
}

func runCloudPurgeExpired(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("cloud purge-expired", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverURL := fs.String("server", strings.TrimSpace(os.Getenv("ASSAY_CLOUD_URL")), "Team Cloud Control Plane base URL")
	token := fs.String("token", strings.TrimSpace(os.Getenv("ASSAY_CLOUD_TOKEN")), "Bearer tenant token")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if strings.TrimSpace(*serverURL) == "" {
		fmt.Fprintln(stderr, "Usage: assay cloud purge-expired --server <url> --token <token> [--json]")
		return ExitConfigOrInfra
	}

	client := deps.CloudHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	endpoint := strings.TrimRight(strings.TrimSpace(*serverURL), "/") + "/api/v1/evidence/purge-expired"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		fmt.Fprintf(stderr, "cloud purge-expired: %v\n", err)
		return ExitConfigOrInfra
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(*token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(*token))
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "cloud purge-expired: %v\n", err)
		return ExitConfigOrInfra
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(stderr, "cloud purge-expired: HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(raw)))
		return ExitConfigOrInfra
	}
	var rep cloud.RetentionPurgeReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		fmt.Fprintf(stderr, "cloud purge-expired: parse response: %v\n", err)
		return ExitConfigOrInfra
	}
	if *jsonOut {
		return writeJSON(stdout, rep)
	}
	fmt.Fprintf(stdout, "PURGED %d expired evidence bundle(s)\n", rep.PurgedCount)
	return ExitOK
}

func runCloudEnqueue(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("cloud enqueue", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverURL := fs.String("server", strings.TrimSpace(os.Getenv("ASSAY_CLOUD_URL")), "Team Cloud Control Plane base URL")
	token := fs.String("token", strings.TrimSpace(os.Getenv("ASSAY_CLOUD_TOKEN")), "Bearer tenant token")
	suiteID := fs.String("suite", "", "Suite ID for enqueued shards")
	batchID := fs.String("batch-id", "", "Optional batch ID override")
	driverKind := fs.String("driver", "web", "Target spec driver (web|desktop|hybrid-electron)")
	targetOS := fs.String("os", "", "Target worker OS (linux|darwin|windows)")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	specPaths := fs.Args()
	if strings.TrimSpace(*serverURL) == "" || len(specPaths) == 0 {
		fmt.Fprintln(stderr, "Usage: assay cloud enqueue --server <url> --token <token> [--suite <id>] [--driver web|desktop] [--os linux|darwin|windows] [--json] <spec...>")
		return ExitConfigOrInfra
	}

	shards := make([]cloud.ShardSpecInput, 0, len(specPaths))
	for _, p := range specPaths {
		clean := strings.TrimSpace(p)
		if clean == "" {
			continue
		}
		base := strings.TrimSuffix(filepath.Base(clean), ".assay.json")
		shards = append(shards, cloud.ShardSpecInput{
			TestID:   base,
			SpecPath: clean,
			Driver:   strings.TrimSpace(*driverKind),
			TargetOS: strings.TrimSpace(*targetOS),
		})
	}
	reqBody, _ := json.Marshal(cloud.EnqueueBatchRequest{
		BatchID: strings.TrimSpace(*batchID),
		SuiteID: strings.TrimSpace(*suiteID),
		Specs:   shards,
	})
	client := deps.CloudHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	endpoint := strings.TrimRight(strings.TrimSpace(*serverURL), "/") + "/api/v1/shards/enqueue"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		fmt.Fprintf(stderr, "cloud enqueue: %v\n", err)
		return ExitConfigOrInfra
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(*token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(*token))
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "cloud enqueue: %v\n", err)
		return ExitConfigOrInfra
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(stderr, "cloud enqueue: HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(raw)))
		return ExitConfigOrInfra
	}
	var st cloud.BatchStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		fmt.Fprintf(stderr, "cloud enqueue: decode response: %v\n", err)
		return ExitConfigOrInfra
	}
	if *jsonOut {
		return writeJSON(stdout, st)
	}
	fmt.Fprintf(stdout, "ENQUEUED batch=%s shards=%d queued=%d\n", st.BatchID, st.Total, st.Queued)
	return ExitOK
}

func runCloudWorkers(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("cloud workers", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverURL := fs.String("server", strings.TrimSpace(os.Getenv("ASSAY_CLOUD_URL")), "Team Cloud Control Plane base URL")
	token := fs.String("token", strings.TrimSpace(os.Getenv("ASSAY_CLOUD_TOKEN")), "Bearer tenant token")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if strings.TrimSpace(*serverURL) == "" {
		fmt.Fprintln(stderr, "Usage: assay cloud workers --server <url> --token <token> [--json]")
		return ExitConfigOrInfra
	}
	client := deps.CloudHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	endpoint := strings.TrimRight(strings.TrimSpace(*serverURL), "/") + "/api/v1/workers"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint, nil)
	if err != nil {
		fmt.Fprintf(stderr, "cloud workers: %v\n", err)
		return ExitConfigOrInfra
	}
	if strings.TrimSpace(*token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(*token))
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "cloud workers: %v\n", err)
		return ExitConfigOrInfra
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(stderr, "cloud workers: HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(raw)))
		return ExitConfigOrInfra
	}
	var out struct {
		Workers []cloud.WorkerNode `json:"workers"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		fmt.Fprintf(stderr, "cloud workers: decode response: %v\n", err)
		return ExitConfigOrInfra
	}
	if *jsonOut {
		return writeJSON(stdout, out)
	}
	for _, w := range out.Workers {
		fmt.Fprintf(stdout, "%-18s os=%-8s status=%-8s active=%d/%d drivers=%s\n",
			w.WorkerID, w.OS, w.Status, w.ActiveShards, w.MaxConcurrency, strings.Join(w.Drivers, ","))
	}
	return ExitOK
}

func parseTenantTokenSpec(spec string) (string, cloud.TenantIdentity, error) {
	eq := strings.IndexByte(spec, '=')
	if eq <= 0 || eq == len(spec)-1 {
		return "", cloud.TenantIdentity{}, fmt.Errorf("invalid --tenant-token %q (expected token=tenantId[:role[:actor]])", spec)
	}
	tok := strings.TrimSpace(spec[:eq])
	rest := strings.TrimSpace(spec[eq+1:])
	parts := strings.Split(rest, ":")
	tenantID := strings.TrimSpace(parts[0])
	if tok == "" || tenantID == "" {
		return "", cloud.TenantIdentity{}, fmt.Errorf("invalid --tenant-token %q: token and tenantId must be non-empty", spec)
	}
	role := "lead"
	if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
		role = strings.TrimSpace(parts[1])
	}
	actor := "ci-runner"
	if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
		actor = strings.TrimSpace(parts[2])
	}
	return tok, cloud.TenantIdentity{TenantID: tenantID, Role: role, Actor: actor}, nil
}
