// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"memoire/services/api/internal/config"
	"memoire/services/api/internal/db"
)

func testProbe(logs *bytes.Buffer, now func() time.Time, search func(context.Context) error) *searchProbe {
	return &searchProbe{
		now:     now,
		timeout: searchProbeTimeout,
		search:  search,
		engine:  func() string { return "bm25" },
		logger:  slog.New(slog.NewTextHandler(logs, nil)),
	}
}

// Inside the TTL the verdict comes from the cache, success and failure alike;
// past it the search runs again, so both a break and a recovery show up.
func TestSearchProbeTTL(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var logs bytes.Buffer
	var err error
	calls := 0
	p := testProbe(&logs, func() time.Time { return now }, func(ctx context.Context) error {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Error("probe search carries no deadline")
		}
		return err
	})
	check := func(step string, wantOK bool, wantCalls int) {
		t.Helper()
		if got := p.healthy(); got != wantOK || calls != wantCalls {
			t.Fatalf("%s: healthy=%v calls=%d, want %v/%d", step, got, calls, wantOK, wantCalls)
		}
	}

	check("first", true, 1)
	err = &pgconn.PgError{Code: "XX000", Message: "unrecognized node type: -1"}
	now = now.Add(searchProbeTTL - time.Second)
	check("inside TTL", true, 1)
	now = now.Add(time.Second)
	check("TTL passed, search broken", false, 2)
	now = now.Add(searchProbeTTL - time.Second)
	check("failure cached", false, 2)

	out := logs.String()
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("want one log line per failed probe, got %q", out)
	}
	for _, want := range []string{"level=ERROR", "search probe failed", "engine=bm25", "sqlstate=XX000", "unrecognized node type"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log line missing %q: %s", want, out)
		}
	}

	err = nil
	now = now.Add(time.Second)
	check("recovered", true, 3)
}

// A search that hangs costs at most the probe's own budget and reads as failed.
func TestSearchProbeTimeout(t *testing.T) {
	var logs bytes.Buffer
	p := testProbe(&logs, time.Now, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	p.timeout = 20 * time.Millisecond
	if p.healthy() {
		t.Fatal("a search past its deadline must read as failed")
	}
	if !strings.Contains(logs.String(), "deadline exceeded") {
		t.Fatalf("timeout not logged: %q", logs.String())
	}
}

func probeTestHandler(t *testing.T) (Handler, *db.Store) {
	t.Helper()
	store, err := db.Open(t.TempDir()+"/memoire.db", "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return New(config.Config{}, store, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))), store
}

// Concurrent scrapes that all find the caches cold share one probe search.
func TestConcurrentScrapesRunOneProbe(t *testing.T) {
	h, _ := probeTestHandler(t)
	var calls atomic.Int32
	h.probe.search = func(context.Context) error {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		return nil
	}
	const scrapes = 32
	start := make(chan struct{})
	bodies := make([]string, scrapes)
	var wg sync.WaitGroup
	for i := range scrapes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				// The probe's own lock, not only the body cache's.
				h.probe.healthy()
			}
			rec := httptest.NewRecorder()
			h.Metrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			bodies[i] = rec.Body.String()
		}()
	}
	close(start)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d concurrent scrapes ran %d probe searches, want 1", scrapes, n)
	}
	for i, b := range bodies {
		if !strings.Contains(b, "memoire_search_probe_ok 1\n") {
			t.Fatalf("scrape %d lacks a healthy probe:\n%s", i, b)
		}
	}
}

// A re-render of the exposition (body TTL passed) inside the probe TTL reuses
// the cached verdict.
func TestProbeOutlivesTheBodyCache(t *testing.T) {
	h, _ := probeTestHandler(t)
	now := time.Unix(1_800_000_000, 0)
	h.metrics.now = func() time.Time { return now }
	h.probe.now = h.metrics.now
	calls := 0
	h.probe.search = func(context.Context) error { calls++; return fmt.Errorf("probe %d", calls) }
	scrape := func() {
		h.Metrics(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
	}
	scrape()
	now = now.Add(metricsBodyTTL)
	scrape()
	if calls != 1 {
		t.Fatalf("body re-render ran the probe again (%d searches)", calls)
	}
	now = now.Add(searchProbeTTL)
	scrape()
	if calls != 2 {
		t.Fatalf("probe not refreshed after its TTL (%d searches)", calls)
	}
}

// The probe's production search runs against the real store: a closed store is
// a failure, not a panic or a stale pass, and it does not count as a read.
func TestProbeOnTheRealStore(t *testing.T) {
	h, store := probeTestHandler(t)
	if err := h.probe.search(t.Context()); err != nil {
		t.Fatalf("probe on an empty store: %v", err)
	}
	h.Metrics(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if n := h.reads.requests[readSearch][rawIncluded].Load() + h.reads.requests[readSearch][rawExcluded].Load(); n != 0 {
		t.Fatalf("the probe counted as %d search reads", n)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.probe.search(t.Context()); err == nil || errors.Is(err, db.ErrInvalidQuery) {
		t.Fatalf("probe on a closed store = %v, want a store fault", err)
	}
}
