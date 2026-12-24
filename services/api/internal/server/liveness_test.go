// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"memoire/services/api/internal/config"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// assertLive requires the whole liveness contract from one tokenless GET. The
// deadline is far below every store and probe budget in the server (3 s and
// 5 s), so an answer that waited for either fails here.
func assertLive(t *testing.T, handler http.Handler, state string) {
	t.Helper()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/liveness", nil))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: liveness did not answer within 2s", state)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: liveness status = %d, want 200 body=%s", state, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("%s: liveness Content-Type = %q, want application/json", state, ct)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: liveness body is not JSON: %v\nbody: %s", state, err, rec.Body.String())
	}
	if len(body) != 1 || body["status"] != "ok" {
		t.Fatalf("%s: liveness body = %v, want exactly {\"status\":\"ok\"}", state, body)
	}
}

func TestLivenessIsUnauthenticatedGetOnly(t *testing.T) {
	cfg, store := newReadinessEnv(t)
	handler := New(cfg, store, discardLogger())
	assertLive(t, handler, "healthy")

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		assertStatus(t, handler, method, "/v1/liveness", "", "", http.StatusMethodNotAllowed)
	}
	// The exemption is exactly this path.
	for _, path := range []string{"/v1/liveness/", "/v1/liveness/x"} {
		assertStatus(t, handler, http.MethodGet, path, "", "", http.StatusUnauthorized)
	}
}

// A nil store panics on any use, and an empty config names no directory, so a
// 200 here proves the route makes no store call at all, middleware included.
// The health and readiness probes are the control: both must hit the tripwire.
func TestLivenessNeverCallsTheStore(t *testing.T) {
	handler := New(config.Config{}, nil, discardLogger())
	for _, path := range []string{"/v1/health", "/v1/readiness"} {
		assertStatus(t, handler, http.MethodGet, path, "", "", http.StatusInternalServerError)
	}
	assertLive(t, handler, "nil store")
}

func TestLivenessSurvivesClosedStoreAndBrokenQueue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		queue func(t *testing.T, cfg config.Config)
	}{
		{"missing", func(t *testing.T, cfg config.Config) {
			if err := os.RemoveAll(cfg.Queue.Root); err != nil {
				t.Fatal(err)
			}
		}},
		{"unreadable", func(t *testing.T, cfg config.Config) {
			for _, dir := range []string{cfg.Queue.Pending, cfg.Queue.Failed} {
				if err := os.Chmod(dir, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, store := newReadinessEnv(t)
			handler := New(cfg, store, discardLogger())
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			tc.queue(t, cfg)
			assertStatus(t, handler, http.MethodGet, "/v1/readiness", "", "", http.StatusServiceUnavailable)
			assertLive(t, handler, "closed store, "+tc.name+" queue")
		})
	}
}

// The production failure: every read connection is held by a query that does
// not finish. Liveness must still answer at once.
func TestLivenessAnswersWhileTheReadPoolIsSaturated(t *testing.T) {
	cfg, store := newReadinessEnv(t)
	handler := New(cfg, store, discardLogger())

	// Replace both tables the stats query counts with endless views, so each
	// Stats call holds its read connection until its context ends.
	raw, err := sql.Open("sqlite3", cfg.DBPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, table := range []string{"events", "observations"} {
		if _, err := raw.Exec(`ALTER TABLE ` + table + ` RENAME TO ` + table + `_real;
			CREATE VIEW ` + table + ` AS WITH RECURSIVE n(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM n)
			SELECT id, NULL AS deleted_at_epoch, 0 AS received_at_epoch FROM n`); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	for range 8 { // twice the SQLite read pool
		wg.Go(func() { _, _ = store.Stats(ctx, cfg.DBPath) })
	}
	saturated := false
	for range 50 {
		pingCtx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
		err := store.Ping(pingCtx)
		stop()
		if errors.Is(err, context.DeadlineExceeded) {
			saturated = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !saturated {
		t.Fatal("fixture: the read pool never saturated")
	}
	assertLive(t, handler, "saturated read pool")
	// Still saturated, so the answer above did not come from a freed pool.
	pingCtx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if err := store.Ping(pingCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fixture: the read pool was free again after the probe: %v", err)
	}
}
