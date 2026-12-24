// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"memoire/services/api/internal/contenthash"
	"memoire/services/api/internal/pgtest"
)

// A derived text and a rewritten one are held to the bounds of an event's text,
// on both engines: refused, never cut, and nothing is written (Fibery #3199).
func TestObservationTextBound(t *testing.T) {
	refused := map[string]string{
		"over the byte cap":  strings.Repeat("a", searchTextMaxBytes+1),
		"over the word cap":  strings.Repeat("a ", searchTextMaxUnits) + "b",
		"with a NUL":         "before\x00after",
		"with invalid UTF-8": "before\xffafter",
	}
	atCaps := strings.Repeat("b ", searchTextMaxUnits-1) + strings.Repeat("c", searchTextMaxBytes-2*(searchTextMaxUnits-1))

	for _, eng := range []struct {
		name string
		dsn  func(t *testing.T) string
	}{
		{"sqlite", func(t *testing.T) string { return filepath.Join(t.TempDir(), "memoire.db") }},
		{"postgres", pgtest.Database},
	} {
		t.Run(eng.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := Open(eng.dsn(t), schemaDirForTest(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			ev, err := store.Ingest(ctx, EventInput{
				SessionID: "text-bound", Project: "memoire-test", SourceAdapter: "test", SourceEventID: "text-bound",
				EventType: "PostToolUse", Text: "seed event", OccurredAtEpoch: time.Now().Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			runID := ensureTestRun(t, store, DerivationRunInput{
				Project: "memoire-test", SessionID: "text-bound", Provider: "rules", DataBoundary: "local",
				DerivationVersion: "v1", InputHash: "h-text-bound", WindowStartEpoch: 1, WindowEndEpoch: 2, Status: "completed",
			})
			insert := func(text string) (int64, error) {
				hash, err := contenthash.Canonical("memoire-test", "fact", text)
				if err != nil {
					t.Fatal(err)
				}
				res, err := store.InsertDerivedObservation(ctx, DerivedObservationInput{
					Project: "memoire-test", SessionID: "text-bound", Kind: "fact", Text: text, ReviewState: "proposed",
					DerivationRunID: runID, ContentHash: hash, SourceEventIDs: []int64{ev.ID}, Provenance: "inferred",
				})
				return res.ID, err
			}
			rows := func() (n int) {
				t.Helper()
				if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM observations`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}

			original, err := insert("a proposed fact")
			if err != nil {
				t.Fatal(err)
			}
			before := rows()
			for name, text := range refused {
				if _, err := insert(text); !errors.Is(err, ErrObservationText) {
					t.Errorf("derived text %s: want ErrObservationText, got %v", name, err)
				}
				if _, err := store.RewriteObservation(ctx, original, text, ""); !errors.Is(err, ErrObservationText) {
					t.Errorf("rewrite %s: want ErrObservationText, got %v", name, err)
				}
			}
			if after := rows(); after != before {
				t.Fatalf("a refused text wrote %d row(s)", after-before)
			}

			// A text exactly at both caps is kept whole, in both writes.
			id, err := insert(atCaps)
			if err != nil {
				t.Fatalf("derived text at the caps: %v", err)
			}
			rec, err := store.RewriteObservation(ctx, original, atCaps, "")
			if err != nil {
				t.Fatalf("rewrite at the caps: %v", err)
			}
			for _, id := range []int64{id, rec.ID} {
				var text string
				if err := store.db.QueryRowContext(ctx, `SELECT text FROM observations WHERE id = ?`, id).Scan(&text); err != nil || text != atCaps {
					t.Fatalf("observation %d: the text at the caps must be stored whole (%d bytes, err %v)", id, len(text), err)
				}
			}
		})
	}
}
