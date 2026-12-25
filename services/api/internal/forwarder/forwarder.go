// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// Package forwarder is the client half of remote-capable capture
// (memoire:D147 slice 3, memoire:D153). It drains the LOCAL file queue to the
// hub, several envelopes per POST /v1/events/batch, and deletes a local file
// only once the hub acknowledged that envelope. The ack means the bytes are
// durably in the hub's own pending queue (fsynced tmp+rename), so deleting the
// local copy transfers custody without a loss window.
//
// Delivery is at-least-once: a crash between the ack and the local delete
// re-forwards the envelope, and hub ingest collapses the duplicate through
// the UNIQUE idempotency_key column (hash of source_adapter:source_event_id;
// envelopes arriving without a source_event_id get a retry-stable
// original-bytes stamp at the hub's HTTP surface — see queuewriter.WriteBytes).
// The local queue remains the buffer — off-LAN or hub-down degrades to
// capture-and-forward-later, never to loss.
//
// An envelope goes alone, through POST /v1/events, when it is the only one to
// send, when it is larger than batchMaxBytes, and when it is not valid JSON
// (inside a batch it would invalidate its siblings). That route's answer is
// also the final word on a single envelope whenever a batch answer is not
// specific enough.
//
// Failure taxonomy:
//   - transport errors, 5xx, 401/403, 408/425/429 and malformed acks are
//     SYSTEMIC: every item of the request returns to pending/, the cycle stops,
//     and the next cycle waits out an exponential backoff. Auth failures are
//     config faults; retrying preserves the data while the operator fixes the
//     token. The next batch is half as large, so a request the hub cannot
//     finish in time shrinks instead of failing the same way for ever.
//   - other 4xx on a single envelope are PER-ITEM POISON: the hub (or a proxy)
//     rejected this body. The item moves to failed/ with an .error.json sidecar
//     — same shape the drainer writes, so queue_failed_depth, the TTL reaper,
//     and the operator triage story all apply unchanged.
//   - other 4xx on a whole batch say nothing about which item is at fault: the
//     batch is halved and sent again, down to single envelopes. 404 and 405
//     mean a hub without the batch route: the rest of the cycle sends
//     envelopes one at a time.
//   - items a 202 lists as rejected are judged one by one on their status: 4xx
//     is poison, 5xx is systemic for that item, and no status (a hub older than
//     the field) sends the item alone. Accepted siblings are deleted either way.
//
// Order: items of priority adapters (cfg.ForwardPriorityAdapters, default the
// hook-fed claude-code and the live Codex items) go before any other item,
// name order inside each class. A batch holds one class only, and the queue is
// read again after each batch, so a backlog never delays live capture by more
// than one batch.
//
// The forwarder must be the ONLY consumer of the queue it drains: running it
// against a MEMOIRE_HOME that a local memoire-api is also draining splits
// custody between the local store and the hub (each file goes to exactly one,
// but the corpus divides). See docs/RUNBOOK.md.
package forwarder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"memoire/services/api/internal/config"
	"memoire/services/api/internal/drainer"
	"memoire/services/api/internal/queuefile"
	"memoire/services/api/internal/queuewriter"
)

const (
	requestTimeout = 10 * time.Second
	// batchTimeout covers the hub's per-event redaction and fsyncs for a full
	// batch: 150 items take about three seconds at the ~47 items/s measured
	// one request at a time (2026-09-30), large ones longer.
	batchTimeout = 60 * time.Second
	pollInterval = 2 * time.Second
	backoffBase  = 2 * time.Second
	backoffCap   = 5 * time.Minute

	// A batch stops at whichever bound it reaches first. batchMaxItems also
	// bounds how long a live item waits behind a backlog. batchMaxBytes is the
	// size of the whole request body, wrapper and commas included.
	batchMaxItems = 150
	batchMaxBytes = 4 << 20

	batchHead, batchTail = `{"events":[`, `]}`

	// maxResponseBytes bounds what is read of a hub answer. A batch ack lists
	// one queue file name (under 200 bytes) per item; a longer 202 is refused.
	maxResponseBytes = 1 << 20
)

