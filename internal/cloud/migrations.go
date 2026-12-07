// Package cloud implements the multi-tenant Team Cloud Control Plane, Postgres schema migrations,
// and redacted S3/GCS Evidence Bundle pipeline (PRD-020, SRS-023, SRS §5/§8 Topology 3).
package cloud

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// MigrationFiles returns embedded SQL migration filenames in lexicographical execution order.
func MigrationFiles() ([]string, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".sql") {
			continue
		}
		names = append(names, ent.Name())
	}
	sort.Strings(names)
	return names, nil
}

// MigrationSQL returns the SQL body of an embedded migration file.
func MigrationSQL(name string) (string, error) {
	clean := strings.TrimSpace(name)
	if clean == "" || strings.Contains(clean, "/") || strings.Contains(clean, "\\") {
		return "", fmt.Errorf("invalid migration filename %q", name)
	}
	raw, err := migrationFS.ReadFile("migrations/" + clean)
	if err != nil {
		return "", fmt.Errorf("read migration %s: %w", clean, err)
	}
	return string(raw), nil
}
