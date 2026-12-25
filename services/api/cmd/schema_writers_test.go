// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// Package cmd holds one directory per program. This test is their inventory:
// a program that writes to the store applies the migrations itself, or refuses
// to run on a store that lacks them. Sweeps once ran against tables that did
// not exist (PostgreSQL error 42P01) because nothing said so at startup.
package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"
)

type storeUse int

const (
	noStore  storeUse = iota // opens no store
	readOnly                 // opens the store read-only
	migrates                 // applies the migrations, and does not start without them
	refuses                  // never applies DDL: fails on a store without the schema
)

type program struct {
	use  storeUse
	args []string // opens the store with no other prerequisite; DSN stands for the store
	// service: the program keeps running once the store is open.
	service bool
	// pgOnly: the program knows no SQLite store.
	pgOnly bool
	// says is what the refusal of a program that migrates must name. One that
	// does not fails on the first missing table, in the words of the engine.
	says string
}

// programs lists every directory of services/api/cmd. A new one must be added
// here with what it does to the store.
var programs = map[string]program{
	"api":           {use: migrates, service: true, says: "no migration files"},
	"derive":        {use: migrates, args: []string{"-list-targets"}, says: "no migration files"},
	"minttoken":     {use: migrates, args: []string{"-label", "inventory"}, says: "no migration files"},
	"triage":        {use: migrates, args: []string{"-scope"}, says: "no migration files"},
	"pgshadow":      {use: migrates, args: []string{"-pg", "DSN", "apply", "-schema-pg", "SCHEMA_PG"}, pgOnly: true, says: "no *.sql files"},
	"purge":         {use: refuses, args: []string{"-db", "DSN", "-project", "inventory"}},
	"redactderived": {use: refuses, args: []string{"-db", "DSN", "-redaction-key", "KEY"}},
	"searchcompare": {use: readOnly},
	"forward":       {use: noStore},
	"queue":         {use: noStore},
	"rawpack":       {use: noStore},
	"sweep":         {use: noStore},
}

// opensStore matches the ways a program of this repository reaches a store.
var opensStore = regexp.MustCompile(`\b(db|memdb)\.Open\(|\bsql\.Open\(|\bpgshadow\.|\bpurge\.|\bredactderived\.`)

func TestEveryProgramIsInTheInventory(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		seen++
		p, ok := programs[entry.Name()]
		if !ok {
			t.Errorf("cmd/%s is not in the inventory: say what it does to the store", entry.Name())
			continue
		}
		files, err := filepath.Glob(filepath.Join(entry.Name(), "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		opens := ""
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			src, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if m := opensStore.Find(src); m != nil {
				opens = string(m)
			}
		}
		if declared := p.use == migrates || p.use == refuses; declared != (opens != "") {
			t.Errorf("cmd/%s: the inventory says it writes to the store: %v, its source opens one: %q", entry.Name(), declared, opens)
		}
	}
	if seen != len(programs) {
		t.Errorf("%d programs, %d in the inventory: remove the ones that are gone", seen, len(programs))
	}
}