// Status is the forwarder's client-visible state, persisted atomically to
// $MEMOIRE_HOME/forward-status.json after every cycle that did work or
// failed. The inject header and `memoire-forward -status` read it fail-open.
type Status struct {
	ForwardURL          string `json:"forward_url"`
	LastSuccessEpoch    int64  `json:"last_success_epoch"`
	LastErrorEpoch      int64  `json:"last_error_epoch,omitempty"`
	LastError           string `json:"last_error,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	ForwardedTotal      int64  `json:"forwarded_total"`
}

type Forwarder struct {
	cfg    config.Config
	client *http.Client
	logger *slog.Logger
	token  string

	status Status
	// batchLimit is the current item bound, between 1 and batchMaxItems: halved
	// when a request fails as a whole, doubled when one succeeds.
	batchLimit int
	// noBatchRoute is set for the rest of a cycle once the hub answered that it
	// has no batch route.
	noBatchRoute bool
	sweeper      queuewriter.Sweeper
}

// New builds a Forwarder. cfg.ForwardURL must be set; the hub bearer token is
// read once from cfg.ForwardTokenPath.
func New(cfg config.Config, logger *slog.Logger) (*Forwarder, error) {
	if strings.TrimSpace(cfg.ForwardURL) == "" {
		return nil, errors.New("forward URL is required (MEMOIRE_FORWARD_URL, e.g. http://hub:37778/v1)")
	}
	tokenBytes, err := os.ReadFile(cfg.ForwardTokenPath)
	if err != nil {
		return nil, fmt.Errorf("read forward token %s: %w (provision the hub token there)", cfg.ForwardTokenPath, err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		return nil, fmt.Errorf("forward token %s is empty", cfg.ForwardTokenPath)
	}
	// Deadlines are per request (post). The dial keeps the short one, so an
	// unreachable hub is noticed as fast for a batch as for a single item.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: requestTimeout, KeepAlive: 30 * time.Second}).DialContext
	return &Forwarder{
		cfg:        cfg,
		client:     &http.Client{Transport: transport},
		logger:     logger,
		token:      token,
		status:     Status{ForwardURL: cfg.ForwardURL},
		batchLimit: batchMaxItems,
	}, nil
}

// Run drives the forward loop until ctx is done: reconcile once, then drain
// on a fixed poll interval, stretching to an exponential backoff while the
// hub is unreachable. The failed-queue TTL reaper runs hourly here too: on a
// client machine the forwarder is the only queue consumer, so poison items
// it sets aside would otherwise outlive the liaison:D97 decision-8 window
// (slice-3 round-1 finding 4).
func (f *Forwarder) Run(ctx context.Context) {
	f.Reconcile(ctx)
	var lastReap time.Time
	for {
		f.ForwardOnce(ctx)
		if f.cfg.FailedTTLDays > 0 && time.Since(lastReap) >= time.Hour {
			drainer.ReapFailedDir(f.logger, f.cfg.Queue.Failed, f.cfg.FailedTTLDays)
			lastReap = time.Now()
		}
		delay := pollInterval
		if f.status.ConsecutiveFailures > 0 {
			delay = backoffDelay(f.status.ConsecutiveFailures)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func backoffDelay(failures int) time.Duration {
	d := backoffBase
	for i := 1; i < failures && d < backoffCap; i++ {
		d *= 2
	}
	if d > backoffCap {
		d = backoffCap
	}
	return d
}

// Reconcile returns crashed inflight items to pending, same discipline as the
// drainer: inflight files belong to a dead process by definition at startup.
func (f *Forwarder) Reconcile(ctx context.Context) {
	entries, err := os.ReadDir(f.cfg.Queue.Inflight)
	if err != nil {
		f.logger.Warn("read inflight queue", "err", err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		src := filepath.Join(f.cfg.Queue.Inflight, entry.Name())
		dst := filepath.Join(f.cfg.Queue.Pending, entry.Name())
		if err := os.Rename(src, dst); err != nil {
			f.logger.Warn("requeue inflight item", "file", entry.Name(), "err", err)
		}
	}
}

// item is one claimed queue file: it sits in inflight/ until it is settled
// (deleted, poisoned or returned to pending/).
type item struct {
	name string
	body []byte
}

// ForwardOnce drains the pending queue once, one batch at a time. Items of
// priority adapters (cfg.ForwardPriorityAdapters) go first; inside each class
// the name order is kept (timestamp prefixes make that arrival order). The
// directory is read again after every batch, so a priority item that arrived
// mid-cycle is sent before the backlog continues. A systemic failure stops the
// cycle; poison items are set aside and the cycle continues. The cycle ends
// when no item is left. Every pass forwards, poisons or (lost claim) removes
// at least one item, and an item that cannot be claimed is excluded for the
// rest of the cycle, so the loop terminates.
func (f *Forwarder) ForwardOnce(ctx context.Context) {
	f.sweeper.Sweep(f.cfg.Queue.Pending, f.logger)
	worked := false
	defer func() {
		if worked {
			f.writeStatus()
		}
	}()
	f.noBatchRoute = false
	stuck := map[string]bool{}
	for ctx.Err() == nil {
		priority, rest, ok := f.scanPending(stuck)
		if !ok {
			return
		}
		class := rest
		if len(priority) > 0 {
			class = priority
		}
		if len(class) == 0 {
			return
		}
		worked = true
		items, err := f.claim(class, stuck)
		if err != nil || !f.send(ctx, items) {
			return
		}
	}
}

// claim takes the next batch from names, in order: each file is renamed into
// inflight/ first, so a crash mid-request leaves it recoverable by Reconcile.
// It stops at the item or byte bound; an item over the byte bound, or one that
// is not valid JSON, is returned alone. An unreadable item is a systemic
// failure once it is the first in line.
func (f *Forwarder) claim(names []string, stuck map[string]bool) ([]item, error) {
	var items []item
	size := len(batchHead) + len(batchTail) // of the request body so far
	for _, name := range names {
		if len(items) == f.batchLimit {
			break
		}
		pending := filepath.Join(f.cfg.Queue.Pending, name)
		info, err := os.Lstat(pending)
		if err != nil {
			continue // already gone: not a failure
		}
		if len(items) > 0 && size+len(",")+int(info.Size()) > batchMaxBytes {
			break
		}
		if err := os.Rename(pending, f.inflight(name)); err != nil {
			// Lost the claim (another process) — not a failure. Still there:
			// it cannot be claimed in this cycle.
			if _, err := os.Lstat(pending); err == nil {
				stuck[name] = true
			}
			continue
		}
		body, err := os.ReadFile(f.inflight(name))
		if err != nil {
			f.requeue(item{name: name})
			if len(items) > 0 {
				break
			}
			err = fmt.Errorf("read: %w", err)
			f.systemicFailure(name, err)
			return nil, err
		}
		// The hub identifies an envelope without source_event_id by the hash of
		// the bytes it received, and inside a batch those exclude surrounding
		// whitespace. Dropping it here gives one identity on both routes.
		it := item{name: name, body: bytes.Trim(body, " \t\r\n")}
		// The size again, on the bytes read: the entry can be a symlink.
		fits := len(items) == 0 || size+len(",")+len(it.body) <= batchMaxBytes
		if !fits || !json.Valid(it.body) {
			if len(items) == 0 {
				return []item{it}, nil
			}
			f.requeue(it)
			break
		}
		if len(items) > 0 {
			size += len(",")
		}
		items = append(items, it)
		size += len(it.body)
	}
	return items, nil
}

// send delivers claimed items and settles every one of them. It returns false
// when the cycle must stop (systemic failure).
func (f *Forwarder) send(ctx context.Context, items []item) bool {
	if len(items) < 2 || f.noBatchRoute {
		return f.sendEach(ctx, items)
	}
	status, respBody, err := f.post(ctx, "/events/batch", batchTimeout, batchBody(items))
	switch {
	case err != nil:
		return f.batchFailure(items, err)
	case status == http.StatusAccepted:
		rejected, err := parseBatchAck(respBody, len(items))
		if err != nil {
			return f.batchFailure(items, fmt.Errorf("hub batch ack malformed: %w: body=%.200s", err, respBody))
		}
		return f.settle(ctx, items, rejected)
	case !itemFault(status):
		return f.batchFailure(items, fmt.Errorf("hub batch ack missing: status=%d body=%.200s", status, respBody))
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
		f.noBatchRoute = true
		return f.sendEach(ctx, items)
	}
	half := len(items) / 2
	if !f.send(ctx, items[:half]) {
		f.requeue(items[half:]...)
		return false
	}
	return f.send(ctx, items[half:])
}

// settle applies a 202 batch answer. Accepted items go first: they are in the
// hub's custody whatever happens to their siblings.
func (f *Forwarder) settle(ctx context.Context, items []item, rejected map[int]rejection) bool {
	accepted := 0
	var alone, retry []item
	var retryErr error
	for i, it := range items {
		rej, isRejected := rejected[i]
		switch {
		case !isRejected:
			f.remove(it)
			accepted++
		case rej.Status == 0:
			alone = append(alone, it)
		case itemFault(rej.Status):
			f.poison(f.inflight(it.name), it.name, fmt.Sprintf("hub rejected: status=%d body=%.200s", rej.Status, rej.Reason))
		default:
			retry = append(retry, it)
			if retryErr == nil {
				retryErr = fmt.Errorf("hub could not queue the item: status=%d body=%.200s", rej.Status, rej.Reason)
			}
		}
	}
	if accepted > 0 {
		f.success(accepted)
	}
	if len(retry) > 0 {
		f.requeue(retry...)
		f.requeue(alone...)
		f.systemicFailure(retry[0].name, retryErr)
		return false
	}
	return f.sendEach(ctx, alone)
}

func (f *Forwarder) sendEach(ctx context.Context, items []item) bool {
	for i, it := range items {
		if !f.sendOne(ctx, it) {
			f.requeue(items[i+1:]...)
			return false
		}
	}
	return true
}

// scanPending reads the pending directory and splits its items into the
// priority class and the rest, each in name order. ok is false when the
// directory cannot be read.
func (f *Forwarder) scanPending(skip map[string]bool) (priority, rest []string, ok bool) {
	entries, err := os.ReadDir(f.cfg.Queue.Pending)
	if err != nil {
		f.logger.Warn("read pending queue", "err", err)
		return nil, nil, false
	}
	for _, entry := range entries {
		name := entry.Name()
		// Shared pick/accounting predicate (review 2026-08-03 round-2 N2).
		if entry.IsDir() || !queuefile.IsItem(name) || skip[name] {
			continue
		}
		if f.isPriority(name) {
			priority = append(priority, name)
		} else {
			rest = append(rest, name)
		}
	}
	sort.Strings(priority)
	sort.Strings(rest)
	return priority, rest, true
}

// isPriority matches the adapter field of the item name against the priority
// list. A live item also matches its plain adapter name, so listing
// "codex-cli" keeps covering everything Codex.
func (f *Forwarder) isPriority(name string) bool {
	adapter, ok := queuefile.Adapter(name)
	if !ok {
		return false
	}
	plain := strings.TrimSuffix(adapter, queuefile.LiveSuffix)
	for _, p := range f.cfg.ForwardPriorityAdapters {
		if p == adapter || p == plain {
			return true
		}
	}
	return false
}

func (f *Forwarder) inflight(name string) string {
	return filepath.Join(f.cfg.Queue.Inflight, name)
}

func (f *Forwarder) requeue(items ...item) {
	for _, it := range items {
		if err := os.Rename(f.inflight(it.name), filepath.Join(f.cfg.Queue.Pending, it.name)); err != nil {
			f.logger.Warn("requeue item after failure", "file", it.name, "err", err)
		}
	}
}

func (f *Forwarder) remove(it item) {
	if err := os.Remove(f.inflight(it.name)); err != nil {
		f.logger.Warn("remove forwarded queue file", "file", it.name, "err", err)
	}
}

// success records n items the hub took and lets the next batch grow back.
func (f *Forwarder) success(n int) {
	f.status.ForwardedTotal += int64(n)
	f.status.LastSuccessEpoch = time.Now().Unix()
	f.status.ConsecutiveFailures = 0
	f.status.LastError = ""
	f.status.LastErrorEpoch = 0
	f.batchLimit = min(batchMaxItems, 2*f.batchLimit)
}

// batchFailure returns a whole batch to pending/: nothing in the answer proves
// that the hub took any of it. Always false, the cycle must stop.
func (f *Forwarder) batchFailure(items []item, err error) bool {
	f.requeue(items...)
	f.batchLimit = max(1, len(items)/2)
	f.systemicFailure(items[0].name, fmt.Errorf("batch of %d: %w", len(items), err))
	return false
}

// sendOne pushes one claimed item through POST /v1/events. Returns false when
// the cycle must stop (systemic failure).
func (f *Forwarder) sendOne(ctx context.Context, it item) bool {
	status, respBody, err := f.post(ctx, "/events", requestTimeout, it.body)
	if err != nil {
		f.requeue(it)
		f.systemicFailure(it.name, err)
		return false
	}
	if acked(status, respBody) {
		f.remove(it)
		f.success(1)
		return true
	}
	if itemFault(status) {
		// Per-item poison: the hub refused this body. Same failed/ + sidecar
		// shape as the drainer, so depth counters and the TTL reaper apply.
		f.poison(f.inflight(it.name), it.name, fmt.Sprintf("hub rejected: status=%d body=%.200s", status, respBody))
		return true
	}
	f.requeue(it)
	f.systemicFailure(it.name, fmt.Errorf("hub ack missing: status=%d body=%.200s", status, respBody))
	return false
}

// itemFault reports whether a status blames the body that was sent. Auth
// (401/403), timeout (408) and rate limiting (425/429) are 4xx that say
// nothing about it: the same bytes can succeed later.
func itemFault(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden,
		http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return status >= 400 && status < 500
}

// batchBody joins the envelopes as they are on disk: the hub sees each one's
// own bytes, as on the single route.
func batchBody(items []item) []byte {
	size := len(batchHead) + len(batchTail) + len(items)
	for _, it := range items {
		size += len(it.body)
	}
	b := append(make([]byte, 0, size), batchHead...)
	for i, it := range items {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, it.body...)
	}
	return append(b, batchTail...)
}

// hubItemRE matches the queue file names a hub can answer with: the characters
// queuewriter.queueFileNameAt writes, and the suffix queuefile.IsItem needs for
// the hub to process the file. The stamp and hash fields are not checked, so a
// hub may change them.
var hubItemRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*\.json$`)

