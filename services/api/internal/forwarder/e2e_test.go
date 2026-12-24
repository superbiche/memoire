// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package forwarder

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"memoire/services/api/internal/config"
	"memoire/services/api/internal/db"
	"memoire/services/api/internal/drainer"
	"memoire/services/api/internal/queuewriter"
	"memoire/services/api/internal/redact"
	"memoire/services/api/internal/server"
)

// The slice-3 round-1 review's sharpest missing test (finding 7): the unit
// suite proves the forwarder obeys a FAKE ack; this proves the ack is safe
// and idempotent across the ACTUAL hub pipeline — real server.New routing,
// real queuewriter.WriteBytes (redaction, hub-arrival stamping), real hub
// drainer ingest — including the crash-before-delete re-forward for both
// envelope shapes: with source_event_id (the memoire-queue path) and without
// (the direct-HTTP shape whose identity must come from the hub's
// original-bytes stamp).
func TestEndToEndForwardCustodyAndIdempotency(t *testing.T) {
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Real hub: API handler over a real store + schema.
	hubHome := t.TempDir()
	hubCfg := config.Config{
		Addr:      "127.0.0.1:0",
		Home:      hubHome,
		DBPath:    filepath.Join(hubHome, "memoire.db"),
		SchemaDir: "../../../../schema",
		TokenPath: filepath.Join(hubHome, "token"),
		Raw:       filepath.Join(hubHome, "raw"),
		Queue: config.QueuePaths{
			Root:     filepath.Join(hubHome, "queue"),
			Pending:  filepath.Join(hubHome, "queue", "pending"),
			Inflight: filepath.Join(hubHome, "queue", "inflight"),
			Failed:   filepath.Join(hubHome, "queue", "failed"),
			Log:      filepath.Join(hubHome, "log"),
		},
	}
	if err := hubCfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	hubStore, err := db.Open(hubCfg.DBPath, hubCfg.SchemaDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hubStore.Close() })
	if _, err := hubStore.EnsureLocalTokenCredential(ctx, "hub-secret"); err != nil {
		t.Fatal(err)
	}
	hub := httptest.NewServer(server.New(hubCfg, hubStore, quiet))
	defer hub.Close()

	// Client: local queue + forwarder pointed at the real hub.
	cfg := testConfig(t)
	cfg.ForwardURL = hub.URL + "/v1"
	if err := os.WriteFile(cfg.ForwardTokenPath, []byte("hub-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Shape 1: the memoire-queue path — source_event_id pre-filled.
	if _, err := queuewriter.Write(ctx, cfg, db.EventInput{
		SchemaVersion: 1,
		Project:       "e2e-remote",
		SessionID:     "e2e-session",
		SourceAdapter: "e2e-adapter",
		SourceEventID: "e2e-with-id",
		EventType:     "note",
		Payload:       json.RawMessage(`{"message":"alpha snowdrop"}`),
		Text:          "alpha snowdrop",
	}); err != nil {
		t.Fatal(err)
	}
	// Shape 2: direct-HTTP shape — no source_event_id on disk; identity must
	// come from the hub's original-bytes stamp.
	idless := []byte(`{"schema_version":1,"project":"e2e-remote","session_id":"e2e-session","source_adapter":"e2e-adapter","event_type":"note","payload":{"message":"beta glacier"},"text":"beta glacier"}`)
	if err := os.WriteFile(filepath.Join(cfg.Queue.Pending, "900-idless.json"), idless, 0o600); err != nil {
		t.Fatal(err)
	}

	// Snapshot pending bytes so the crash-before-delete can be replayed.
	type saved struct {
		name string
		body []byte
	}
	var snapshot []saved
	for _, e := range mustDir(t, cfg.Queue.Pending) {
		b, err := os.ReadFile(filepath.Join(cfg.Queue.Pending, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		snapshot = append(snapshot, saved{e.Name(), b})
	}
	if len(snapshot) != 2 {
		t.Fatalf("expected 2 pending items, got %d", len(snapshot))
	}

	forward := func() {
		f := newTestForwarder(t, cfg)
		f.ForwardOnce(ctx)
		if n := len(mustDir(t, cfg.Queue.Pending)); n != 0 {
			t.Fatalf("expected pending drained after acked forward, found %d", n)
		}
	}

	// First delivery, hub drains.
	forward()
	drainer.New(hubCfg, hubStore, quiet).RunOnce(ctx)

	// Crash-before-delete: the same files reappear locally and re-forward.
	for _, s := range snapshot {
		if err := os.WriteFile(filepath.Join(cfg.Queue.Pending, s.name), s.body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	forward()
	drainer.New(hubCfg, hubStore, quiet).RunOnce(ctx)

	// Both shapes must have collapsed to exactly one event each.
	for _, needle := range []string{"alpha snowdrop", "beta glacier"} {
		hits, err := hubStore.Search(ctx, needle, "e2e-remote", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 {
			t.Fatalf("re-forwarded %q must dedup to 1 event at the hub, got %d hits", needle, len(hits))
		}
	}
	// The id-less shape again, now alone and ending in a newline: the single
	// route must give it the identity the batch route gave it.
	if err := os.WriteFile(filepath.Join(cfg.Queue.Pending, "900-idless.json"), append(idless, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	forward()
	// A live Codex item and the catch-up reader's item for the same record.
	for _, live := range []bool{true, false} {
		cfg.QueueLive = live
		if _, err := queuewriter.Write(ctx, cfg, db.EventInput{
			SchemaVersion: 1, Project: "e2e-remote", SessionID: "e2e-session",
			SourceAdapter: "codex-cli", SourceEventID: "codex:t:1", EventType: "codex_item",
			Payload: json.RawMessage(`{}`), Text: "gamma harebell",
		}); err != nil {
			t.Fatal(err)
		}
	}
	forward()
	drainer.New(hubCfg, hubStore, quiet).RunOnce(ctx)
	for _, needle := range []string{"beta glacier", "gamma harebell"} {
		hits, err := hubStore.Search(ctx, needle, "e2e-remote", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 {
			t.Fatalf("%q must be one event at the hub, got %d hits", needle, len(hits))
		}
	}
	// Nothing may be stuck hub-side: every arrival either ingested or failed
	// loudly — and none failed.
	if n := len(mustDir(t, hubCfg.Queue.Failed)); n != 0 {
		t.Fatalf("hub failed queue must be empty, found %d", n)
	}
	if n := len(mustDir(t, hubCfg.Queue.Pending)); n != 0 {
		t.Fatalf("hub pending must be drained, found %d", n)
	}
	// Raw custody exists hub-side for the arrivals.
	if n := len(mustDir(t, hubCfg.Raw)); n < 2 {
		t.Fatalf("expected hub raw custody copies, found %d", n)
	}
}

// The real hub's per-index statuses drive the real forwarder: an event the
// redaction walk refuses is poison, one the hub cannot write is kept.
func TestEndToEndPerIndexRejections(t *testing.T) {
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	hubCfg := testConfig(t)
	hubCfg.SchemaDir = "../../../../schema"
	hubCfg.RedactionEnabled = true
	store, err := db.Open(hubCfg.DBPath, hubCfg.SchemaDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.EnsureLocalTokenCredential(ctx, "hub-token"); err != nil {
		t.Fatal(err)
	}
	hub := httptest.NewServer(server.New(hubCfg, store, quiet))
	defer hub.Close()

	cfg := testConfig(t)
	cfg.ForwardURL = hub.URL + "/v1"
	names := writeItems(t, cfg, 3)
	deep := `{"d":` + strings.Repeat("[", redact.MaxNesting+1) + strings.Repeat("]", redact.MaxNesting+1) + `}`
	writePending(t, cfg, names[1], deep)
	f := newTestForwarder(t, cfg)
	f.ForwardOnce(ctx)
	wantDirs(t, cfg, nil, []string{names[1]})
	if n := len(mustDir(t, hubCfg.Queue.Pending)); n != 2 {
		t.Fatalf("hub queued %d items, want 2", n)
	}

	// The same refusal for an item sent alone: poison too, not a wedged queue.
	alone := qname(5000, "codex-cli", 50)
	writePending(t, cfg, alone, deep)
	f.ForwardOnce(ctx)
	wantDirs(t, cfg, nil, []string{names[1], alone})

	// An unusable redaction key is the hub's problem, not the items'.
	if err := os.WriteFile(filepath.Join(hubCfg.Home, "redaction-key"), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept := writeItems(t, cfg, 3)
	f.ForwardOnce(ctx)
	wantDirs(t, cfg, kept, []string{names[1], alone})
	if f.status.ConsecutiveFailures != 1 {
		t.Fatalf("status = %+v", f.status)
	}
}

// Two local files with the same event, the same bytes even, are two items at
// the hub: each gets its own queue file and name, so deleting both is backed by
// two durable copies, and ingest makes them one event.
func TestEndToEndSameEventTwiceInOneBatch(t *testing.T) {
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	hubCfg := testConfig(t)
	hubCfg.SchemaDir = "../../../../schema"
	store, err := db.Open(hubCfg.DBPath, hubCfg.SchemaDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.EnsureLocalTokenCredential(ctx, "hub-token"); err != nil {
		t.Fatal(err)
	}
	hub := httptest.NewServer(server.New(hubCfg, store, quiet))
	defer hub.Close()

	cfg := testConfig(t)
	cfg.ForwardURL = hub.URL + "/v1"
	event := `{"schema_version":1,"project":"e2e-remote","session_id":"s","source_adapter":"codex-cli","source_event_id":"same","event_type":"note","payload":{},"text":"delta foxglove"}`
	const n = 20
	for i := range n {
		writePending(t, cfg, qname(1000+i, "codex-cli", i), event)
	}
	f := newTestForwarder(t, cfg)
	f.ForwardOnce(ctx)
	wantDirs(t, cfg, nil, nil)
	if f.status.ConsecutiveFailures != 0 || f.status.ForwardedTotal != n {
		t.Fatalf("status = %+v", f.status)
	}
	if got := len(mustDir(t, hubCfg.Queue.Pending)); got != n {
		t.Fatalf("hub holds %d files for %d deleted ones", got, n)
	}
	drainer.New(hubCfg, store, quiet).RunOnce(ctx)
	hits, err := store.Search(ctx, "delta foxglove", "e2e-remote", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("the event is stored %d times", len(hits))
	}
}
