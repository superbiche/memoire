// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package forwarder

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"memoire/services/api/internal/config"
)

// request is one forwarder request as a scripted hub saw it.
type request struct {
	batch  bool
	events []string
}

// hubLog is what a scripted hub received. The handler holds mu until it
// returns, and a dropped connection ends the client's call without
// synchronizing with the handler: tests read the log through its methods only.
type hubLog struct {
	mu   sync.Mutex
	reqs []request
	wire []int64 // body bytes of each request, framing included
}

// requests waits for a running handler and returns a copy of the log.
func (l *hubLog) requests() []request {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]request(nil), l.reqs...)
}

func (l *hubLog) wireBytes() []int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]int64(nil), l.wire...)
}

// scriptedHub records every request and lets answer reply to it, one request
// at a time.
func scriptedHub(t *testing.T, cfg *config.Config, answer func(w http.ResponseWriter, req request, n int)) *hubLog {
	t.Helper()
	log := &hubLog{}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.mu.Lock()
		defer log.mu.Unlock()
		events, batch := envelopes(t, r)
		req := request{batch, events}
		log.reqs = append(log.reqs, req)
		log.wire = append(log.wire, r.ContentLength)
		answer(w, req, len(log.reqs))
	}))
	t.Cleanup(hub.Close)
	cfg.ForwardURL = hub.URL + "/v1"
	return log
}

func ackAll(w http.ResponseWriter, req request, _ int) { ack(w, req.batch, len(req.events)) }

// writeItems queues n items named and numbered 0..n-1; item i holds {"n":i}.
func writeItems(t *testing.T, cfg config.Config, n int) []string {
	t.Helper()
	names := make([]string, n)
	for i := range names {
		names[i] = qname(1000+i, "codex-cli", i)
		writePending(t, cfg, names[i], fmt.Sprintf(`{"n":%d}`, i))
	}
	return names
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	names := []string{}
	for _, e := range mustDir(t, dir) {
		names = append(names, e.Name())
	}
	return names
}

func wantDirs(t *testing.T, cfg config.Config, pending, failed []string) {
	t.Helper()
	if got := dirNames(t, cfg.Queue.Pending); !reflect.DeepEqual(got, append([]string{}, pending...)) {
		t.Errorf("pending = %v, want %v", got, pending)
	}
	want := []string{}
	for _, n := range failed {
		want = append(want, n, n+".error.json")
	}
	if got := dirNames(t, cfg.Queue.Failed); !reflect.DeepEqual(got, want) {
		t.Errorf("failed = %v, want %v", got, want)
	}
	if got := dirNames(t, cfg.Queue.Inflight); len(got) != 0 {
		t.Errorf("inflight = %v, want empty", got)
	}
}

func batchSizes(reqs []request) []int {
	var sizes []int
	for _, r := range reqs {
		sizes = append(sizes, len(r.events))
	}
	return sizes
}

func TestBatchSplitsByCount(t *testing.T) {
	cfg := testConfig(t)
	reqs := scriptedHub(t, &cfg, ackAll)
	writeItems(t, cfg, 2*batchMaxItems+3)
	f := newTestForwarder(t, cfg)
	f.ForwardOnce(context.Background())

	if got, want := batchSizes(reqs.requests()), []int{batchMaxItems, batchMaxItems, 3}; !reflect.DeepEqual(got, want) {
		t.Fatalf("batch sizes = %v, want %v", got, want)
	}
	n := 0
	for _, r := range reqs.requests() {
		if !r.batch {
			t.Fatal("several items went through the single route")
		}
		for _, e := range r.events {
			if e != fmt.Sprintf(`{"n":%d}`, n) {
				t.Fatalf("event %d = %s: order broken", n, e)
			}
			n++
		}
	}
	wantDirs(t, cfg, nil, nil)
	if f.status.ForwardedTotal != int64(n) {
		t.Fatalf("forwarded_total = %d, want %d", f.status.ForwardedTotal, n)
	}
}

// jsonOf is a JSON string envelope of exactly size bytes.
func jsonOf(size int) string { return `"` + strings.Repeat("x", size-2) + `"` }