type rejection struct {
	Reason string
	Status int
}

// parseBatchAck reads a 202 batch answer for n items and returns the rejected
// ones by index. Every item must be accounted for exactly once, as a queued
// file name or as a rejected index; anything else is an error, because
// deleting local files on a guess would lose them. A blank string, or any other
// that cannot name a hub queue file, proves nothing. One queued name is one
// durable file at the hub, so a name listed twice proves custody of one item,
// not two, and does not say which.
func parseBatchAck(body string, n int) (map[int]rejection, error) {
	var ack struct {
		Queued   []string `json:"queued"`
		Rejected []struct {
			Index  *int   `json:"index"`
			Reason string `json:"reason"`
			Status int    `json:"status"`
		} `json:"rejected"`
	}
	if err := json.Unmarshal([]byte(body), &ack); err != nil {
		return nil, err
	}
	if len(ack.Queued)+len(ack.Rejected) != n {
		return nil, fmt.Errorf("%d queued and %d rejected for %d sent", len(ack.Queued), len(ack.Rejected), n)
	}
	names := make(map[string]bool, len(ack.Queued))
	for _, name := range ack.Queued {
		if !hubItemRE.MatchString(name) {
			return nil, fmt.Errorf("%.200q is not a queue file name", name)
		}
		if names[name] {
			return nil, fmt.Errorf("%q queued twice", name)
		}
		names[name] = true
	}
	rejected := make(map[int]rejection, len(ack.Rejected))
	for _, r := range ack.Rejected {
		if r.Index == nil || *r.Index < 0 || *r.Index >= n {
			return nil, errors.New("rejected entry without a valid index")
		}
		if _, dup := rejected[*r.Index]; dup {
			return nil, fmt.Errorf("index %d rejected twice", *r.Index)
		}
		rejected[*r.Index] = rejection{Reason: r.Reason, Status: r.Status}
	}
	return rejected, nil
}

