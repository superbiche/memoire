// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Michel Tomas

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"memoire/services/api/internal/redact/redacttest"
)

// Each shape redact-v8 added is masked by the hub's own filter when a client
// that did not filter it posts it to /v1/events or /v1/events/batch.
func TestHTTPIngestMasksV8Shapes(t *testing.T) {
	_, store, cfg := testServerWithConfig(t, "secret-token")
	cfg.RedactionEnabled = true
	handler := New(cfg, store, nil)
	for _, s := range redacttest.V8Shapes() {
		t.Run(s.Rule, func(t *testing.T) {
			event := map[string]any{
				"schema_version": 1, "project": "memoire-test", "session_id": "v8", "source_adapter": "http-test",
				"event_type": "note", "text": "saw " + s.Value + " here", "payload": map[string]string{"note": s.Value},
			}
			for path, body := range map[string]any{
				"/v1/events":       event,
				"/v1/events/batch": map[string]any{"events": []any{event}},
			} {
				b, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(b)))
				req.Header.Set("Authorization", "Bearer secret-token")
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusAccepted {
					t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body.String())
				}
				files, err := filepath.Glob(filepath.Join(cfg.Queue.Pending, "*.json"))
				if err != nil || len(files) != 1 {
					t.Fatalf("%s: %d pending files, err %v; want 1", path, len(files), err)
				}
				got, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(got), "SyntheticFiller") {
					t.Fatalf("%s: the value, or a part of it, reached the queue", path)
				}
				if n := strings.Count(string(got), "[REDACTED:"+s.Rule+":"); n != 2 {
					t.Fatalf("%s: %d markers, want 2:\n%s", path, n, got)
				}
				if err := os.Remove(files[0]); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
