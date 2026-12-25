// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mattn/go-sqlite3"

	"memoire/services/api/internal/pgtest"
)

func TestUnavailable(t *testing.T) {
	pg := func(code string) error { return &pgconn.PgError{Code: code} }
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"admin shutdown":            {pg("57P01"), true},
		"crash shutdown":            {pg("57P02"), true},
		"starting up":               {pg("57P03"), true},
		"statement timeout":         {pg("57014"), true},
		"connection failure":        {pg("08006"), true},
		"read-only server":          {pg("25006"), true},
		"too many connections":      {pg("53300"), true},
		"disk full":                 {pg("53100"), true},
		"deadlock":                  {pg("40P01"), true},
		"missing table":             {pg("42P01"), true},
		"internal error":            {pg("XX000"), true},
		"no code":                   {pg(""), true},
		"NUL in text":               {pg("22021"), false},
		"\\u0000 in jsonb":          {pg("22P05"), false},
		"not-null":                  {pg("23502"), false},
		"text too long":             {pg("54000"), false},
		"raised by a trigger":       {pg("P0001"), false},
		"wrapped":                   {fmt.Errorf("ingest: %w", pg("57P01")), true},
		"refused":                   {&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true},
		"cut while reading":         {fmt.Errorf("receive message failed: %w", io.ErrUnexpectedEOF), true},
		"bad connection":            {driver.ErrBadConn, true},
		"shutdown of this process":  {context.Canceled, true},
		"time limit":                {context.DeadlineExceeded, true},
		"SQLite busy":               {sqlite3.Error{Code: sqlite3.ErrBusy}, true},
		"SQLite full":               {sqlite3.Error{Code: sqlite3.ErrFull}, true},
		"SQLite read-only":          {sqlite3.Error{Code: sqlite3.ErrReadonly}, true},
		"SQLite constraint":         {sqlite3.Error{Code: sqlite3.ErrConstraint}, false},
		"SQLite malformed JSON":     {sqlite3.Error{Code: sqlite3.ErrError}, false},
		"validation of this store":  {errors.New("event_type is required"), false},
		"nothing went wrong at all": {nil, false},
	} {
		if got := Unavailable(c.err); got != c.want {
			t.Errorf("%s (%v): Unavailable = %v, want %v", name, c.err, got, c.want)
		}
	}
}

// Ingest reports the error that says what is wrong. PostgreSQL refuses every
// statement after a failed one (25P02, a state of the transaction), so a session
// id it refuses must not surface as that.
func TestIngestReportsTheRefusedSession(t *testing.T) {
	store, err := Open(pgtest.Database(t), filepath.Join("..", "..", "..", "..", "schema-pg"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, err = store.Ingest(t.Context(), EventInput{
		SchemaVersion: 1, Project: "p", SessionID: "s\x00", SourceAdapter: "a", SourceEventID: "e",
		EventType: "note", Payload: json.RawMessage(`{}`),
	})
	if err == nil || Unavailable(err) {
		t.Fatalf("a NUL byte in the session id gave %v, want a refusal of the content", err)
	}
}
