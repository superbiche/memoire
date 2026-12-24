// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package pgshadow

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"memoire/services/api/internal/db"
)

// The multiset hash is the parity verdict's foundation: it must be
// order-independent (collation differences between engines must not
// register) while still counting duplicates (XOR would cancel pairs).
func TestMultisetHashOrderIndependentButDuplicateSensitive(t *testing.T) {
	digest := func(rows ...string) string {
		var sum [sha256.Size]byte
		for _, r := range rows {
			h := sha256.Sum256([]byte(r))
			addDigest(&sum, h[:])
		}
		return hex.EncodeToString(sum[:])
	}
	if digest("a", "b", "c") != digest("c", "a", "b") {
		t.Fatal("multiset hash must be order-independent")
	}
	if digest("a", "b") == digest("a", "b", "b") {
		t.Fatal("multiset hash must count duplicates")
	}
	if digest("a", "a") == digest() {
		t.Fatal("identical pairs must not cancel (the XOR failure mode)")
	}
	if digest("a") == digest("b") {
		t.Fatal("distinct rows must hash differently")
	}
}

func TestAddDigestCarries(t *testing.T) {
	var sum [sha256.Size]byte
	all := make([]byte, sha256.Size)
	for i := range all {
		all[i] = 0xff
	}
	addDigest(&sum, all)
	one := make([]byte, sha256.Size)
	one[sha256.Size-1] = 1
	addDigest(&sum, one)
	// 0xff... + 1 == 0 mod 2^256: full carry propagation.
	for i, b := range sum {
		if b != 0 {
			t.Fatalf("expected zero after wraparound, byte %d = %#x", i, b)
		}
	}
}

func TestSetsEqualIsMultisetEquality(t *testing.T) {
	if !setsEqual([]string{"a", "b", "b"}, []string{"b", "a", "b"}) {
		t.Fatal("order must not matter")
	}
	if setsEqual([]string{"a", "b"}, []string{"a", "a"}) {
		t.Fatal("multiplicity must matter")
	}
	if setsEqual([]string{"a"}, []string{"a", "a"}) {
		t.Fatal("length must matter")
	}
}

func TestFormatValDistinguishesNullFromEmpty(t *testing.T) {
	if formatVal(nil) == formatVal("") {
		t.Fatal("NULL and empty string must hash differently")
	}
	if formatVal(int64(1)) != "1" || formatVal(true) != "1" {
		t.Fatal("integer/bool formatting must agree across drivers (sqlite int64 vs pg bool)")
	}
}

// A raw envelope from before the received_at stamp must keep its file's mtime
// on replay. Replay used to parse through drainer.NormalizeEnvelope, which
// stamps now(), so its mtime fallback never ran. Replay's statements are valid
// on both engines, so the SQLite store stands in for the shadow here; the
// Postgres run is TestReplayPackedEquivalentToFlat.
func TestReplayKeepsMtimeOfPreStampEnvelopes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "store.db")
	store, err := db.Open(dbPath, "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	mtime := time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		id, stamps         string
		occurred, received int64
	}{
		{"both-stamped", `,"occurred_at_epoch":1000,"received_at_epoch":1001`, 1000, 1001},
		{"no-received", `,"occurred_at_epoch":1000`, 1000, mtime.Unix()},
		{"no-received-rfc3339", `,"occurred_at":"2026-06-30T00:00:00Z"`, time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC).Unix(), mtime.Unix()},
		{"no-occurred", `,"received_at_epoch":1001`, 1001, 1001},
		{"no-stamp-at-all", ``, mtime.Unix(), mtime.Unix()},
	}
	rawDir := filepath.Join(t.TempDir(), "raw")
	if err := os.MkdirAll(rawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, tc := range cases {
		path := filepath.Join(rawDir, fmt.Sprintf("%04d-http-%064x.json", 1000+i, i))
		body := fmt.Sprintf(`{"schema_version":1,"project":"p","session_id":"s","source_adapter":"a","source_event_id":%q,"event_type":"note","payload":{}%s}`, tc.id, tc.stamps)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	stats, err := Replay(context.Background(), conn, rawDir, false)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Ingested != len(cases) {
		t.Fatalf("replay stats %+v, want %d ingested", stats, len(cases))
	}
	for _, tc := range cases {
		var occurred, received int64
		if err := conn.QueryRow(`SELECT occurred_at_epoch, received_at_epoch FROM events WHERE source_event_id = ?`, tc.id).Scan(&occurred, &received); err != nil {
			t.Fatal(err)
		}
		if occurred != tc.occurred || received != tc.received {
			t.Errorf("%s: occurred, received = %d, %d; want %d, %d", tc.id, occurred, received, tc.occurred, tc.received)
		}
	}
}

// now() is the last resort, for an entry that carries no mtime.
func TestReplayEpochsWithoutMtimeFallsBackToNow(t *testing.T) {
	before := time.Now().Unix()
	_, received, err := replayEpochs(db.EventInput{OccurredAtEpoch: 1000}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if received < before || received > time.Now().Unix() {
		t.Fatalf("received = %d without an mtime, want now", received)
	}
}
