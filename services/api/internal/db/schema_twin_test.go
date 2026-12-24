// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

// Twin discipline between schema/ (SQLite) and schema-pg/ (PostgreSQL): every
// migration lands in both directories (memoire:D157). Two layers:
//
//   - TestSchemaTwinMigrations (hermetic, `make schema-parity`, part of `make
//     test`) checks the files: numbering, schema_version seeds, pairing.
//   - TestPGSchemaTwinCatalogs (`make test-pg`) applies both chains to real
//     engines and compares the resulting catalogs, which is the only way to
//     see a twin that exists but does not carry the same columns or indexes.

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

const (
	// schema-pg/0001_baseline.sql is the consolidated translation of
	// schema/0001 through this version; from there on, schema-pg version N is
	// the twin of schema version N + pgBaselineCovers - 1.
	pgBaselineCovers = 12
	pgBaselineFile   = "0001_baseline.sql"
)

// schemaSketches never register a schema version, so migrate() never applies
// them (schema/README.md); they have no twin.
var schemaSketches = []string{"0002_observation_embeddings.sql", "0003_graph_proposals.sql"}

type schemaMigration struct {
	base    string
	version int    // from the file name
	name    string // file name without number and extension
	note    string // schema_version note
	seeded  bool
}

var (
	sqlLineComment = regexp.MustCompile(`(?m)--.*$`)
	schemaSeed     = regexp.MustCompile(`(?s)INSERT (?:OR IGNORE )?INTO schema_version\(version, applied_at, note\)\s*VALUES \((\d+),[^']*(?:'now'\),\s*)?'([^']*)'\)`)
)

// readSchemaMigrations lists a schema directory in migrate()'s order and
// reports every file whose number or seed migrate() would mishandle. An
// unseeded file is skipped silently, and a seed that differs from the file
// number makes migrate() re-run the file at each open or skip another one.
func readSchemaMigrations(dir string, sketches []string) (migrations []schemaMigration, problems []string) {
	files, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil || len(files) == 0 {
		return nil, []string{fmt.Sprintf("%s: no migrations (%v)", dir, err)}
	}
	sort.Strings(files)
	label := filepath.Base(dir)
	for i, file := range files {
		base := filepath.Base(file)
		problem := func(format string, args ...any) {
			problems = append(problems, fmt.Sprintf("%s/%s: ", label, base)+fmt.Sprintf(format, args...))
		}
		version, err := migrationVersion(base)
		if err != nil {
			problem("%v", err)
			continue
		}
		if version != i+1 {
			problem("is migration number %d in order; numbers must be unique and without gaps", i+1)
		}
		body, err := os.ReadFile(file)
		if err != nil {
			problem("%v", err)
			continue
		}
		_, name, _ := strings.Cut(strings.TrimSuffix(base, ".sql"), "_")
		m := schemaMigration{base: base, version: version, name: name}
		seeds := schemaSeed.FindAllStringSubmatch(sqlLineComment.ReplaceAllString(string(body), ""), -1)
		switch {
		case slices.Contains(sketches, base):
			if registersSchemaVersion(string(body)) {
				problem("is listed as a sketch but registers a schema version")
			}
		case len(seeds) != 1 || !registersSchemaVersion(string(body)):
			problem("has %d schema_version seeds, want exactly 1 in the form the other migrations use (migrate() skips an unseeded file silently)", len(seeds))
		case seeds[0][1] != fmt.Sprint(version):
			problem("seeds schema_version %s, want its file number %d", seeds[0][1], version)
		default:
			m.seeded, m.note = true, seeds[0][2]
		}
		migrations = append(migrations, m)
	}
	return migrations, problems
}

