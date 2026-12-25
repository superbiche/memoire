// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package forwarder

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"memoire/services/api/internal/config"
)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	home := t.TempDir()
	cfg := config.Config{
		Home:             home,
		DBPath:           filepath.Join(home, "memoire.db"),
		TokenPath:        filepath.Join(home, "token"),
		Raw:              filepath.Join(home, "raw"),
		ForwardTokenPath: filepath.Join(home, "forward-token"),
		Queue: config.QueuePaths{
			Root:     filepath.Join(home, "queue"),
			Pending:  filepath.Join(home, "queue", "pending"),
			Inflight: filepath.Join(home, "queue", "inflight"),
			Failed:   filepath.Join(home, "queue", "failed"),
			Log:      filepath.Join(home, "log"),
		},
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ForwardTokenPath, []byte("hub-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newTestForwarder(t *testing.T, cfg config.Config) *Forwarder {
	t.Helper()
	f, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func writePending(t *testing.T, cfg config.Config, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cfg.Queue.Pending, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// envelopes returns the envelopes of one forwarder request, whichever route it
// used, and whether it was the batch route.
func envelopes(t *testing.T, r *http.Request) ([]string, bool) {
	t.Helper()
	b, _ := io.ReadAll(r.Body)
	switch r.Method + " " + r.URL.Path {
	case "POST /v1/events":
		return []string{string(b)}, false
	case "POST /v1/events/batch":
		var body struct {
			Events []json.RawMessage `json:"events"`
		}
		if err := json.Unmarshal(b, &body); err != nil {
			t.Errorf("batch body is not JSON: %v", err)
		}
		out := make([]string, len(body.Events))
		for i, e := range body.Events {
			out[i] = string(e)
		}
		return out, true
	}
	t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	return nil, false
}

// ack answers 202 for n envelopes the way the hub does; rejected entries take
// the place of queued names.
func ack(w http.ResponseWriter, batch bool, n int, rejected ...map[string]any) {
	w.WriteHeader(http.StatusAccepted)
	if !batch {
		_ = json.NewEncoder(w).Encode(map[string]any{"queued": true, "queue_id": "hub-file.json"})
		return
	}
	queued := make([]string, n-len(rejected))
	for i := range queued {
		queued[i] = fmt.Sprintf("hub-file-%d.json", i)
	}
	if rejected == nil {
		rejected = []map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"queued": queued, "rejected": rejected})
}

func ackHub(t *testing.T, record *[]string, auths *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		events, batch := envelopes(t, r)
		if record != nil {
			*record = append(*record, events...)
		}
		if auths != nil {
			*auths = append(*auths, r.Header.Get("Authorization"))
		}
		ack(w, batch, len(events))
	}))
}

func TestForwardDeletesLocalOnlyOnAck(t *testing.T) {
	cfg := testConfig(t)
	var bodies []string
	var auths []string
	hub := ackHub(t, &bodies, &auths)
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	writePending(t, cfg, "001-a.json", `{"schema_version":1,"project":"p","payload":{}}`)
	writePending(t, cfg, "002-b.json", `{"schema_version":1,"project":"p","payload":{"n":2}}`)

	f := newTestForwarder(t, cfg)
	f.ForwardOnce(context.Background())

	if len(bodies) != 2 {
		t.Fatalf("expected 2 forwarded envelopes, got %d", len(bodies))
	}
	if bodies[0] != `{"schema_version":1,"project":"p","payload":{}}` {
		t.Fatalf("first body altered in flight: %s", bodies[0])
	}
	for _, a := range auths {
		if a != "Bearer hub-token" {
			t.Fatalf("expected hub bearer token, got %q", a)
		}
	}
	for _, dir := range []string{cfg.Queue.Pending, cfg.Queue.Inflight, cfg.Queue.Failed} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected %s empty after acked forward, found %d entries", dir, len(entries))
		}
	}

	var st Status
	b, err := os.ReadFile(StatusPath(cfg))
	if err != nil {
		t.Fatalf("expected status file: %v", err)
	}
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if st.ForwardedTotal != 2 || st.ConsecutiveFailures != 0 || st.LastSuccessEpoch == 0 {
		t.Fatalf("unexpected status after success: %+v", st)
	}
}

func TestSystemicFailureKeepsItemPendingAndStopsCycle(t *testing.T) {
	cfg := testConfig(t)
	calls := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	writePending(t, cfg, "001-a.json", `{"a":1}`)
	writePending(t, cfg, "002-b.json", `{"b":2}`)

	f := newTestForwarder(t, cfg)
	f.ForwardOnce(context.Background())

	if calls != 1 {
		t.Fatalf("systemic failure must stop the cycle after the first item, hub saw %d calls", calls)
	}
	entries, err := os.ReadDir(cfg.Queue.Pending)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected both items back in pending, found %d", len(entries))
	}
	if f.status.ConsecutiveFailures != 1 || f.status.LastError == "" {
		t.Fatalf("expected failure recorded, got %+v", f.status)
	}
}

