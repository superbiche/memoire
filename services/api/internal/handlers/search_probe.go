// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package handlers

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"memoire/services/api/internal/db"
)

// The search probe answers "would a search work right now?" on /metrics
// without waiting for one: real search traffic is a few requests a day, so an
// alert on failed searches stays silent for hours after the index breaks.
//
// /metrics is unauthenticated, so the probe's cost is bounded the same way as
// the other cached families: one search per searchProbeTTL whatever the
// scrape rate, success and failure cached alike, under the probe's own
// deadline and never a scraper's context.
const (
	searchProbeTTL     = time.Minute
	searchProbeTimeout = 5 * time.Second

	// searchProbeQuery is an ordinary word, so that on a store with content
	// the probe also scores and renders a hit instead of only planning the
	// query. It is compiled in: no stored or caller-supplied text is involved.
	searchProbeQuery = "memoire"
)

type searchProbe struct {
	now     func() time.Time
	timeout time.Duration
	search  func(context.Context) error
	engine  func() string
	logger  *slog.Logger

	mu      sync.Mutex
	expires time.Time
	ok      bool
}

func newSearchProbe(store *db.Store, logger *slog.Logger) *searchProbe {
	return &searchProbe{
		now:     time.Now,
		timeout: searchProbeTimeout,
		search: func(ctx context.Context) error {
			// The filter GET /v1/search builds for a bare query, so the probe
			// runs the query shape callers get. Hybrid is forced off: the
			// probe is about the lexical index and must not call the
			// embedding service.
			hybrid := false
			_, err := store.SearchWithFilter(ctx, searchProbeQuery, db.ObservationFilter{Kind: "raw", Limit: 1, Hybrid: &hybrid})
			return err
		},
		engine: store.SearchEngine,
		logger: logger,
	}
}

// healthy returns the cached verdict, running the search when the TTL has
// passed. The mutex is held across the search, so concurrent callers wait for
// one probe instead of each starting their own. No hits is healthy: an empty
// store has a working index. Each failed probe writes one log line, so at most
// one per TTL.
func (p *searchProbe) healthy() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.now().Before(p.expires) {
		return p.ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	err := p.search(ctx)
	p.ok = err == nil
	p.expires = p.now().Add(searchProbeTTL)
	if err != nil {
		p.logger.Error("search probe failed",
			"engine", p.engine(),
			"sqlstate", sqlState(err),
			"error", truncate(err.Error(), maxLoggedErrorLen),
		)
	}
	return p.ok
}