// schemaTwinProblems returns every breach of the twin discipline.
func schemaTwinProblems(sqliteDir, pgDir string) []string {
	lite, problems := readSchemaMigrations(sqliteDir, schemaSketches)
	pg, pgProblems := readSchemaMigrations(pgDir, nil)
	problems = append(problems, pgProblems...)
	if len(pg) > 0 && pg[0].base != pgBaselineFile {
		problems = append(problems, fmt.Sprintf("schema-pg/%s: want %s first", pg[0].base, pgBaselineFile))
	}

	twins := map[int]schemaMigration{} // by SQLite version
	for _, m := range pg {
		if m.base != pgBaselineFile {
			twins[m.version+pgBaselineCovers-1] = m
		}
	}
	for _, m := range lite {
		if m.version <= pgBaselineCovers {
			continue
		}
		twin, ok := twins[m.version]
		delete(twins, m.version)
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("schema/%s: no twin, want schema-pg/%04d_%s.sql", m.base, m.version-pgBaselineCovers+1, m.name))
		case twin.name != m.name:
			problems = append(problems, fmt.Sprintf("schema/%s and schema-pg/%s: twins must share their name", m.base, twin.base))
		case m.seeded && twin.seeded && twin.note != m.note:
			problems = append(problems, fmt.Sprintf("schema/%s and schema-pg/%s: schema_version notes differ (%q, %q)", m.base, twin.base, m.note, twin.note))
		}
	}
	for version, m := range twins {
		problems = append(problems, fmt.Sprintf("schema-pg/%s: no twin, want schema/%04d_%s.sql", m.base, version, m.name))
	}
	sort.Strings(problems)
	return problems
}

func TestSchemaTwinMigrations(t *testing.T) {
	for _, problem := range schemaTwinProblems("../../../../schema", "../../../../schema-pg") {
		t.Error(problem)
	}
}

// The check itself: each way to break the discipline is reported.
func TestSchemaTwinMigrationsCatchesDrift(t *testing.T) {
	const seed = "INSERT INTO schema_version(version, applied_at, note)\nVALUES (%d, now()::text, 'n')\nON CONFLICT (version) DO NOTHING;\n"
	for _, tc := range []struct {
		name  string
		edit  func(write func(rel, body string), remove func(rel string))
		wants string
	}{
		{"in step", func(func(string, string), func(string)) {}, ""},
		{"sqlite only", func(write func(string, string), _ func(string)) {
			write("schema/0020_new.sql", fmt.Sprintf(seed, 20))
		}, "schema/0020_new.sql: no twin, want schema-pg/0009_new.sql"},
		{"postgres only", func(write func(string, string), _ func(string)) {
			write("schema-pg/0009_new.sql", fmt.Sprintf(seed, 9))
		}, "schema-pg/0009_new.sql: no twin, want schema/0020_new.sql"},
		{"unseeded twin", func(write func(string, string), _ func(string)) {
			write("schema/0020_new.sql", fmt.Sprintf(seed, 20))
			write("schema-pg/0009_new.sql", "-- INSERT INTO schema_version(version, applied_at, note) VALUES (9, now()::text, 'n')\nSELECT 1;\n")
		}, "schema-pg/0009_new.sql: has 0 schema_version seeds"},
		{"copied seed", func(write func(string, string), _ func(string)) {
			write("schema/0020_new.sql", fmt.Sprintf(seed, 20))
			write("schema-pg/0009_new.sql", fmt.Sprintf(seed, 20))
		}, "schema-pg/0009_new.sql: seeds schema_version 20, want its file number 9"},
		{"different names", func(write func(string, string), _ func(string)) {
			write("schema/0020_new.sql", fmt.Sprintf(seed, 20))
			write("schema-pg/0009_other.sql", fmt.Sprintf(seed, 9))
		}, "twins must share their name"},
		{"gap", func(_ func(string, string), remove func(string)) {
			remove("schema/0015_run_input_manifest.sql")
		}, "numbers must be unique and without gaps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"schema", "schema-pg"} {
				if err := os.CopyFS(filepath.Join(root, dir), os.DirFS("../../../../"+dir)); err != nil {
					t.Fatal(err)
				}
			}
			tc.edit(func(rel, body string) {
				if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}, func(rel string) {
				if err := os.Remove(filepath.Join(root, rel)); err != nil {
					t.Fatal(err)
				}
			})
			got := strings.Join(schemaTwinProblems(filepath.Join(root, "schema"), filepath.Join(root, "schema-pg")), "\n")
			if (tc.wants == "") != (got == "") || !strings.Contains(got, tc.wants) {
				t.Fatalf("problems:\n%s\nwant: %q", got, tc.wants)
			}
		})
	}
}