func TestUnreachableHubKeepsItemPending(t *testing.T) {
	cfg := testConfig(t)
	// Reserved-but-closed port: connection refused.
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closed.Close()
	cfg.ForwardURL = closed.URL + "/v1"

	writePending(t, cfg, "001-a.json", `{"a":1}`)
	f := newTestForwarder(t, cfg)
	f.ForwardOnce(context.Background())

	entries, err := os.ReadDir(cfg.Queue.Pending)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("off-LAN item must stay pending (capture-and-forward-later), found %d entries", len(entries))
	}
	if f.status.ConsecutiveFailures != 1 {
		t.Fatalf("expected 1 consecutive failure, got %+v", f.status)
	}
}

func TestAuthFailureIsSystemicNotPoison(t *testing.T) {
	cfg := testConfig(t)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	writePending(t, cfg, "001-a.json", `{"a":1}`)
	f := newTestForwarder(t, cfg)
	f.ForwardOnce(context.Background())

	if n := len(mustDir(t, cfg.Queue.Pending)); n != 1 {
		t.Fatalf("401 must keep the item pending (config fault, data is good), pending=%d", n)
	}
	if n := len(mustDir(t, cfg.Queue.Failed)); n != 0 {
		t.Fatalf("401 must not poison items, failed=%d", n)
	}
}

func TestHubRejectionMovesItemToFailedWithSidecar(t *testing.T) {
	cfg := testConfig(t)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	writePending(t, cfg, "001-poison.json", `{"a":1}`)
	writePending(t, cfg, "002-next.json", `{"b":2}`)

	f := newTestForwarder(t, cfg)
	f.ForwardOnce(context.Background())

	if _, err := os.Stat(filepath.Join(cfg.Queue.Failed, "001-poison.json")); err != nil {
		t.Fatalf("expected rejected item in failed/: %v", err)
	}
	sidecar, err := os.ReadFile(filepath.Join(cfg.Queue.Failed, "001-poison.json.error.json"))
	if err != nil {
		t.Fatalf("expected error sidecar: %v", err)
	}
	if len(sidecar) == 0 {
		t.Fatal("expected non-empty sidecar")
	}
	// Poison is per-item: the cycle continues, so 002 was attempted (and also
	// rejected here) rather than left behind a wedged head-of-line.
	if _, err := os.Stat(filepath.Join(cfg.Queue.Failed, "002-next.json")); err != nil {
		t.Fatalf("expected cycle to continue past poison item: %v", err)
	}
	if n := len(mustDir(t, cfg.Queue.Pending)); n != 0 {
		t.Fatalf("expected pending drained, found %d", n)
	}
}