// No request exceeds the byte bound, except the one that carries a single item
// larger than the bound.
func TestBatchSplitsByBytes(t *testing.T) {
	cfg := testConfig(t)
	reqs := scriptedHub(t, &cfg, ackAll)
	sizes := []int{batchMaxBytes / 2, batchMaxBytes / 2, 100, batchMaxBytes + 1, 100, 100}
	for i, size := range sizes {
		writePending(t, cfg, qname(1000+i, "codex-cli", i), jsonOf(size))
	}
	newTestForwarder(t, cfg).ForwardOnce(context.Background())

	got := reqs.requests()
	if sizes, want := batchSizes(got), []int{1, 2, 1, 2}; !reflect.DeepEqual(sizes, want) {
		t.Fatalf("batch sizes = %v, want %v", sizes, want)
	}
	if big := got[2]; big.batch || len(big.events[0]) != batchMaxBytes+1 {
		t.Fatalf("the oversized item must go alone and whole (batch=%v, %d bytes)", big.batch, len(big.events[0]))
	}
	wantDirs(t, cfg, nil, nil)
}

// The byte bound is on the request as sent: the wrapper and the commas count.
func TestBatchByteBoundCountsFraming(t *testing.T) {
	const wrapper = len(`{"events":[]}`)
	half := batchMaxBytes / 2
	many := make([]int, 100) // 99 commas; the bodies alone stay 50 bytes under
	for i := range many {
		many[i] = (batchMaxBytes - 50) / len(many)
	}
	for name, tc := range map[string]struct {
		sizes     []int
		batches   []int
		firstWire int64
	}{
		"two halves of the bound": {[]int{half, half}, []int{1, 1}, int64(half)},
		"exactly the bound":       {[]int{half, half - wrapper - 1}, []int{2}, batchMaxBytes},
		"one byte over":           {[]int{half, half - wrapper}, []int{1, 1}, int64(half)},
		"commas of many items":    {many, []int{99, 1}, int64(wrapper + 98 + 99*many[0])},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			reqs := scriptedHub(t, &cfg, ackAll)
			for i, size := range tc.sizes {
				writePending(t, cfg, qname(1000+i, "codex-cli", i), jsonOf(size))
			}
			newTestForwarder(t, cfg).ForwardOnce(context.Background())
			wire := reqs.wireBytes()
			for i, n := range wire {
				if n > batchMaxBytes {
					t.Errorf("request %d is %d bytes, over the bound of %d", i, n, batchMaxBytes)
				}
			}
			if got := batchSizes(reqs.requests()); !reflect.DeepEqual(got, tc.batches) || wire[0] != tc.firstWire {
				t.Errorf("batch sizes = %v, first request %d bytes, want %v and %d", got, wire[0], tc.batches, tc.firstWire)
			}
			wantDirs(t, cfg, nil, nil)
		})
	}
}

