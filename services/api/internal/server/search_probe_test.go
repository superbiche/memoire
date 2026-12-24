// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"memoire/services/api/internal/config"
	"memoire/services/api/internal/db"
)

func probeServer(t *testing.T) (http.Handler, *db.Store, config.Config, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	cfg := config.Config{
		Home:      home,
		DBPath:    filepath.Join(home, "memoire.db"),
		SchemaDir: "../../../../schema",
	}
	store, err := db.Open(cfg.DBPath, cfg.SchemaDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var logs bytes.Buffer
	return New(cfg, store, slog.New(slog.NewTextHandler(&logs, nil))), store, cfg, &logs
}

func scrapeMetrics(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", rec.Code)
	}
	return rec.Body.String()
}

func TestMetricsSearchProbeHealthy(t *testing.T) {
	t.Run("empty store", func(t *testing.T) {
		h, _, _, logs := probeServer(t)
		body := scrapeMetrics(t, h)
		for _, want := range []string{"# TYPE memoire_search_probe_ok gauge\n", "memoire_search_probe_ok 1\n"} {
			if !strings.Contains(body, want) {
				t.Fatalf("missing %q in:\n%s", want, body)
			}
		}
		if logs.Len() != 0 {
			t.Fatalf("healthy probe logged: %s", logs)
		}
	})
	t.Run("store with a matching event", func(t *testing.T) {
		h, store, _, _ := probeServer(t)
		if _, err := store.Ingest(t.Context(), db.EventInput{
			SchemaVersion: 1, Project: "private-project", SessionID: "s", SourceAdapter: "a", SourceEventID: "e",
			EventType: "note", Payload: json.RawMessage(`{}`), Text: "memoire private-needle",
			OccurredAtEpoch: 1_800_000_000, ReceivedAtEpoch: 1_800_000_000,
		}); err != nil {
			t.Fatal(err)
		}
		body := scrapeMetrics(t, h)
		if !strings.Contains(body, "memoire_search_probe_ok 1\n") {
			t.Fatalf("probe not healthy:\n%s", body)
		}
		for _, absent := range []string{"private-needle", "private-project"} {
			if strings.Contains(body, absent) {
				t.Fatalf("metrics body carries stored text %q", absent)
			}
		}
	})
}

// The database answers and only the full-text index is gone: the case neither
// readiness nor a failed-search counter shows on an idle hub.
func TestMetricsSearchProbeBrokenIndex(t *testing.T) {
	h, store, cfg, logs := probeServer(t)
	conn, err := sql.Open("sqlite3", cfg.DBPath+"?_busy_timeout=5000&_journal_mode=WAL")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`DROP TABLE observations_fts`); err != nil {
		t.Fatal(err)
	}
	if err := store.Ping(t.Context()); err != nil {
		t.Fatalf("store must still answer: %v", err)
	}
	for range 2 {
		body := scrapeMetrics(t, h)
		for _, want := range []string{"memoire_search_probe_ok 0\n", "memoire_queue_depth 0\n", "memoire_search_engine_info{engine=\"fts5\"} 1\n"} {
			if !strings.Contains(body, want) {
				t.Fatalf("missing %q in:\n%s", want, body)
			}
		}
		if strings.Contains(body, "observations_fts") {
			t.Fatal("the store error crossed the unauthenticated surface")
		}
	}
	if out := logs.String(); strings.Count(out, "search probe failed") != 1 || !strings.Contains(out, "observations_fts") {
		t.Fatalf("want one log line naming the failure, got %q", out)
	}
}

// A credential lookup the store cannot answer is a 500 with one log line. The
// token is in neither, whichever way it was presented.
func TestAuthStoreFailureIsLogged(t *testing.T) {
	const token = "operator-secret-token"
	for _, tc := range []struct {
		name, target, header, source string
	}{
		{"bearer", "/v1/stats", "Bearer " + token, "authorization"},
		{"query", "/v1/stats?token=" + token, "", "query"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, _, logs := probeServer(t)
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, tc.target, nil)
			r.Header.Set("X-Request-ID", "req-1")
			if tc.header != "" {
				r.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusInternalServerError || strings.TrimSpace(rec.Body.String()) != "authentication failed" {
				t.Fatalf("response = %d %q", rec.Code, rec.Body)
			}
			out := logs.String()
			if strings.Count(out, "\n") != 1 {
				t.Fatalf("want one log line, got %q", out)
			}
			for _, want := range []string{"level=ERROR", "authentication lookup failed", "request_id=req-1", `route="GET /v1/stats"`, "source=" + tc.source, "closed"} {
				if !strings.Contains(out, want) {
					t.Fatalf("log line missing %q: %s", want, out)
				}
			}
			for _, secret := range []string{token, db.TokenHash(token)} {
				if strings.Contains(out, secret) {
					t.Fatalf("log line carries the credential: %s", out)
				}
			}
		})
	}
	t.Run("rejected token stays silent", func(t *testing.T) {
		h, _, _, logs := probeServer(t)
		r := httptest.NewRequest(http.MethodGet, "/v1/stats", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized || logs.Len() != 0 {
			t.Fatalf("response = %d, logs = %q", rec.Code, logs)
		}
	})
}
