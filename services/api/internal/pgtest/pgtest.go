// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// Package pgtest gives a test a PostgreSQL database of its own.
package pgtest

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// Database creates an empty database, dropped when the test ends, and returns
// its DSN. MEMOIRE_TEST_PG_URL names the server, with a role that may create
// databases (`make test-pg` sets it); the test is skipped without it. The
// database has the C collation that db.Open requires.
func Database(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("MEMOIRE_TEST_PG_URL")
	if admin == "" {
		t.Skip("MEMOIRE_TEST_PG_URL not set; postgres leg skipped")
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal("MEMOIRE_TEST_PG_URL is not a URL") // (the error would print it, password included)
	}
	conn, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatalf("open the test server: %v", err)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	name := "memoire_test_" + hex.EncodeToString(suffix[:])
	if _, err := conn.Exec("CREATE DATABASE " + name + " TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C'"); err != nil {
		_ = conn.Close()
		t.Fatalf("create the test database (the role needs CREATEDB): %v", err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
		_ = conn.Close()
	})
	u.Path = "/" + name
	return u.String()
}