// The size of a symlinked queue file is the size of what it points to.
func TestBatchByteBoundThroughSymlink(t *testing.T) {
	cfg := testConfig(t)
	reqs := scriptedHub(t, &cfg, ackAll)
	target := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(target, []byte(jsonOf(batchMaxBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	writePending(t, cfg, qname(1000, "codex-cli", 0), `"small"`)
	if err := os.Symlink(target, filepath.Join(cfg.Queue.Pending, qname(1001, "codex-cli", 1))); err != nil {
		t.Fatal(err)
	}
	newTestForwarder(t, cfg).ForwardOnce(context.Background())
	if got := batchSizes(reqs.requests()); !reflect.DeepEqual(got, []int{1, 1}) {
		t.Fatalf("batch sizes = %v, want the big item alone", got)
	}
	wantDirs(t, cfg, nil, nil)
}

// Rejected items are judged one by one; the siblings are deleted whatever
// happens to them.
func TestBatchPerIndexRejections(t *testing.T) {
	rejectAt := func(i, status int) map[string]any {
		r := map[string]any{"index": i, "reason": "because"}
		if status != 0 {
			r["status"] = status
		}
		return r
	}

	t.Run("4xx is poison for that item only", func(t *testing.T) {
		cfg := testConfig(t)
		reqs := scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, _ int) {
			ack(w, req.batch, len(req.events), rejectAt(1, 422), rejectAt(3, 422))
		})
		names := writeItems(t, cfg, 5)
		f := newTestForwarder(t, cfg)
		f.ForwardOnce(context.Background())
		wantDirs(t, cfg, nil, []string{names[1], names[3]})
		if len(reqs.requests()) != 1 || f.status.ForwardedTotal != 3 || f.status.ConsecutiveFailures != 0 {
			t.Fatalf("requests=%d status=%+v, want 1 request, 3 forwarded, no failure", len(reqs.requests()), f.status)
		}
		sidecar, err := os.ReadFile(filepath.Join(cfg.Queue.Failed, names[1]+".error.json"))
		if err != nil || !strings.Contains(string(sidecar), "status=422 body=because") {
			t.Fatalf("sidecar = %s (%v)", sidecar, err)
		}
	})

	t.Run("5xx keeps that item and stops the cycle", func(t *testing.T) {
		cfg := testConfig(t)
		reqs := scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, _ int) {
			ack(w, req.batch, len(req.events), rejectAt(0, 422), rejectAt(1, 0), rejectAt(2, 500))
		})
		names := writeItems(t, cfg, 5)
		f := newTestForwarder(t, cfg)
		f.ForwardOnce(context.Background())
		wantDirs(t, cfg, []string{names[1], names[2]}, []string{names[0]})
		if len(reqs.requests()) != 1 || f.status.ForwardedTotal != 2 || f.status.ConsecutiveFailures != 1 || !strings.Contains(f.status.LastError, "status=500") {
			t.Fatalf("requests=%d status=%+v", len(reqs.requests()), f.status)
		}
	})

	// A hub older than the status field reports a full disk and a refused body
	// the same way: the single route tells them apart.
	t.Run("no status asks the single route", func(t *testing.T) {
		cfg := testConfig(t)
		scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, _ int) {
			switch {
			case req.batch:
				ack(w, true, len(req.events), rejectAt(0, 0), rejectAt(1, 0), rejectAt(2, 0), rejectAt(3, 0))
			case req.events[0] == `{"n":0}`:
				ack(w, false, 1)
			case req.events[0] == `{"n":1}`:
				w.WriteHeader(http.StatusBadRequest)
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		names := writeItems(t, cfg, 5)
		f := newTestForwarder(t, cfg)
		f.ForwardOnce(context.Background())
		wantDirs(t, cfg, []string{names[2], names[3]}, []string{names[1]})
		if f.status.ForwardedTotal != 2 || f.status.ConsecutiveFailures != 1 {
			t.Fatalf("status = %+v", f.status)
		}
	})
}

