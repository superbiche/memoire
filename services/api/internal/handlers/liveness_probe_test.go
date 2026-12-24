// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The search probe holds its lock, and the /metrics body lock, for as long as
// its search runs. Liveness has to answer meanwhile, or a hung index would
// restart the pod.
func TestLivenessAnswersWhileAScrapeIsStuckInTheSearchProbe(t *testing.T) {
	h, _ := probeTestHandler(t)
	entered, release := make(chan struct{}), make(chan struct{})
	h.probe.search = func(context.Context) error {
		close(entered)
		<-release
		return nil
	}
	scraped := make(chan struct{})
	go func() {
		defer close(scraped)
		h.Metrics(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
	}()
	defer func() { close(release); <-scraped }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("fixture: the scrape never reached the search probe")
	}

	rec := httptest.NewRecorder()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		h.Liveness(rec, httptest.NewRequest(http.MethodGet, "/v1/liveness", nil))
	}()
	select {
	case <-answered:
	case <-time.After(2 * time.Second):
		t.Fatal("liveness waited for the search probe")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("liveness status = %d, want 200", rec.Code)
	}
}