// post sends one request and returns the answer. An answer that did not arrive
// whole is an error, whatever its status and however complete the part that did
// arrive looks: callers delete local files on it.
func (f *Forwarder) post(ctx context.Context, path string, timeout time.Duration, body []byte) (int, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url := strings.TrimRight(f.cfg.ForwardURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, "", fmt.Errorf("read hub answer: status=%d: %w", resp.StatusCode, err)
	}
	// Past the cap the rest is unread. An ack is then unproven; any other
	// status is a verdict without its body, which only feeds the error text.
	if len(respBody) > maxResponseBytes && resp.StatusCode == http.StatusAccepted {
		return 0, "", fmt.Errorf("hub ack longer than %d bytes", maxResponseBytes)
	}
	return resp.StatusCode, string(respBody), nil
}

// acked reports whether the hub response is the queue-accept ack: 202 with a
// JSON body carrying "queued": true (memoire:D138 echo). Anything less —
// wrong status, unparseable body, queued absent or false — is NOT custody
// transfer and the local copy must survive.
func acked(status int, body string) bool {
	if status != http.StatusAccepted {
		return false
	}
	var ack struct {
		Queued bool `json:"queued"`
	}
	if err := json.Unmarshal([]byte(body), &ack); err != nil {
		return false
	}
	return ack.Queued
}