// Objects one engine has by design (docs/SLICE5-GROUNDWORK-DESIGN.md,
// translation table). Anything else must exist on both sides.
var schemaCatalogOnly = map[string][]string{
	"sqlite": {
		// FTS5 external-content table and its sync triggers.
		"trigger observations_ad", "trigger observations_ai", "trigger observations_au",
	},
	"postgres": {
		// The same search surface as a generated column and its GIN index.
		"column observations.text_tsv tsvector",
		"index idx_obs_text_tsv on observations(text_tsv)",
	},
}

var sqlLiteral = regexp.MustCompile(`'[^']*'`)

func sortedLiterals(s string) string {
	lits := sqlLiteral.FindAllString(s, -1)
	sort.Strings(lits)
	return strings.Join(lits, ",")
}

// queryLines returns one line per row of a single-text-column query.
func queryLines(t *testing.T, conn *sql.DB, query string) []string {
	t.Helper()
	rows, err := conn.Query(query)
	if err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
		out = append(out, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// sqliteCatalog and pgCatalog describe a migrated store in one vocabulary:
// columns (type, nullability, default, key position), indexes and unique
// constraints (key columns in order, DESC, partial; an expression key is
// "<expr>"), CHECK value lists and triggers. SQLite INTEGER is BIGINT and REAL
// is DOUBLE PRECISION; key columns count as NOT NULL on both sides.
func sqliteCatalog(t *testing.T, conn *sql.DB) []string {
	const tables = `(SELECT name AS tbl, sql FROM sqlite_master WHERE type = 'table'
		AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'observations_fts%')`
	out := queryLines(t, conn, `SELECT 'column ' || tbl || '.' || c.name || ' ' ||
			CASE c.type WHEN 'INTEGER' THEN 'bigint' WHEN 'REAL' THEN 'double precision' ELSE lower(c.type) END ||
			CASE WHEN c."notnull" OR c.pk THEN ' not null' ELSE '' END ||
			CASE WHEN c.dflt_value IS NULL THEN '' ELSE ' default ' || c.dflt_value END ||
			CASE WHEN c.pk THEN ' key ' || c.pk ELSE '' END
		FROM `+tables+`, pragma_table_info(tbl) c`)
	out = append(out, queryLines(t, conn, `SELECT CASE i.origin WHEN 'u' THEN 'unique' ELSE CASE i."unique" WHEN 1 THEN 'unique ' ELSE '' END || 'index ' || i.name END
			|| ' on ' || tbl || '(' || (SELECT group_concat(k, ', ') FROM
				(SELECT coalesce(x.name, '<expr>') || CASE x.desc WHEN 1 THEN ' desc' ELSE '' END AS k
				 FROM pragma_index_xinfo(i.name) x WHERE x.key = 1 ORDER BY x.seqno)) || ')'
			|| CASE i.partial WHEN 1 THEN ' partial' ELSE '' END
		FROM `+tables+`, pragma_index_list(tbl) i WHERE i.origin != 'pk'`)...)
	out = append(out, queryLines(t, conn, `SELECT 'trigger ' || name FROM sqlite_master WHERE type = 'trigger'`)...)
	check := regexp.MustCompile(`CHECK \((\w+) IN \(([^)]*)\)\)`)
	for _, line := range queryLines(t, conn, `SELECT tbl || ' ' || sql FROM `+tables) {
		table, ddl, _ := strings.Cut(line, " ")
		for _, m := range check.FindAllStringSubmatch(ddl, -1) {
			out = append(out, "check "+table+"."+m[1]+" in "+sortedLiterals(m[2]))
		}
	}
	return out
}

func pgCatalog(t *testing.T, conn *sql.DB) []string {
	const inPublic = `relnamespace = 'public'::regnamespace`
	out := queryLines(t, conn, `SELECT 'column ' || r.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod) ||
			CASE WHEN a.attnotnull THEN ' not null' ELSE '' END ||
			CASE WHEN d.adbin IS NULL OR a.attgenerated != '' OR pg_get_expr(d.adbin, d.adrelid) LIKE 'nextval(%' THEN ''
				ELSE ' default ' || regexp_replace(pg_get_expr(d.adbin, d.adrelid), '::\w+$', '') END ||
			coalesce(' key ' || array_position(k.conkey, a.attnum), '')
		FROM pg_class r JOIN pg_attribute a ON a.attrelid = r.oid AND a.attnum > 0 AND NOT a.attisdropped
		LEFT JOIN pg_attrdef d ON d.adrelid = r.oid AND d.adnum = a.attnum
		LEFT JOIN pg_constraint k ON k.conrelid = r.oid AND k.contype = 'p'
		WHERE r.relkind = 'r' AND r.`+inPublic)
	out = append(out, queryLines(t, conn, `SELECT CASE WHEN u.oid IS NOT NULL THEN 'unique' ELSE CASE WHEN i.indisunique THEN 'unique ' ELSE '' END || 'index ' || c.relname END
			|| ' on ' || r.relname || '(' || (SELECT string_agg(coalesce(a.attname, '<expr>') ||
					CASE WHEN (i.indoption[n.ord - 1] & 1) = 1 THEN ' desc' ELSE '' END, ', ' ORDER BY n.ord)
				FROM unnest(i.indkey::int2[]) WITH ORDINALITY n(attnum, ord)
				LEFT JOIN pg_attribute a ON a.attrelid = r.oid AND a.attnum = n.attnum AND n.attnum > 0) || ')'
			|| CASE WHEN i.indpred IS NULL THEN '' ELSE ' partial' END
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_class r ON r.oid = i.indrelid
		LEFT JOIN pg_constraint u ON u.conindid = c.oid AND u.contype = 'u'
		WHERE NOT i.indisprimary AND r.`+inPublic)...)
	out = append(out, queryLines(t, conn, `SELECT 'trigger ' || g.tgname FROM pg_trigger g JOIN pg_class r ON r.oid = g.tgrelid
		WHERE NOT g.tgisinternal AND r.`+inPublic)...)
	for _, line := range queryLines(t, conn, `SELECT r.relname || '.' || a.attname || ' ' || pg_get_constraintdef(k.oid)
		FROM pg_constraint k JOIN pg_class r ON r.oid = k.conrelid
		JOIN pg_attribute a ON a.attrelid = r.oid AND a.attnum = k.conkey[1]
		WHERE k.contype = 'c' AND r.`+inPublic) {
		column, def, _ := strings.Cut(line, " ")
		out = append(out, "check "+column+" in "+sortedLiterals(def))
	}
	return out
}

func TestPGSchemaTwinCatalogs(t *testing.T) {
	dsn, _ := conformancePGURL(t)
	dbPath := filepath.Join(t.TempDir(), "memoire.db")
	catalogs := map[string]map[string]bool{}
	for _, engine := range []struct {
		name, driver, dsn string
		read              func(*testing.T, *sql.DB) []string
	}{{"sqlite", "sqlite3", dbPath, sqliteCatalog}, {"postgres", "pgx", dsn, pgCatalog}} {
		// The store's own Open applies the chain, so this is what a real
		// store gets. It does not provision the BM25 or vector objects.
		store, err := Open(engine.dsn, schemaDirForTest(t))
		if err != nil {
			t.Fatalf("open %s: %v", engine.name, err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		conn, err := sql.Open(engine.driver, engine.dsn)
		if err != nil {
			t.Fatal(err)
		}
		lines := engine.read(t, conn)
		_ = conn.Close()
		catalogs[engine.name] = map[string]bool{}
		for _, line := range lines {
			catalogs[engine.name][line] = true
		}
		for _, only := range schemaCatalogOnly[engine.name] {
			if !catalogs[engine.name][only] {
				t.Errorf("%s: expected engine-specific object is gone: %s", engine.name, only)
			}
			delete(catalogs[engine.name], only)
		}
	}
	// A query that silently reads nothing would compare equal.
	for _, kind := range []string{"column ", "index ", "unique index ", "unique on ", "trigger ", "check "} {
		for engine, catalog := range catalogs {
			found := false
			for line := range catalog {
				found = found || strings.HasPrefix(line, kind)
			}
			if !found {
				t.Errorf("%s: catalog lists no %q entry", engine, kind)
			}
		}
	}
	for _, pair := range [][2]string{{"sqlite", "postgres"}, {"postgres", "sqlite"}} {
		var missing []string
		for line := range catalogs[pair[0]] {
			if !catalogs[pair[1]][line] {
				missing = append(missing, line)
			}
		}
		sort.Strings(missing)
		for _, line := range missing {
			t.Errorf("only on %s: %s", pair[0], line)
		}
	}
}
