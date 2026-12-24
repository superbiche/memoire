// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package pgshadow

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	memdb "memoire/services/api/internal/db"
)

// newLiteStore is an empty SQLite store through the real migration chain.
func newLiteStore(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memoire.db")
	store, err := memdb.Open(path, "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	lite, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lite.Close() })
	return lite
}

func queryStrings(t *testing.T, conn *sql.DB, query string, args ...any) []string {
	t.Helper()
	out, err := querySet(context.Background(), conn, query, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	return out
}

// The copy lane is the full-store lane (docs/SLICE5-GROUNDWORK-DESIGN.md,
// "Cutover data model"): a table, a column or an identity it does not list is
// lost at cutover, and a table diff does not check is lost in silence. The
// lists are compared with the migrated SQLite catalog, so this runs without
// Postgres; TestPGSchemaTwinCatalogs holds schema-pg/ to the same catalog.
func TestCopyListsCoverTheWholeSchema(t *testing.T) {
	lite := newLiteStore(t)
	// schema_version is per engine: schema-pg/ numbers its own migrations. The
	// FTS5 tables are an index, generated on Postgres (observations.text_tsv).
	want := queryStrings(t, lite, `SELECT name FROM sqlite_master WHERE type = 'table'
		AND name NOT LIKE 'sqlite\_%' ESCAPE '\' AND name NOT LIKE 'observations\_fts%' ESCAPE '\'
		AND name != 'schema_version' ORDER BY name`)

	var copied, checked []string
	for _, spec := range copyTables {
		copied = append(copied, spec.name)

		cols := slices.Sorted(slices.Values(spec.cols))
		if have := queryStrings(t, lite, `SELECT name FROM pragma_table_info(?) ORDER BY name`, spec.name); !slices.Equal(cols, have) {
			t.Errorf("%s: copied columns %v, schema has %v", spec.name, cols, have)
		}

		ddl := strings.Join(queryStrings(t, lite, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, spec.name), "")
		identity := ""
		if strings.Contains(ddl, "AUTOINCREMENT") {
			identity = "id"
		}
		if spec.identityCol != identity {
			t.Errorf("%s: identity column %q, want %q", spec.name, spec.identityCol, identity)
		}
	}
	for _, check := range copyChecks {
		checked = append(checked, check.name)
	}
	slices.Sort(copied)
	slices.Sort(checked)
	if !slices.Equal(copied, want) {
		t.Errorf("copyTables %v, schema has %v", copied, want)
	}
	if !slices.Equal(checked, want) {
		t.Errorf("copyChecks %v, schema has %v", checked, want)
	}
}

// triageUsageSeed holds one row with every nullable column set and one with
// all of them NULL per table, then drops the newest row of each, as a purge
// does: the source's next id (4) is above its highest surviving id (2).
var triageUsageSeed = []string{
	`INSERT INTO sessions(session_id, project, client, started_at_epoch) VALUES ('cs1', 'copyproj', 'cc', 100)`,
	`INSERT INTO events(id, idempotency_key, source_event_id, session_id, project, source_adapter, event_type, payload_json, occurred_at_epoch, received_at_epoch)
	 VALUES (7, 'ck1', 'ck1', 'cs1', 'copyproj', 'claude-code', 'memory_usage', '{}', 100, 100)`,
	`INSERT INTO observations(id, project, session_id, kind, text, occurred_at_epoch, created_at_epoch, review_state, provenance)
	 VALUES (21, 'copyproj', 'cs1', 'fact', 'first', 100, 100, 'proposed', 'inferred'),
	        (22, 'copyproj', 'cs1', 'fact', 'second', 100, 100, 'proposed', 'inferred'),
	        (23, 'copyproj', 'cs1', 'fact', 'third', 100, 100, 'proposed', 'inferred')`,
	`INSERT INTO observation_triage_suggestions(id, observation_id, stage, prompt_version, model, actor, suggested_verdict, reason_genre, reason_text, arm, created_at_epoch, confidence)
	 VALUES (1, 21, 1, 'triage-stage1-v2', 'm', 'agent:triage', 'reject', 'noise', 'reason, "quoted" é', 'a', 110, 0.35),
	        (2, 22, 2, 'triage-stage2-v1', 'm', 'agent:triage', 'accept', NULL, NULL, NULL, 111, NULL),
	        (3, 23, 1, 'triage-stage1-v2', 'm', 'agent:triage', 'accept', NULL, NULL, NULL, 112, NULL)`,
	`INSERT INTO observation_usage(id, observation_id, event_id, session_id, project, verdict, reason, occurred_at_epoch)
	 VALUES (1, 21, 7, 'cs1', 'copyproj', 'contradicted-by-files', 'the file says otherwise', 120),
	        (2, 22, 7, 'cs1', 'copyproj', 'unused', NULL, 121),
	        (3, 23, 7, 'cs1', 'copyproj', 'used', NULL, 122)`,
	`DELETE FROM observation_triage_suggestions WHERE id = 3`,
	`DELETE FROM observation_usage WHERE id = 3`,
}

func seedTriageUsage(t *testing.T, lite *sql.DB) {
	t.Helper()
	for _, stmt := range triageUsageSeed {
		if _, err := lite.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
}

// assertTriageUsageValues reads the copy back column by column. The parity
// hash alone would not show a column missing from both of its projections.
func assertTriageUsageValues(t *testing.T, conn *sql.DB) {
	t.Helper()
	for _, tc := range []struct {
		query string
		want  [][]any
	}{
		{`SELECT id, observation_id, stage, prompt_version, model, actor, suggested_verdict, reason_genre, reason_text, arm, created_at_epoch, confidence
			FROM observation_triage_suggestions ORDER BY id`, [][]any{
			{int64(1), int64(21), int64(1), "triage-stage1-v2", "m", "agent:triage", "reject", "noise", `reason, "quoted" é`, "a", int64(110), 0.35},
			{int64(2), int64(22), int64(2), "triage-stage2-v1", "m", "agent:triage", "accept", nil, nil, nil, int64(111), nil},
		}},
		{`SELECT id, observation_id, event_id, session_id, project, verdict, reason, occurred_at_epoch
			FROM observation_usage ORDER BY id`, [][]any{
			{int64(1), int64(21), int64(7), "cs1", "copyproj", "contradicted-by-files", "the file says otherwise", int64(120)},
			{int64(2), int64(22), int64(7), "cs1", "copyproj", "unused", nil, int64(121)},
		}},
	} {
		var want []string
		for _, row := range tc.want {
			parts := make([]string, len(row))
			for i, v := range row {
				parts[i] = formatVal(v)
			}
			want = append(want, strings.Join(parts, "\x1f"))
		}
		if got := queryStrings(t, conn, tc.query); !slices.Equal(got, want) {
			t.Errorf("copied rows\n%q\nwant\n%q", got, want)
		}
	}
}

// The copy statements are valid on both engines, so a second SQLite store
// stands in for the shadow; the Postgres run, identities included, is
// TestCopyCarriesTriageAndUsage.
func TestCopyTableTriageAndUsageWithoutPostgres(t *testing.T) {
	ctx := context.Background()
	lite, shadow := newLiteStore(t), newLiteStore(t)
	copyBoth := func(want int64) {
		t.Helper()
		for _, name := range []string{"observation_triage_suggestions", "observation_usage"} {
			i := slices.IndexFunc(copyTables, func(s tableSpec) bool { return s.name == name })
			c := slices.IndexFunc(copyChecks, func(c parityCheck) bool { return c.name == name })
			if i < 0 || c < 0 {
				t.Fatalf("%s: copyTables index %d, copyChecks index %d", name, i, c)
			}
			if n, err := copyTable(ctx, shadow, lite, copyTables[i]); err != nil || n != want {
				t.Fatalf("copy %s: %d rows, err %v; want %d", name, n, err, want)
			}
			liteN, liteHash, err := hashRows(ctx, lite, copyChecks[c].sqliteQ)
			if err != nil {
				t.Fatal(err)
			}
			shadowN, shadowHash, err := hashRows(ctx, shadow, copyChecks[c].sqliteQ)
			if err != nil {
				t.Fatal(err)
			}
			if liteN != want || shadowN != want || liteHash != shadowHash {
				t.Fatalf("%s parity: %d/%d rows (want %d), hashes %s / %s", name, liteN, shadowN, want, liteHash, shadowHash)
			}
		}
	}
	copyBoth(0)
	seedTriageUsage(t, lite)
	copyBoth(2)
	assertTriageUsageValues(t, shadow)
}

// newPGShadow creates a throwaway database with schema-pg/ applied; admin is a
// DSN whose role has CREATEDB.
func newPGShadow(t *testing.T, admin string) *sql.DB {
	t.Helper()
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("MEMOIRE_TEST_PG_URL: %v", err)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	dbName := "memoire_copytu_" + hex.EncodeToString(suffix[:])
	adminConn, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminConn.Close() })
	if _, err := adminConn.Exec("CREATE DATABASE " + dbName); err != nil {
		t.Fatalf("create fixture database (role needs CREATEDB): %v", err)
	}
	t.Cleanup(func() { _, _ = adminConn.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)") })
	u.Path = "/" + dbName
	pg, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	if err := Apply(context.Background(), pg, "../../../../schema-pg"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	return pg
}

// Runs only with MEMOIRE_TEST_PG_URL (the local pg-shadow container).
func TestCopyCarriesTriageAndUsage(t *testing.T) {
	admin := os.Getenv("MEMOIRE_TEST_PG_URL")
	if admin == "" {
		t.Skip("MEMOIRE_TEST_PG_URL not set; postgres copy fixture skipped")
	}
	for _, tc := range []struct {
		name   string
		seed   func(*testing.T, *sql.DB)
		rows   int64
		nextID int64 // the first id Postgres may assign after the copy
	}{
		{"empty", func(*testing.T, *sql.DB) {}, 0, 1},
		{"populated", seedTriageUsage, 2, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pg, lite := newPGShadow(t, admin), newLiteStore(t)
			tc.seed(t, lite)

			counts, err := Copy(ctx, pg, lite)
			if err != nil {
				t.Fatalf("copy: %v", err)
			}
			for _, name := range []string{"observation_triage_suggestions", "observation_usage"} {
				if n, ok := counts[name]; !ok || n != tc.rows {
					t.Errorf("copied %s: %d (reported: %v), want %d", name, n, ok, tc.rows)
				}
			}
			if tc.rows > 0 {
				assertTriageUsageValues(t, pg)
			}

			// The operator's go/no-go evidence covers both tables.
			var report bytes.Buffer
			pass, err := Diff(ctx, pg, lite, DiffOptions{}, &report)
			if err != nil {
				t.Fatalf("diff: %v", err)
			}
			if !pass {
				t.Fatalf("diff after copy:\n%s", report.String())
			}

			// Purged ids are never handed out again.
			for _, insert := range []string{
				`INSERT INTO observation_triage_suggestions(observation_id, stage, prompt_version, model, actor, suggested_verdict, created_at_epoch)
				 VALUES (99, 1, 'fresh', 'm', 'agent:triage', 'accept', 200) RETURNING id`,
				`INSERT INTO observation_usage(observation_id, event_id, session_id, project, verdict, occurred_at_epoch)
				 VALUES (99, 99, 'cs1', 'copyproj', 'used', 200) RETURNING id`,
			} {
				var id int64
				if err := pg.QueryRowContext(ctx, insert).Scan(&id); err != nil {
					t.Fatalf("insert after copy: %v", err)
				}
				if id < tc.nextID {
					t.Errorf("id %d after copy, want >= %d\n%s", id, tc.nextID, insert)
				}
			}
			if pass, err := Diff(ctx, pg, lite, DiffOptions{}, &report); err != nil || pass {
				t.Fatalf("diff must fail once the tables differ: pass=%v err=%v", pass, err)
			}
		})
	}
}