func (f *Forwarder) systemicFailure(name string, err error) {
	f.status.ConsecutiveFailures++
	f.status.LastError = err.Error()
	f.status.LastErrorEpoch = time.Now().Unix()
	f.logger.Warn("forward failed; item kept in pending",
		"file", name, "err", err, "consecutive_failures", f.status.ConsecutiveFailures)
}

func (f *Forwarder) poison(path, name, reason string) {
	failed := filepath.Join(f.cfg.Queue.Failed, name)
	if err := os.Rename(path, failed); err != nil {
		f.logger.Warn("move rejected item to failed", "file", name, "reason", reason, "err", err)
		return
	}
	body, _ := json.MarshalIndent(map[string]any{
		"reason":          reason,
		"failed_at_epoch": time.Now().Unix(),
	}, "", "  ")
	body = append(body, '\n')
	_ = os.WriteFile(failed+".error.json", body, 0o600)
	f.logger.Warn("queue item rejected by hub", "file", name, "reason", reason)
}

// StatusPath is where the forwarder persists Status for client-side readers.
func StatusPath(cfg config.Config) string {
	return filepath.Join(cfg.Home, "forward-status.json")
}

func (f *Forwarder) writeStatus() {
	body, err := json.MarshalIndent(f.status, "", "  ")
	if err != nil {
		return
	}
	body = append(body, '\n')
	path := StatusPath(f.cfg)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		f.logger.Warn("write forward status", "err", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		f.logger.Warn("rename forward status", "err", err)
	}
}

