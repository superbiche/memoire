// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The probe routes meet the logged credential lookup in the auth middleware. A
// lookup the store cannot answer is a 500 with a log line, so the exempt routes
// have to stay ahead of it even when the caller sends a token: otherwise a store
// outage would fail the liveness probe and restart the pod.
func TestProbeRoutesSkipTheCredentialLookupWhileTheStoreIsDown(t *testing.T) {
	const token = "operator-secret-token"
	h, store, _, logs := probeServer(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	get := func(target, header string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	presented := []struct{ name, query, header string }{
		{"no credential", "", ""},
		{"bearer", "", "Bearer " + token},
		{"query", "?token=" + token, ""},
	}

	for _, c := range presented {
		if rec := get("/v1/liveness"+c.query, c.header); rec.Code != http.StatusOK {
			t.Fatalf("liveness, %s: status = %d body=%s", c.name, rec.Code, rec.Body)
		}
	}
	if logs.Len() != 0 {
		t.Fatalf("liveness wrote to the log: %s", logs)
	}

	// The scrape still answers, and it is where the outage shows.
	for _, c := range presented {
		rec := get("/metrics"+c.query, c.header)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "memoire_search_probe_ok 0\n") {
			t.Fatalf("metrics, %s: status = %d body=%s", c.name, rec.Code, rec.Body)
		}
	}
	if strings.Contains(logs.String(), "authentication lookup failed") {
		t.Fatalf("an exempt route looked the credential up: %s", logs)
	}

	// Control: the same token on an authenticated route does reach the lookup.
	if rec := get("/v1/stats", "Bearer "+token); rec.Code != http.StatusInternalServerError {
		t.Fatalf("stats status = %d, want 500", rec.Code)
	}
	if out := logs.String(); strings.Count(out, "authentication lookup failed") != 1 || strings.Contains(out, token) {
		t.Fatalf("want one lookup line without the token, got %q", out)
	}
}