func TestAckWithoutQueuedTrueIsNotCustodyTransfer(t *testing.T) {
	cfg := testConfig(t)
	responses := []string{`{"queued":false}`, `not json`, ``}
	i := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(responses[i%len(responses)]))
		i++
	}))
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	for range responses {
		writePending(t, cfg, "001-a.json", `{"a":1}`)
		f := newTestForwarder(t, cfg)
		f.ForwardOnce(context.Background())
		if n := len(mustDir(t, cfg.Queue.Pending)); n != 1 {
			t.Fatalf("202 without queued:true must keep the local copy, pending=%d (response %d)", n, i)
		}
		if err := os.Remove(filepath.Join(cfg.Queue.Pending, "001-a.json")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReconcileReturnsInflightToPending(t *testing.T) {
	cfg := testConfig(t)
	var bodies []string
	hub := ackHub(t, &bodies, nil)
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	if err := os.WriteFile(filepath.Join(cfg.Queue.Inflight, "001-crashed.json"), []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	f := newTestForwarder(t, cfg)
	f.Reconcile(context.Background())
	if _, err := os.Stat(filepath.Join(cfg.Queue.Pending, "001-crashed.json")); err != nil {
		t.Fatalf("expected crashed inflight item requeued: %v", err)
	}
	f.ForwardOnce(context.Background())
	if len(bodies) != 1 {
		t.Fatalf("expected requeued item forwarded, hub saw %d", len(bodies))
	}
}

func TestNewRequiresURLAndToken(t *testing.T) {
	cfg := testConfig(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if _, err := New(cfg, logger); err == nil {
		t.Fatal("expected error without forward URL")
	}
	cfg.ForwardURL = "http://127.0.0.1:1/v1"
	if err := os.Remove(cfg.ForwardTokenPath); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, logger); err == nil {
		t.Fatal("expected error without forward token")
	}
	if err := os.WriteFile(cfg.ForwardTokenPath, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, logger); err == nil {
		t.Fatal("expected error for empty forward token")
	}
}

func TestMeasureDepthsExcludesSidecars(t *testing.T) {
	cfg := testConfig(t)
	writePending(t, cfg, "001-a.json", `{}`)
	writePending(t, cfg, "002-b.json", `{}`)
	for _, name := range []string{"bad.json", "bad.json.error.json"} {
		if err := os.WriteFile(filepath.Join(cfg.Queue.Failed, name), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := MeasureDepths(cfg)
	if d.PendingDepth != 2 || d.FailedDepth != 1 || d.InflightDepth != 0 {
		t.Fatalf("unexpected depths: %+v", d)
	}
}

func TestBackoffDelayGrowsAndCaps(t *testing.T) {
	if backoffDelay(1) != backoffBase {
		t.Fatalf("first backoff must be the base, got %v", backoffDelay(1))
	}
	if backoffDelay(2) != 2*backoffBase {
		t.Fatalf("second backoff must double, got %v", backoffDelay(2))
	}
	if backoffDelay(100) != backoffCap {
		t.Fatalf("backoff must cap at %v, got %v", backoffCap, backoffDelay(100))
	}
}

func mustDir(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// Status counts share the consumer predicate (queuefile.IsItem): a
// crash-leaked temp is not backlog, a pickable dot-prefixed .json is
// (review 2026-08-03 F3 + round-2 N2). The age assertion mirrors the
// handler regression's shape (round-3 N3): non-items carry an OLDER mtime
// than the real items, so the reported age proves the helper filters on
// the shared predicate rather than merely not crashing.
func TestStatusCountsMatchConsumerPredicate(t *testing.T) {
	dir := t.TempDir()
	stamp := func(name string, age time.Duration) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	stamp("1000-item.json", 10*time.Minute)
	stamp(".hand-written.json", 10*time.Minute)
	stamp(".readiness-probe-crash.tmp", 24*time.Hour)
	stamp(".1000-writer.json.tmp", 24*time.Hour)
	stamp("README", 24*time.Hour)

	if got := countFiles(dir, false); got != 2 {
		t.Fatalf("countFiles = %d, want 2 (consumer-pickable items only)", got)
	}
	age := oldestAgeSeconds(dir)
	if age < 9*60 || age > 15*60 {
		t.Fatalf("oldestAgeSeconds = %d, want the real items' ~10m range — keyed on a non-item entry", age)
	}
}

// qname builds a queue item name with the real shape
// "<ms>-<adapter>-<64 hex>.json" (queuewriter.queueFileNameAt).
func qname(ms int, adapter string, n int) string {
	return fmt.Sprintf("%d-%s-%064x.json", ms, adapter, n)
}

// recordHub acks every envelope and records them in arrival order (test
// bodies are JSON strings, recorded without their quotes); hook(k) runs after
// the k-th envelope is read.
func recordHub(t *testing.T, order *[]string, hook func(k int)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		events, batch := envelopes(t, r)
		for _, e := range events {
			*order = append(*order, strings.Trim(e, `"`))
			if hook != nil {
				hook(len(*order))
			}
		}
		ack(w, batch, len(events))
	}))
}

func TestPriorityAdapterGoesBeforeOlderBacklog(t *testing.T) {
	cfg := testConfig(t)
	cfg.ForwardPriorityAdapters = []string{"claude-code"}
	var order []string
	hub := recordHub(t, &order, nil)
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	writePending(t, cfg, qname(1000, "codex-cli", 1), `"codex-1"`)
	writePending(t, cfg, qname(1001, "codex-cli", 2), `"codex-2"`)
	writePending(t, cfg, qname(1002, "codex-cli", 3), `"codex-3"`)
	writePending(t, cfg, qname(2000, "claude-code", 4), `"claude-1"`)

	newTestForwarder(t, cfg).ForwardOnce(context.Background())

	want := []string{"claude-1", "codex-1", "codex-2", "codex-3"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("forward order = %v, want %v", order, want)
	}
}

func TestPriorityItemArrivingMidBacklogIsForwardedNext(t *testing.T) {
	cfg := testConfig(t)
	cfg.ForwardPriorityAdapters = []string{"claude-code"}
	total := batchMaxItems + 50
	for i := 0; i < total; i++ {
		writePending(t, cfg, qname(1000+i, "codex-cli", i), fmt.Sprintf(`"codex-%03d"`, i))
	}
	const k = 10
	var order []string
	hub := recordHub(t, &order, func(n int) {
		if n == k {
			writePending(t, cfg, qname(9000, "claude-code", 999), `"live"`)
		}
	})
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	newTestForwarder(t, cfg).ForwardOnce(context.Background())

	if len(order) != total+1 {
		t.Fatalf("forwarded %d items, want %d", len(order), total+1)
	}
	// The live item lands at the first batch boundary, ahead of the rest of the
	// backlog, and never later than one batch after it arrived.
	if got := order[batchMaxItems]; got != "live" {
		t.Fatalf("item %d = %q, want the live item at the batch boundary; order head %v", batchMaxItems, got, order[batchMaxItems-1:batchMaxItems+2])
	}
	for i, body := range order {
		if body == "live" {
			continue
		}
		j := i
		if i > batchMaxItems {
			j = i - 1
		}
		if body != fmt.Sprintf("codex-%03d", j) {
			t.Fatalf("backlog order broken at %d: %q", i, body)
		}
	}
}

func TestConfiguredPriorityListIsHonoured(t *testing.T) {
	cfg := testConfig(t)
	cfg.ForwardPriorityAdapters = []string{"claude-code", "opencode-native"}
	var order []string
	hub := recordHub(t, &order, nil)
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"

	writePending(t, cfg, qname(1000, "codex-cli", 1), `"codex"`)
	writePending(t, cfg, qname(3000, "claude-code", 2), `"claude-late"`)
	writePending(t, cfg, qname(2000, "opencode-native", 3), `"opencode"`)
	writePending(t, cfg, qname(4000, "gemini-cli", 4), `"gemini"`)
	writePending(t, cfg, "001-a.json", `"legacy-shape"`)

	newTestForwarder(t, cfg).ForwardOnce(context.Background())

	want := []string{"opencode", "claude-late", "legacy-shape", "codex", "gemini"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("forward order = %v, want %v", order, want)
	}
}

func TestPoisonBacklogWithPriorityTerminates(t *testing.T) {
	cfg := testConfig(t)
	cfg.ForwardPriorityAdapters = []string{"claude-code"}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"
	for i := 0; i < batchMaxItems+5; i++ {
		writePending(t, cfg, qname(1000+i, "codex-cli", i), `"x"`)
	}
	writePending(t, cfg, qname(9000, "claude-code", 999), `"y"`)

	newTestForwarder(t, cfg).ForwardOnce(context.Background())

	if d := MeasureDepths(cfg); d.PendingDepth != 0 || d.FailedDepth != batchMaxItems+6 {
		t.Fatalf("depths = %+v, want pending 0 failed %d", d, batchMaxItems+6)
	}
}

// An item that cannot be claimed (inflight/ missing here) and stays in
// pending must not make the re-scan loop spin: it is excluded for the rest
// of the cycle (the stuck set) and the cycle terminates with every item
// still pending. Review 2026-10-01 F2 (mutation: dropping the stuck set
// turned this into a hot infinite loop that the suite did not catch).
func TestUnclaimableItemsDoNotSpinTheCycle(t *testing.T) {
	cfg := testConfig(t)
	cfg.ForwardPriorityAdapters = []string{"claude-code"}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("hub must not be called")
	}))
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"
	for i := 0; i < batchMaxItems+3; i++ {
		writePending(t, cfg, qname(1000+i, "codex-cli", i), `"x"`)
	}
	writePending(t, cfg, qname(9000, "claude-code", 999), `"y"`)
	if err := os.RemoveAll(cfg.Queue.Inflight); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { newTestForwarder(t, cfg).ForwardOnce(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ForwardOnce did not terminate with unclaimable items")
	}
	if d := MeasureDepths(cfg); d.PendingDepth != batchMaxItems+4 {
		t.Fatalf("depths %+v", d)
	}
}

// A whole capture whose writer was killed before its rename is delivered, and is
// visible in the status until then (Fibery #4308).
func TestForwardsCaptureOfAKilledWriter(t *testing.T) {
	cfg := testConfig(t)
	body := `{"source_event_id":"killed"}`
	tmp := fmt.Sprintf(".1-claude-code-%x.json.tmp", sha256.Sum256([]byte(body)))
	writePending(t, cfg, tmp, body)
	at := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(cfg.Queue.Pending, tmp), at, at); err != nil {
		t.Fatal(err)
	}
	if d := MeasureDepths(cfg); d.PendingDepth != 0 || d.UnfinishedDepth != 1 {
		t.Fatalf("depths before = %+v", d)
	}
	var got []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ := envelopes(t, r)
		got = append(got, sent...)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"queued":true}`)
	}))
	defer hub.Close()
	cfg.ForwardURL = hub.URL + "/v1"
	newTestForwarder(t, cfg).ForwardOnce(context.Background())
	if len(got) != 1 || got[0] != body || len(mustDir(t, cfg.Queue.Pending)) != 0 {
		t.Fatalf("the hub got %q, pending holds %v", got, mustDir(t, cfg.Queue.Pending))
	}
}