// Whatever fails as a whole keeps every file, stops the cycle after one
// request, and the same files go through once the hub recovers.
func TestBatchSystemicFailuresKeepEverything(t *testing.T) {
	status := func(code int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.WriteHeader(code) }
	}
	body := func(s string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted); _, _ = w.Write([]byte(s)) }
	}
	const good = `{"queued":["a.json","b.json","c.json"],"rejected":[]}`
	for name, fail := range map[string]func(http.ResponseWriter){
		"500":                status(500),
		"503":                status(503),
		"401":                status(401),
		"403":                status(403),
		"408":                status(408),
		"429":                status(429),
		"200":                status(200),
		"dropped":            func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
		"empty":              body(``),
		"not json":           body(`<html>`),
		"truncated":          body(`{"queued":["a.json","b.json","c.json"],"rej`),
		"single-route ack":   body(`{"queued":true,"queue_id":"x"}`),
		"no fields":          body(`{}`),
		"too few":            body(`{"queued":["a.json","b.json"],"rejected":[]}`),
		"too many":           body(`{"queued":["a.json","b.json","c.json"],"rejected":[{"index":0,"status":422}]}`),
		"index out of range": body(`{"queued":["a.json","b.json"],"rejected":[{"index":3,"status":422}]}`),
		"index negative":     body(`{"queued":["a.json","b.json"],"rejected":[{"index":-1,"status":422}]}`),
		"index missing":      body(`{"queued":["a.json","b.json"],"rejected":[{"status":422}]}`),
		"same name twice":    body(`{"queued":["a.json","same.json","same.json"],"rejected":[]}`),
		"same name, refusal": body(`{"queued":["same.json","same.json"],"rejected":[{"index":0,"status":422}]}`),
		"empty name":         body(`{"queued":["a.json","","c.json"],"rejected":[]}`),
		"null name":          body(`{"queued":["a.json",null,"c.json"],"rejected":[]}`),
		"trailing data":      body(good + `{}`),
		"over the read cap":  body(good + strings.Repeat(" ", maxResponseBytes)),
		"cut after the ack": func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "1000")
			body(good)(w)
		},
		"dropped after the ack": func(w http.ResponseWriter) {
			body(good)(w)
			_ = http.NewResponseController(w).Flush() // chunked, never terminated
			panic(http.ErrAbortHandler)
		},
		"index twice":    body(`{"queued":["a.json"],"rejected":[{"index":0,"status":422},{"index":0,"status":422}]}`),
		"blank names":    body(`{"queued":[" ","\t","\u00a0"],"rejected":[]}`),
		"one blank name": body(`{"queued":["a.json"," ","c.json"],"rejected":[]}`),
		"blank, refusal": body(`{"queued":["a.json"," "],"rejected":[{"index":0,"status":422}]}`),
		"rejected blank": body(`{"queued":["a.json","b.json"],"rejected":[" "]}`),
		"rejected null":  body(`{"queued":["a.json","b.json"],"rejected":[null]}`),
		"index blank":    body(`{"queued":["a.json","b.json"],"rejected":[{"index":" ","status":422}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			var broken atomic.Bool
			broken.Store(true)
			reqs := scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, n int) {
				if broken.Load() {
					fail(w)
					return
				}
				ackAll(w, req, n)
			})
			names := writeItems(t, cfg, 3)
			f := newTestForwarder(t, cfg)
			f.ForwardOnce(context.Background())
			wantDirs(t, cfg, names, nil)
			if len(reqs.requests()) != 1 || f.status.ConsecutiveFailures != 1 || f.status.ForwardedTotal != 0 {
				t.Fatalf("requests=%d status=%+v", len(reqs.requests()), f.status)
			}
			broken.Store(false)
			f.ForwardOnce(context.Background())
			wantDirs(t, cfg, nil, nil)
			if f.status.ConsecutiveFailures != 0 || f.status.ForwardedTotal != 3 {
				t.Fatalf("after recovery: %+v", f.status)
			}
		})
	}
}

// Blank names are no proof of custody: both files stay, the batch shrinks to
// single envelopes, and the queue drains once the hub answers properly.
func TestBlankQueuedNamesKeepTheBatch(t *testing.T) {
	cfg := testConfig(t)
	var fixed atomic.Bool
	reqs := scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, n int) {
		if fixed.Load() {
			ackAll(w, req, n)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"queued":[" ","\t"],"rejected":[]}`))
	})
	names := writeItems(t, cfg, 2)
	f := newTestForwarder(t, cfg)
	f.ForwardOnce(context.Background())
	wantDirs(t, cfg, names, nil)
	if f.status.ForwardedTotal != 0 || f.status.ConsecutiveFailures != 1 {
		t.Fatalf("status = %+v, want nothing forwarded and one failure", f.status)
	}

	fixed.Store(true)
	f.ForwardOnce(context.Background())
	wantDirs(t, cfg, nil, nil)
	if f.status.ForwardedTotal != 2 || f.status.ConsecutiveFailures != 0 {
		t.Fatalf("after recovery: %+v", f.status)
	}
	want := []request{
		{true, []string{`{"n":0}`, `{"n":1}`}},
		{false, []string{`{"n":0}`}},
		{false, []string{`{"n":1}`}},
	}
	if got := reqs.requests(); !reflect.DeepEqual(got, want) {
		t.Fatalf("requests = %+v, want %+v", got, want)
	}
}

