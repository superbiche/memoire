// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

import (
	"path/filepath"
	"testing"
)

// The directory of a capture reaches its hit on both engines (Fibery #4309).
func TestAttachCaptureDirs(t *testing.T) {
	check := func(t *testing.T, dsn string) {
		store, err := Open(dsn, schemaDirForTest(t))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		var hits []SearchHit
		want := []string{"/w/client/old-tool", "", "/w/other/old-tool"}
		for i, cwd := range want {
			in := EventInput{
				Project: "old-tool", SessionID: "s", SourceAdapter: "test", EventType: "note",
				SourceEventID: string(rune('a' + i)), Text: "quokka", CWD: cwd,
			}
			res, err := store.Ingest(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			hits = append(hits, SearchHit{ID: rawObservationIDForEvent(t, store, res.ID)})
		}
		hits = append(hits, SearchHit{ID: 1 << 40}) // no such row
		if err := store.AttachCaptureDirs(t.Context(), hits); err != nil {
			t.Fatal(err)
		}
		for i, cwd := range append(want, "") {
			if hits[i].CWD != cwd {
				t.Errorf("hit %d: directory %q, want %q", i, hits[i].CWD, cwd)
			}
		}
		if err := store.AttachCaptureDirs(t.Context(), nil); err != nil {
			t.Errorf("a page without hits: %v", err)
		}
	}
	t.Run("sqlite", func(t *testing.T) { check(t, filepath.Join(t.TempDir(), "memoire.db")) })
	t.Run("postgres", func(t *testing.T) {
		dsn, _ := conformancePGURL(t)
		check(t, dsn)
	})
}
