// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package drainer

import (
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"memoire/services/api/internal/db"
)

// The temp file of a killed writer is ingested, and one whose event was already
// delivered adds nothing: the dedup key is source_adapter and source_event_id,
// which are in the bytes the file name vouches for (Fibery #4308).
func TestKilledWriterCaptureIsIngestedOnce(t *testing.T) {
	cfg := testConfig(t)
	store, err := db.Open(cfg.DBPath, "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	body := []byte(`{"schema_version":1,"project":"p","session_id":"s","source_adapter":"claude-code","source_event_id":"e","event_type":"note","payload":{}}`)
	for _, ms := range []int{1, 1, 2} { // the same file twice, then the same event under another stamp
		p := filepath.Join(cfg.Queue.Pending, fmt.Sprintf(".%d-claude-code-%x.json.tmp", ms, sha256.Sum256(body)))
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-time.Hour)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		New(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil))).RunOnce(t.Context())
		if n := count(t, store, cfg.DBPath, `SELECT count(*) FROM events`); n != 1 {
			t.Fatalf("%d events, want 1", n)
		}
		for _, dir := range []string{cfg.Queue.Pending, cfg.Queue.Inflight, cfg.Queue.Failed} {
			if names := rawNames(t, dir); len(names) != 0 {
				t.Fatalf("%s holds %v", dir, names)
			}
		}
	}
}
