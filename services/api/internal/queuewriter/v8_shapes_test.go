// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Michel Tomas

package queuewriter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"memoire/services/api/internal/db"
	"memoire/services/api/internal/redact/redacttest"
)

// Each shape redact-v8 added is masked before the pending file exists, in the
// text, the payload and the metadata, by the queue writer.
func TestWriteMasksV8Shapes(t *testing.T) {
	cfg := testConfig(t)
	cfg.RedactionEnabled = true
	for _, s := range redacttest.V8Shapes() {
		t.Run(s.Rule, func(t *testing.T) {
			body := mustJSON(t, map[string]string{"note": "saw " + s.Value + " here"})
			res, err := Write(context.Background(), cfg, db.EventInput{
				Project: "memoire-test", SessionID: "v8", SourceAdapter: "manual", EventType: "note",
				Text: "saw " + s.Value + " here", Payload: body, Metadata: body,
			})
			if err != nil {
				t.Fatal(err)
			}
			assertMasked(t, res.Path, s, 3)
		})
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func assertMasked(t *testing.T, path string, s redacttest.Shape, markers int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), s.Value) || strings.Contains(string(b), "SyntheticFiller") {
		t.Fatalf("%s: the value, or a part of it, reached the pending file", s.Rule)
	}
	if got := strings.Count(string(b), "[REDACTED:"+s.Rule+":"); got != markers {
		t.Fatalf("%s: %d markers, want %d:\n%s", s.Rule, got, markers, b)
	}
}

// The core refuses a key file that group or others can read. The write fails
// and the key keeps its bytes: a replaced key would break marker correlation.
func TestPermissiveRedactionKeyFailsTheWriteAndIsKept(t *testing.T) {
	cfg := testConfig(t)
	cfg.RedactionEnabled = true
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(cfg.Home, "redaction-key")
	key := strings.Repeat("k", 32)
	if err := os.WriteFile(keyPath, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keyPath, 0o660); err != nil {
		t.Fatal(err)
	}
	in := db.EventInput{Project: "memoire-test", SessionID: "permkey", SourceAdapter: "manual", EventType: "note", Text: "plain"}
	if _, err := Write(context.Background(), cfg, in); err == nil || !strings.Contains(err.Error(), "redaction key") {
		t.Fatalf("want a redaction-key error, got %v", err)
	}
	if n := pendingCount(t, cfg.Queue.Pending); n != 0 {
		t.Fatalf("%d pending file(s) written with a refused key", n)
	}
	if b, err := os.ReadFile(keyPath); err != nil || string(b) != key {
		t.Fatalf("the refused key was replaced (err %v)", err)
	}
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Write(context.Background(), cfg, in); err != nil {
		t.Fatalf("the same key at mode 0600 must work: %v", err)
	}
}