func TestSchemaWritersOnSQLite(t *testing.T) {
	schema := absolute(t, "../../../schema")
	for name, p := range programs {
		if p.use < migrates || p.pgOnly {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bin := build(t, name)
			t.Run("fresh store", func(t *testing.T) {
				home := t.TempDir()
				store := filepath.Join(home, "memoire.db")
				if p.use == refuses { // it has to find a file: an empty one is a store without a schema
					if err := os.WriteFile(store, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				out, err := start(t, p, bin, home, store, "", schema)
				if p.use == refuses {
					refused(t, p, out, err)
					if n := sqliteTables(t, store); n != 0 {
						t.Errorf("a program that applies no migration made %d tables", n)
					}
					return
				}
				if err != nil {
					t.Fatalf("a fresh store must be migrated: %v\n%s", err, out)
				}
				if got, want := sqliteVersion(t, store), newestMigration(t, schema); got != want {
					t.Errorf("the store is at migration %d, schema/ at %d", got, want)
				}
			})
			if p.use == refuses {
				return
			}
			for label, dir := range map[string]string{
				"no migration directory":    filepath.Join(t.TempDir(), "absent"),
				"empty migration directory": t.TempDir(),
			} {
				t.Run(label, func(t *testing.T) {
					home := t.TempDir()
					store := filepath.Join(home, "memoire.db")
					out, err := start(t, p, bin, home, store, "", dir)
					refused(t, p, out, err)
					if n := sqliteTables(t, store); n != 0 {
						t.Errorf("a refused start left %d tables", n)
					}
				})
			}
		})
	}
}

// The same on PostgreSQL, where the hub and its images run. `make test-pg`.
func TestSchemaWritersOnPostgres(t *testing.T) {
	admin := os.Getenv("MEMOIRE_TEST_PG_URL")
	if admin == "" {
		t.Skip("MEMOIRE_TEST_PG_URL not set; postgres leg skipped")
	}
	schema := absolute(t, "../../../schema")
	for name, p := range programs {
		if p.use < migrates {
			continue
		}
		t.Run(name, func(t *testing.T) {
			bin := build(t, name)
			t.Run("fresh store", func(t *testing.T) {
				dsn := freshPG(t, admin)
				out, err := start(t, p, bin, t.TempDir(), dsn, dsn, schema)
				if p.use == refuses {
					refused(t, p, out, err)
				} else if err != nil {
					t.Fatalf("a fresh store must be migrated: %v\n%s", err, out)
				}
				if got := pgHasEvents(t, dsn); got != (p.use == migrates) {
					t.Errorf("the events table exists: %v", got)
				}
			})
			if p.use == refuses {
				return
			}
			t.Run("no migration directory", func(t *testing.T) {
				dsn := freshPG(t, admin)
				out, err := start(t, p, bin, t.TempDir(), dsn, dsn, filepath.Join(t.TempDir(), "schema"))
				refused(t, p, out, err)
				if pgHasEvents(t, dsn) {
					t.Error("a refused start made the events table")
				}
			})
		})
	}
}

// An image that carries a program which migrates also carries both schema
// trees, beside each other: the PostgreSQL one is found as the sibling of the
// SQLite one.
func TestImagesCarryTheirMigrations(t *testing.T) {
	raw, err := os.ReadFile("../Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	built := map[string][]string{} // stage -> programs it builds, or copies from another stage
	copies := map[string]string{}  // stage -> its COPY lines
	stage := ""
	from := regexp.MustCompile(`(?i)^FROM\s+\S+\s+AS\s+(\S+)`)
	program := regexp.MustCompile(`\./services/api/cmd/(\w+)`)
	copyFrom := regexp.MustCompile(`^COPY --from=(\S+) /out/`)
	for _, line := range strings.Split(string(raw), "\n") {
		if m := from.FindStringSubmatch(line); m != nil {
			stage = m[1]
		}
		for _, m := range program.FindAllStringSubmatch(line, -1) {
			built[stage] = append(built[stage], m[1])
		}
		if m := copyFrom.FindStringSubmatch(line); m != nil {
			built[stage] = append(built[stage], built[m[1]]...)
		}
		if strings.HasPrefix(line, "COPY ") {
			copies[stage] += line + "\n"
		}
	}
	for _, image := range []string{"api", "ops"} {
		if !slices.ContainsFunc(built[image], func(name string) bool { return programs[name].use == migrates }) {
			t.Errorf("image %s: no program that migrates was found, so this test reads the Containerfile wrong: %v", image, built[image])
		}
		for _, dir := range []string{"schema", "schema-pg"} {
			if !strings.Contains(copies[image], fmt.Sprintf("COPY %s /app/%s\n", dir, dir)) {
				t.Errorf("image %s does not carry %s/", image, dir)
			}
		}
	}
}

// start runs a program until it exits, or until a service reports that it
// listens, which it does after the store is open. dsn is empty on SQLite.
func start(t *testing.T, p program, bin, home, store, dsn, schema string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	key := filepath.Join(t.TempDir(), "redaction-key")
	if err := os.WriteFile(key, bytes.Repeat([]byte{7}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	args := slices.Clone(p.args)
	for i, arg := range args {
		switch arg {
		case "DSN":
			args[i] = store
		case "KEY":
			args[i] = key
		case "SCHEMA_PG":
			args[i] = filepath.Join(filepath.Dir(schema), "schema-pg")
		}
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = t.TempDir() // no schema/ beside it
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "MEMOIRE_HOME=" + home, "MEMOIRE_DB=" + dsn,
		"MEMOIRE_SCHEMA_DIR=" + schema, "MEMOIRE_ADDR=127.0.0.1:0"}
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if !p.service {
		err := cmd.Run()
		return out.String(), err
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	for {
		select {
		case err := <-exited:
			if err == nil {
				err = errors.New("the service exited")
			}
			return out.String(), err
		case <-time.After(20 * time.Millisecond):
			if strings.Contains(out.String(), "listening") {
				_ = cmd.Process.Signal(syscall.SIGTERM)
				return out.String(), <-exited
			}
		}
	}
}

func refused(t *testing.T, p program, out string, err error) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() <= 0 {
		t.Fatalf("want a refusal, got %v\n%s", err, out)
	}
	reasons := []string{p.says}
	if p.use == refuses {
		reasons = []string{"no such table", "does not exist"}
	}
	if !slices.ContainsFunc(reasons, func(reason string) bool { return strings.Contains(out, reason) }) {
		t.Errorf("the refusal names none of %q: %s", reasons, out)
	}
}

func build(t *testing.T, name string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("go", "build", "-tags", "sqlite_fts5", "-o", bin, "./"+name).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", name, err, out)
	}
	return bin
}

func absolute(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// newestMigration is the number that the last file name of a schema dir starts
// with.
func newestMigration(t *testing.T, dir string) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migration in %s: %v", dir, err)
	}
	var version int
	if _, err := fmt.Sscanf(filepath.Base(slices.Max(files)), "%d_", &version); err != nil {
		t.Fatal(err)
	}
	return version
}

func count(t *testing.T, driver, dsn, query string) int {
	t.Helper()
	conn, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func sqliteTables(t *testing.T, path string) int {
	t.Helper()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0
	}
	return count(t, "sqlite3", "file:"+path+"?mode=ro", `SELECT count(*) FROM sqlite_master WHERE type = 'table'`)
}

func sqliteVersion(t *testing.T, path string) int {
	t.Helper()
	return count(t, "sqlite3", "file:"+path+"?mode=ro", `SELECT max(version) FROM schema_version`)
}

func pgHasEvents(t *testing.T, dsn string) bool {
	t.Helper()
	return count(t, "pgx", dsn, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'events'`) > 0
}

func freshPG(t *testing.T, admin string) string {
	t.Helper()
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	name := "memoire_schema_writers_" + hex.EncodeToString(suffix[:])
	conn, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("CREATE DATABASE " + name + " TEMPLATE template0 LC_COLLATE 'C' LC_CTYPE 'C'"); err != nil {
		_ = conn.Close()
		t.Fatalf("create fixture database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
		_ = conn.Close()
	})
	u.Path = "/" + name
	return u.String()
}
