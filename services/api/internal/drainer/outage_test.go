// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package drainer

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"memoire/services/api/internal/config"
	"memoire/services/api/internal/db"
	"memoire/services/api/internal/pgtest"
)

// flakyStore is a real store whose Ingest first asks refuse.
type flakyStore struct {
	*db.Store
	refuse func(ctx context.Context, sourceEventID string) error
	asked  []string
}

func (s *flakyStore) Ingest(ctx context.Context, in db.EventInput) (db.IngestResult, error) {
	s.asked = append(s.asked, in.SourceEventID)
	if err := s.refuse(ctx, in.SourceEventID); err != nil {
		return db.IngestResult{}, err
	}
	return s.Store.Ingest(ctx, in)
}

func flakyDrainer(t *testing.T, ids ...string) (Drainer, *flakyStore, config.Config) {
	t.Helper()
	cfg := testConfig(t)
	store, err := db.Open(cfg.DBPath, "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	queueEvents(t, cfg, ids...)
	d := New(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	flaky := &flakyStore{Store: store}
	d.store = flaky
	return d, flaky, cfg
}

func queueEvents(t *testing.T, cfg config.Config, ids ...string) {
	t.Helper()
	for _, id := range ids {
		writeQueueFile(t, filepath.Join(cfg.Queue.Pending, id+".json"), db.EventInput{
			SchemaVersion: 1, Project: "p", SessionID: "s", SourceAdapter: "a", SourceEventID: id, EventType: "note", Payload: []byte(`{}`),
		})
	}
}

// elapse makes every wait of the drainer be over.
func elapse(d Drainer) {
	d.state.resume = time.Time{}
	for name, r := range d.state.retries {
		r.due = time.Time{}
		d.state.retries[name] = r
	}
}

func wantQueue(t *testing.T, cfg config.Config, when string, pending, failed []string) {
	t.Helper()
	for _, c := range []struct {
		dir  string
		want []string
	}{{cfg.Queue.Pending, pending}, {cfg.Queue.Inflight, nil}, {cfg.Queue.Failed, failed}} {
		if got := rawNames(t, c.dir); !slices.Equal(got, c.want) {
			t.Fatalf("%s: %s holds %v, want %v", when, filepath.Base(c.dir), got, c.want)
		}
	}
}

// While the database is away the events wait in the queue, one is tried per
// cycle, and the cycles get further apart up to a ceiling (Fibery #4310).
func TestOutageKeepsEventsAndBacksOff(t *testing.T) {
	d, store, cfg := flakyDrainer(t, "a", "b", "c")
	all := []string{"a.json", "b.json", "c.json"}
	down := true
	store.refuse = func(context.Context, string) error {
		if down {
			return fmt.Errorf("begin: %w", &pgconn.PgError{Code: "57P03", Message: "the database system is starting up"})
		}
		return nil
	}
	for i, want := range []time.Duration{2, 4, 8, 16, 32, 60, 60} {
		elapse(d)
		start := time.Now()
		d.drain(t.Context())
		d.drain(t.Context()) // inside the wait: nothing is tried
		if len(store.asked) != i+1 {
			t.Fatalf("cycle %d: %d attempts in all, want one per cycle", i+1, len(store.asked))
		}
		if wait := d.state.resume.Sub(start).Round(time.Second); wait != want*time.Second {
			t.Fatalf("cycle %d: the next one is in %v, want %v", i+1, wait, want*time.Second)
		}
		wantQueue(t, cfg, "during the outage", all, nil)
	}
	down = false
	elapse(d)
	d.drain(t.Context())
	wantQueue(t, cfg, "after the outage", nil, nil)
	if n := count(t, store.Store, cfg.DBPath, `SELECT count(*) FROM events`); n != 3 || d.state.failures != 0 || len(d.state.retries) != 0 {
		t.Fatalf("%d events stored, want 3; state %+v", n, *d.state)
	}
}

// Only the event the store refuses for its content goes to failed/.
func TestRefusedContentFailsAlone(t *testing.T) {
	d, store, cfg := flakyDrainer(t, "a", "b", "c")
	store.refuse = func(_ context.Context, id string) error {
		if id == "b" {
			return &pgconn.PgError{Code: "22P05", Message: "unsupported Unicode escape sequence"}
		}
		return nil
	}
	d.drain(t.Context())
	wantQueue(t, cfg, "after one cycle", nil, []string{"b.json", "b.json.error.json"})
}

// An event that alone meets a server error (its statement runs out of time, say)
// is kept, and the queue goes on without it.
func TestItemThatKeepsFailingDoesNotBlockTheQueue(t *testing.T) {
	d, store, cfg := flakyDrainer(t, "a", "b")
	store.refuse = func(_ context.Context, id string) error {
		if id == "a" {
			return &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}
		}
		return nil
	}
	d.drain(t.Context())
	wantQueue(t, cfg, "first cycle", []string{"a.json", "b.json"}, nil)
	queueEvents(t, cfg, "c")
	elapse(d)
	d.drain(t.Context())
	wantQueue(t, cfg, "second cycle", []string{"a.json"}, nil)
	if want := []string{"a", "b", "c", "a"}; !slices.Equal(store.asked, want) {
		t.Fatalf("tried %v, want %v", store.asked, want)
	}
}

// A stop of this process in the middle of an ingest is no fault of the event.
func TestShutdownKeepsTheEvent(t *testing.T) {
	d, store, cfg := flakyDrainer(t, "a", "b")
	ctx, stop := context.WithCancel(t.Context())
	store.refuse = func(ctx context.Context, _ string) error { stop(); return ctx.Err() }
	d.drain(ctx)
	wantQueue(t, cfg, "after the stop", []string{"a.json", "b.json"}, nil)
	if d.state.failures != 0 {
		t.Fatal("a stop counts as a failure of the store")
	}
}

// The raw copy failing (a full or read-only disk) says nothing about the event.
func TestRawCopyFailureKeepsTheEvent(t *testing.T) {
	d, store, cfg := flakyDrainer(t, "a")
	store.refuse = func(context.Context, string) error { return nil }
	if err := os.RemoveAll(cfg.Raw); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Raw, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.drain(t.Context())
	wantQueue(t, cfg, "without raw/", []string{"a.json"}, nil)
	if err := os.Remove(cfg.Raw); err != nil {
		t.Fatal(err)
	}
	elapse(d)
	d.drain(t.Context())
	wantQueue(t, cfg, "with raw/ back", nil, nil)
}

// proxy forwards TCP to a server until it is cut.
type proxy struct {
	addr, target string
	mu           sync.Mutex
	ln           net.Listener
	conns        []net.Conn
}

func (p *proxy) up(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.ln, p.addr = ln, ln.Addr().String()
	p.mu.Unlock()
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", p.target)
			if err != nil {
				_ = in.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, in, out)
			p.mu.Unlock()
			for _, pair := range [][2]net.Conn{{in, out}, {out, in}} {
				go func() { _, _ = io.Copy(pair[0], pair[1]); _ = pair[0].Close() }()
			}
		}
	}()
}