// Each malformed answer is refused for its own reason, for two items sent.
func TestParseBatchAck(t *testing.T) {
	hash := strings.Repeat("0f", 32)
	const notAName, noIndex, notJSON = "is not a queue file name", "without a valid index", "cannot unmarshal"
	for _, tc := range []struct{ queued, rejected, wantErr string }{
		{`"1766581200000-http-batch-` + hash + `.json","1766581200001-codex-cli.live-` + hash + `.json"`, ``, ""},
		{`"a.json"`, `{"index":1,"reason":"no","status":422}`, ""},
		{``, `{"index":0,"status":422},{"index":1,"status":500}`, ""},
		// The reason is text for the operator; index and status decide.
		{`"a.json"`, `{"index":1,"reason":" ","status":422}`, ""},

		{`" ","\t"`, ``, notAName},
		{`"a.json"," "`, ``, notAName},
		{`"a.json",""`, ``, notAName},
		{`"a.json",null`, ``, notAName},
		{`"a.json"," b.json"`, ``, notAName},
		{`"a.json","b.json\n"`, ``, notAName},
		{`"a.json","b\u0000.json"`, ``, notAName},
		{`"a.json","\u00a0"`, ``, notAName},
		{`"a.json","\u200b.json"`, ``, notAName},
		{`"a.json","../b.json"`, ``, notAName},
		{`"a.json",".json"`, ``, notAName},
		{`"a.json","b"`, ``, notAName},
		{`"a.json","a.json"`, ``, "queued twice"},
		{`" "`, `{"index":0,"status":422}`, notAName},

		{`"a.json"`, `" "`, notJSON},
		{`"a.json"`, `{"index":" ","status":422}`, notJSON},
		{`"a.json"`, `{"index":"1","status":422}`, notJSON},
		{`"a.json"`, `{"index":1,"status":" "}`, notJSON},
		{`"a.json"`, `null`, noIndex},
		{`"a.json"`, `{}`, noIndex},
		{`"a.json"`, `{"index":null,"status":422}`, noIndex},
		{``, `{"index":1,"status":422},{"index":1,"status":422}`, "rejected twice"},
	} {
		body := `{"queued":[` + tc.queued + `],"rejected":[` + tc.rejected + `]}`
		rejected, err := parseBatchAck(body, 2)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: %v", body, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr) || rejected != nil):
			t.Errorf("%s: got %v, %v, want an error with %q", body, rejected, err, tc.wantErr)
		}
	}
}

// The single route deletes on the same terms: an ack that did not arrive whole
// is no ack.
func TestSingleAckCutShortKeepsTheItem(t *testing.T) {
	const good = `{"queued":true,"queue_id":"x"}`
	for name, answer := range map[string]func(http.ResponseWriter){
		"cut": func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(good))
		},
		"over the read cap": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(good + strings.Repeat(" ", maxResponseBytes)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			scriptedHub(t, &cfg, func(w http.ResponseWriter, _ request, _ int) { answer(w) })
			names := writeItems(t, cfg, 1)
			f := newTestForwarder(t, cfg)
			f.ForwardOnce(context.Background())
			wantDirs(t, cfg, names, nil)
			if f.status.ConsecutiveFailures != 1 || f.status.ForwardedTotal != 0 {
				t.Fatalf("status = %+v", f.status)
			}
		})
	}
}

// The read cap protects memory. An error page longer than it is still a
// verdict: the item must not block the queue for ever.
func TestLongErrorPageIsStillPoison(t *testing.T) {
	cfg := testConfig(t)
	scriptedHub(t, &cfg, func(w http.ResponseWriter, _ request, _ int) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(strings.Repeat("x", maxResponseBytes+1)))
	})
	names := writeItems(t, cfg, 1)
	newTestForwarder(t, cfg).ForwardOnce(context.Background())
	wantDirs(t, cfg, nil, names)
}

