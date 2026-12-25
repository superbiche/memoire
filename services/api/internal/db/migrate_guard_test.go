// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// D166 ruling (2): an unresolvable schema dir must be a hard Open failure,
// never a silent no-op. The defective variant (empty Glob falling through)
// ran production sweeps unmigrated for the whole 42P01 window.
func TestOpenRefusesUnresolvableSchemaDir(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "store.db")

	// Missing dir entirely.
	if _, err := Open(dbPath, filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("Open must refuse a missing schema dir")
	} else if !strings.Contains(err.Error(), "no migration files") {
		t.Fatalf("want the migration-guard error, got: %v", err)
	}

	// Present but empty dir (zero *.sql) — same refusal.
	if _, err := Open(dbPath, t.TempDir()); err == nil {
		t.Fatal("Open must refuse a schema dir with zero migration files")
	}
}

// openAsBuild opens a store as a build whose newest migration was version.
func openAsBuild(path, schemaDir string, version int) (*Store, error) {
	newest := requiredSchemaVersion[EngineSQLite]
	requiredSchemaVersion[EngineSQLite] = version
	defer func() { requiredSchemaVersion[EngineSQLite] = newest }()
	return Open(path, schemaDir)
}

// copyMigrations makes a schema dir that holds the migrations up to a version.
func copyMigrations(t *testing.T, upTo int) string {
	t.Helper()
	files, err := filepath.Glob("../../../../schema/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, file := range files {
		version, err := migrationVersion(filepath.Base(file))
		if err != nil {
			t.Fatal(err)
		}
		if version > upTo {
			continue
		}
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(file)), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A schema dir that stops before the newest migration of the build leaves
// tables out: Open refuses it, on a fresh store and on an existing one. A store
// that already has every migration opens with an older dir (a rollback of the
// checkout beside it).
func TestOpenRefusesAnOlderSchemaDir(t *testing.T) {
	newest := requiredSchemaVersion[EngineSQLite]
	older := copyMigrations(t, newest-1)
	dbPath := filepath.Join(t.TempDir(), "store.db")
	for _, store := range []string{"fresh", "existing"} {
		if _, err := Open(dbPath, older); err == nil {
			t.Fatalf("%s store: Open must refuse a schema dir without migration %d", store, newest)
		} else if !strings.Contains(err.Error(), "lacks migration") || !strings.Contains(err.Error(), older) {
			t.Fatalf("%s store: the refusal must name the migration and the dir, got: %v", store, err)
		}
	}
	for _, dir := range []string{"../../../../schema", older} {
		s, err := Open(dbPath, dir)
		if err != nil {
			t.Fatalf("schema dir %s: %v", dir, err)
		}
		s.Close()
	}
}

func TestRequiredSchemaVersion(t *testing.T) {
	for engine, dir := range map[Engine]string{EngineSQLite: "schema", EnginePostgres: "schema-pg"} {
		files, err := filepath.Glob(filepath.Join("../../../..", dir, "*.sql"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no migration in %s: %v", dir, err)
		}
		newest := 0
		for _, file := range files {
			version, err := migrationVersion(filepath.Base(file))
			if err != nil {
				t.Fatal(err)
			}
			newest = max(newest, version)
		}
		if got := requiredSchemaVersion[engine]; got != newest {
			t.Errorf("%s/ ends at migration %d and requiredSchemaVersion says %d: set it to %d", dir, newest, got, newest)
		}
	}
}