func (p *proxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.ln.Close()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

// The same against a real PostgreSQL: its connections cut and refused, its
// backends terminated, a server that only reads, and then a refused content.
func TestPostgresOutageKeepsEvents(t *testing.T) {
	direct := pgtest.Database(t)
	u, err := url.Parse(direct)
	if err != nil {
		t.Fatal("the test DSN is not a URL")
	}
	admin, err := sql.Open("pgx", direct)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := u.Path[1:]
	exec := func(q string) {
		t.Helper()
		// The setting under test applies to this connection too.
		if _, err := admin.Exec(`SET default_transaction_read_only = off`); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	admin.SetMaxOpenConns(1)
	p := &proxy{addr: "127.0.0.1:0", target: u.Host}
	p.up(t)
	t.Cleanup(p.cut)
	u.Host = p.addr

	cfg := testConfig(t)
	store, err := db.Open(u.String(), "../../../../schema-pg")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var log bytes.Buffer
	d := New(cfg, store, slog.New(slog.NewTextHandler(&log, nil)))
	terminate := `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()`

	queueEvents(t, cfg, "a", "b", "c")
	p.cut()
	d.drain(t.Context())
	wantQueue(t, cfg, "connection refused", []string{"a.json", "b.json", "c.json"}, nil)

	p.up(t)
	exec(`ALTER DATABASE ` + name + ` SET default_transaction_read_only = on`)
	exec(terminate)
	elapse(d)
	d.drain(t.Context())
	wantQueue(t, cfg, "read-only server", []string{"a.json", "b.json", "c.json"}, nil)
	if !strings.Contains(log.String(), "SQLSTATE 25006") {
		t.Fatalf("the read-only server was not what refused:\n%s", log.String())
	}

	exec(`ALTER DATABASE ` + name + ` RESET default_transaction_read_only`)
	exec(terminate)
	for range 3 { // a pooled connection can still be a terminated one
		elapse(d)
		d.drain(t.Context())
	}
	wantQueue(t, cfg, "server back", nil, nil)

	writeQueueFile(t, filepath.Join(cfg.Queue.Pending, "bad.json"), db.EventInput{
		SchemaVersion: 1, Project: "p", SessionID: "s", SourceAdapter: "a", SourceEventID: "bad\x00", EventType: "note", Payload: []byte(`{}`),
	})
	d.drain(t.Context())
	wantQueue(t, cfg, "refused content", nil, []string{"bad.json", "bad.json.error.json"})
	var n int
	if err := admin.QueryRow(`SELECT count(*) FROM events`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("%d events stored (%v), want 3", n, err)
	}
}