// Depths reports the client-visible queue counters, mirroring the /v1/health
// queue_depth family (memoire:D136): failed depth excludes .error.json
// sidecars so one poison item reports as depth 1.
type Depths struct {
	PendingDepth            int   `json:"pending_depth"`
	InflightDepth           int   `json:"inflight_depth"`
	FailedDepth             int   `json:"failed_depth"`
	UnfinishedDepth         int   `json:"unfinished_depth"` // see queuefile.Unfinished
	OldestPendingAgeSeconds int64 `json:"oldest_pending_age_seconds"`
}

func MeasureDepths(cfg config.Config) Depths {
	return Depths{
		PendingDepth:            countFiles(cfg.Queue.Pending, false),
		InflightDepth:           countFiles(cfg.Queue.Inflight, false),
		FailedDepth:             countFiles(cfg.Queue.Failed, true),
		UnfinishedDepth:         queuefile.Unfinished(cfg.Queue.Pending),
		OldestPendingAgeSeconds: oldestAgeSeconds(cfg.Queue.Pending),
	}
}

func countFiles(dir string, excludeSidecars bool) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, entry := range entries {
		// queuefile.IsItem is the shared pick/accounting predicate: status
		// counts exactly what a consumer would process, so a crash-leaked
		// temp is invisible and a pickable item never is (review
		// 2026-08-03 F3 + round-2 N2).
		if entry.IsDir() || !queuefile.IsItem(entry.Name()) {
			continue
		}
		if excludeSidecars && queuefile.IsErrorSidecar(entry.Name()) {
			continue
		}
		n++
	}
	return n
}

func oldestAgeSeconds(dir string) int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var oldest time.Time
	for _, entry := range entries {
		if entry.IsDir() || !queuefile.IsItem(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if oldest.IsZero() || info.ModTime().Before(oldest) {
			oldest = info.ModTime()
		}
	}
	if oldest.IsZero() {
		return 0
	}
	return int64(time.Since(oldest).Seconds())
}