// A hub that names two items alike cannot wedge the queue: the batch shrinks
// to single envelopes, and each file goes on its own ack.
func TestSharedQueueNamesDrainOneByOne(t *testing.T) {
	cfg := testConfig(t)
	reqs := scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, n int) {
		if !req.batch {
			ackAll(w, req, n)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"queued":["same.json"` + strings.Repeat(`,"same.json"`, len(req.events)-1) + `],"rejected":[]}`))
	})
	const n = 5
	writeItems(t, cfg, n)
	f := newTestForwarder(t, cfg)
	for range 2 * n {
		f.ForwardOnce(context.Background())
	}
	wantDirs(t, cfg, nil, nil)
	alone := 0
	for _, r := range reqs.requests() {
		if !r.batch {
			alone++
		}
	}
	if alone != n || f.status.ForwardedTotal != n {
		t.Fatalf("%d items forwarded on %d single acks, want %d on %d", f.status.ForwardedTotal, alone, n, n)
	}
}

// A batch the hub cannot finish shrinks until it can, then grows back: the
// queue never stays stuck on a request that always times out.
func TestBatchShrinksAfterFailureAndGrowsBack(t *testing.T) {
	cfg := testConfig(t)
	reqs := scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, n int) {
		if len(req.events) > 40 {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		ackAll(w, req, n)
	})
	writeItems(t, cfg, 200)
	f := newTestForwarder(t, cfg)
	for range 20 {
		f.ForwardOnce(context.Background())
	}
	wantDirs(t, cfg, nil, nil)
	if got := batchSizes(reqs.requests())[:4]; !reflect.DeepEqual(got, []int{150, 75, 37, 74}) {
		t.Fatalf("batch sizes = %v, want 150 and 75 failing, 37 passing, 74 tried next", got)
	}
}

// A 4xx on the whole batch is not a verdict on its items: only the item the
// single route refuses is poison.
func TestBatch4xxIsolatesTheBadItem(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			cfg := testConfig(t)
			reqs := scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, n int) {
				for _, e := range req.events {
					if e == `{"n":57}` {
						w.WriteHeader(code)
						return
					}
				}
				ackAll(w, req, n)
			})
			names := writeItems(t, cfg, batchMaxItems)
			f := newTestForwarder(t, cfg)
			f.ForwardOnce(context.Background())
			wantDirs(t, cfg, nil, []string{names[57]})
			if f.status.ForwardedTotal != batchMaxItems-1 || len(reqs.requests()) > 20 {
				t.Fatalf("forwarded %d in %d requests", f.status.ForwardedTotal, len(reqs.requests()))
			}
		})
	}
	// The limit is on the request, every item is fine on its own.
	t.Run("size limit in front of the hub", func(t *testing.T) {
		cfg := testConfig(t)
		scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, n int) {
			if len(req.events) > 10 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			ackAll(w, req, n)
		})
		writeItems(t, cfg, batchMaxItems)
		newTestForwarder(t, cfg).ForwardOnce(context.Background())
		wantDirs(t, cfg, nil, nil)
	})
	// A failure during the split keeps everything not yet delivered, the half
	// that was never sent included.
	for dieAt, delivered := range map[int]int{2: 0, 3: 4} {
		t.Run(fmt.Sprintf("hub dies at request %d", dieAt), func(t *testing.T) {
			cfg := testConfig(t)
			scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, n int) {
				switch {
				case n == 1:
					w.WriteHeader(http.StatusRequestEntityTooLarge)
				case n < dieAt:
					ackAll(w, req, n)
				default:
					w.WriteHeader(http.StatusBadGateway)
				}
			})
			names := writeItems(t, cfg, 8)
			newTestForwarder(t, cfg).ForwardOnce(context.Background())
			wantDirs(t, cfg, names[delivered:], nil)
		})
	}
}

// A hub without the batch route still gets everything, one item at a time, and
// the next cycle tries the batch route again.
func TestHubWithoutBatchRoute(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			cfg := testConfig(t)
			reqs := scriptedHub(t, &cfg, func(w http.ResponseWriter, req request, n int) {
				if req.batch {
					w.WriteHeader(code)
					return
				}
				ackAll(w, req, n)
			})
			total := batchMaxItems + 20
			writeItems(t, cfg, total)
			f := newTestForwarder(t, cfg)
			f.ForwardOnce(context.Background())
			wantDirs(t, cfg, nil, nil)
			if len(reqs.requests()) != total+1 {
				t.Fatalf("%d requests for %d items, want one batch attempt", len(reqs.requests()), total)
			}
			writeItems(t, cfg, 2)
			f.ForwardOnce(context.Background())
			if r := reqs.requests()[total+1]; !r.batch {
				t.Fatal("the next cycle must try the batch route again")
			}
		})
	}
}

// Bytes that would break or shift a batch travel alone, in their place.
func TestInvalidJSONTravelsAlone(t *testing.T) {
	cfg := testConfig(t)
	reqs := scriptedHub(t, &cfg, ackAll)
	bodies := []string{`{"n":0}`, `{"n":1}` + "\n", `{"n":2},{"n":3}`, ``, `{"n":4}`, `{"n":5}`, `{"n":6`}
	for i, b := range bodies {
		writePending(t, cfg, qname(1000+i, "codex-cli", i), b)
	}
	newTestForwarder(t, cfg).ForwardOnce(context.Background())
	want := []request{
		{true, []string{`{"n":0}`, `{"n":1}`}},
		{false, []string{`{"n":2},{"n":3}`}},
		{false, []string{``}},
		{true, []string{`{"n":4}`, `{"n":5}`}},
		{false, []string{`{"n":6`}},
	}
	if !reflect.DeepEqual(reqs.requests(), want) {
		t.Fatalf("requests = %+v, want %+v", reqs.requests(), want)
	}
	wantDirs(t, cfg, nil, nil)
}

// An unreadable file stops the cycle, but not before the readable items ahead
// of it are delivered.
func TestUnreadableItemDoesNotHoldEarlierItems(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	cfg := testConfig(t)
	scriptedHub(t, &cfg, ackAll)
	names := writeItems(t, cfg, 4)
	if err := os.Chmod(filepath.Join(cfg.Queue.Pending, names[2]), 0); err != nil {
		t.Fatal(err)
	}
	f := newTestForwarder(t, cfg)
	f.ForwardOnce(context.Background())
	wantDirs(t, cfg, names[2:], nil)
	if f.status.ConsecutiveFailures != 1 || f.status.ForwardedTotal != 2 {
		t.Fatalf("status = %+v", f.status)
	}
}

// Live Codex items go with the priority class, the catch-up import of the same
// adapter does not, and no batch mixes the two.
func TestLiveCodexGoesBeforeCatchUp(t *testing.T) {
	run := func(t *testing.T, priority ...string) []request {
		cfg := testConfig(t)
		cfg.ForwardPriorityAdapters = priority
		reqs := scriptedHub(t, &cfg, ackAll)
		writePending(t, cfg, qname(1000, "codex-cli", 1), `"import-1"`)
		writePending(t, cfg, qname(1001, "codex-cli", 2), `"import-2"`)
		writePending(t, cfg, qname(2000, "codex-cli.live", 3), `"live-1"`)
		writePending(t, cfg, qname(2001, "claude-code", 4), `"claude"`)
		writePending(t, cfg, qname(2002, "codex-cli.live", 5), `"live-2"`)
		newTestForwarder(t, cfg).ForwardOnce(context.Background())
		return reqs.requests()
	}
	imports := []string{`"import-1"`, `"import-2"`}
	t.Run("default list", func(t *testing.T) {
		t.Setenv("MEMOIRE_HOME", t.TempDir())
		def, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		want := []request{{true, []string{`"live-1"`, `"claude"`, `"live-2"`}}, {true, imports}}
		if got := run(t, def.ForwardPriorityAdapters...); !reflect.DeepEqual(got, want) {
			t.Fatalf("requests = %+v, want %+v", got, want)
		}
	})
	t.Run("the plain adapter name still covers everything Codex", func(t *testing.T) {
		want := []request{{true, append(append([]string{}, imports...), `"live-1"`, `"live-2"`)}, {false, []string{`"claude"`}}}
		if got := run(t, "codex-cli"); !reflect.DeepEqual(got, want) {
			t.Fatalf("requests = %+v, want %+v", got, want)
		}
	})
	t.Run("no priority", func(t *testing.T) {
		want := []request{{true, append(append([]string{}, imports...), `"live-1"`, `"claude"`, `"live-2"`)}}
		if got := run(t); !reflect.DeepEqual(got, want) {
			t.Fatalf("requests = %+v, want %+v", got, want)
		}
	})
}

// A canceled cycle (shutdown) returns what it claimed.
func TestCanceledBatchReturnsToPending(t *testing.T) {
	cfg := testConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	scriptedHub(t, &cfg, func(http.ResponseWriter, request, int) { cancel(); <-release })
	names := writeItems(t, cfg, 3)
	f := newTestForwarder(t, cfg)
	done := make(chan struct{})
	go func() { f.ForwardOnce(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("ForwardOnce did not stop")
	}
	close(release)
	wantDirs(t, cfg, names, nil)
}
