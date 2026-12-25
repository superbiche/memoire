// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package drainer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"memoire/services/api/internal/config"
	"memoire/services/api/internal/db"
	"memoire/services/api/internal/queuefile"
	"memoire/services/api/internal/queuewriter"
	"memoire/services/api/internal/rawstore"
)

// eventStore is what the drainer needs of *db.Store.
type eventStore interface {
	IsNoOpDuplicate(ctx context.Context, in db.EventInput) (bool, error)
	Ingest(ctx context.Context, in db.EventInput) (db.IngestResult, error)
	Audit(ctx context.Context, action, resourceType, resourceID string, details any) error
}

// Drainer moves queue items into the store. An item goes to failed/, where the
// TTL deletes it after a while, only for its own content: an envelope that cannot
// be read as an event, or an event the store refuses. When the store or the disk
// cannot take an item for another reason (a database restart, a failover, a full
// disk; see db.Unavailable), the item returns to pending/, the cycle stops and the
// next one waits longer, up to retryCap. Items that failed this way are tried after
// the others, each at its own growing interval, so one that keeps failing while the
// store takes the rest neither blocks the queue nor is lost.
type Drainer struct {
	cfg    config.Config
	store  eventStore
	logger *slog.Logger
	state  *state
}

type state struct {
	sweeper  queuewriter.Sweeper
	retries  map[string]retry // by item name, for the items now in pending/
	failures int              // cycles stopped in a row without an item taken
	resume   time.Time        // no cycle before
}

type retry struct {
	tries int
	due   time.Time
}

const (
	retryBase = 2 * time.Second
	retryCap  = time.Minute
)

// retryDelay is the wait after the nth failure in a row.
func retryDelay(n int) time.Duration {
	d := retryBase
	for ; n > 1 && d < retryCap; n-- {
		d *= 2
	}
	return min(d, retryCap)
}

func New(cfg config.Config, store *db.Store, logger *slog.Logger) Drainer {
	return Drainer{cfg: cfg, store: store, logger: logger, state: &state{}}
}

func (d Drainer) Run(ctx context.Context) {
	d.reconcile(ctx)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var lastReap time.Time
	for {
		d.drain(ctx)
		if d.cfg.FailedTTLDays > 0 && time.Since(lastReap) >= time.Hour {
			d.ReapFailed(ctx)
			lastReap = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ReapFailed deletes queue/failed/ items older than the configured TTL
// (liaison:D97 decision 8: 30-day window to triage, then gone). Age is
// mtime-based on the BASE item: the failure move stamps it, and operator
// touch(1) on the item under investigation extends its life — item and
// .error.json sidecar live and die as a unit keyed on the item's mtime.
// Orphan sidecars (base item gone) are reaped on their own mtime.
func (d Drainer) ReapFailed(ctx context.Context) {
	items, sidecars := ReapFailedDir(d.logger, d.cfg.Queue.Failed, d.cfg.FailedTTLDays)
	if items > 0 || sidecars > 0 {
		_ = d.store.Audit(ctx, "queue.failed_reap", "queue", "failed", map[string]any{
			"items": items, "sidecars": sidecars, "ttl_days": d.cfg.FailedTTLDays,
		})
	}
}

// ReapFailedDir is the store-free reap core, exported so the forwarder can
// run the same TTL on a client machine where no drainer (and no SQLite
// audit surface) exists (slice-3 round-1 finding 4). Reaps are logged either
// way; only the hub topology additionally audits them.
func ReapFailedDir(logger *slog.Logger, failedDir string, ttlDays int) (int, int) {
	if ttlDays <= 0 {
		return 0, 0
	}
	cutoff := time.Now().Add(-time.Duration(ttlDays) * 24 * time.Hour)
	entries, err := os.ReadDir(failedDir)
	if err != nil {
		logger.Warn("read failed queue for reap", "err", err)
		return 0, 0
	}
	baseItems := map[string]os.DirEntry{}
	var sidecarEntries []os.DirEntry
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if queuefile.IsErrorSidecar(entry.Name()) {
			sidecarEntries = append(sidecarEntries, entry)
		} else {
			baseItems[entry.Name()] = entry
		}
	}
	expired := func(entry os.DirEntry) bool {
		info, err := entry.Info()
		return err == nil && info.ModTime().Before(cutoff)
	}
	remove := func(name string) bool {
		if err := os.Remove(filepath.Join(failedDir, name)); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				logger.Warn("reap failed queue item", "file", name, "err", err)
			}
			return false
		}
		return true
	}
	items, sidecars := 0, 0
	for name, entry := range baseItems {
		if !expired(entry) {
			continue
		}
		if remove(name) {
			items++
			if remove(name + ".error.json") {
				sidecars++
			}
		}
	}
	for _, entry := range sidecarEntries {
		base := strings.TrimSuffix(entry.Name(), ".error.json")
		if _, hasBase := baseItems[base]; hasBase {
			continue // unit rule above owns it, expired or not
		}
		if expired(entry) && remove(entry.Name()) {
			sidecars++
		}
	}
	if items > 0 || sidecars > 0 {
		logger.Info("reaped expired failed-queue items", "items", items, "sidecars", sidecars, "ttl_days", ttlDays)
	}
	return items, sidecars
}

func (d Drainer) RunOnce(ctx context.Context) {
	d.drain(ctx)
}

func (d Drainer) reconcile(ctx context.Context) {
	entries, err := os.ReadDir(d.cfg.Queue.Inflight)
	if err != nil {
		d.logger.Warn("read inflight queue", "err", err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		src := filepath.Join(d.cfg.Queue.Inflight, entry.Name())
		dst := filepath.Join(d.cfg.Queue.Pending, entry.Name())
		if err := os.Rename(src, dst); err != nil {
			d.logger.Warn("requeue inflight item", "file", entry.Name(), "err", err)
		}
	}
}

func (d Drainer) drain(ctx context.Context) {
	d.state.sweeper.Sweep(d.cfg.Queue.Pending, d.logger)
	if time.Now().Before(d.state.resume) {
		return
	}
	entries, err := os.ReadDir(d.cfg.Queue.Pending)
	if err != nil {
		d.logger.Warn("read pending queue", "err", err)
		return
	}
	var fresh, again []string
	retries := map[string]retry{}
	for _, entry := range entries {
		// queuefile.IsItem is the shared pick/accounting predicate: what
		// is drained here is exactly what health//metrics report as
		// backlog (review 2026-08-03 round-2 N2).
		name := entry.Name()
		if entry.IsDir() || !queuefile.IsItem(name) {
			continue
		}
		if r, ok := d.state.retries[name]; !ok {
			fresh = append(fresh, name)
		} else {
			retries[name] = r
			if !time.Now().Before(r.due) {
				again = append(again, name)
			}
		}
	}
	d.state.retries = retries
	sort.Strings(fresh)
	sort.Strings(again)
	for _, name := range append(fresh, again...) {
		if ctx.Err() != nil {
			return
		}
		err := d.process(ctx, name)
		if err == nil {
			delete(retries, name)
			d.state.failures = 0
			continue
		}
		if err := os.Rename(filepath.Join(d.cfg.Queue.Inflight, name), filepath.Join(d.cfg.Queue.Pending, name)); err != nil {
			d.logger.Warn("requeue item after failure", "file", name, "err", err)
		}
		if ctx.Err() != nil {
			return // this process is stopping: no fault of the store
		}
		d.state.failures++
		tries := retries[name].tries + 1
		now, wait := time.Now(), retryDelay(d.state.failures)
		retries[name] = retry{tries: tries, due: now.Add(retryDelay(tries))}
		d.state.resume = now.Add(wait)
		d.logger.Warn("event not stored; item kept in pending", "file", name, "err", err, "tries", tries, "next_cycle_in", wait)
		return
	}
}

// process takes one item out of the queue: stored, or set aside in failed/ for
// its content. It returns an error, with the item in inflight/, when the item
// could not be handled for a reason that is not its content.
func (d Drainer) process(ctx context.Context, name string) error {
	pending := filepath.Join(d.cfg.Queue.Pending, name)
	inflight := filepath.Join(d.cfg.Queue.Inflight, name)
	if err := os.Rename(pending, inflight); err != nil {
		return nil
	}

	b, err := os.ReadFile(inflight)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	event, err := NormalizeEnvelope(b)
	if err != nil {
		// A malformed item keeps its raw custody copy (forensics), as before.
		if rerr := d.copyRaw(inflight, name); rerr != nil {
			return fmt.Errorf("raw: %w", rerr)
		}
		d.fail(inflight, name, "envelope: "+err.Error())
		return nil
	}
	// Operator ruling a65: an exact duplicate — key already stored AND its
	// session known, so Ingest writes nothing — gets no raw/ copy. First
	// write wins; raw/ stays a complete replay source. Raw is written BEFORE
	// ingest for everything else, so a stored event always has custody. A
	// failed probe falls back to copying.
	noop, perr := d.store.IsNoOpDuplicate(ctx, event)
	if perr != nil || !noop {
		if err := d.copyRaw(inflight, name); err != nil {
			return fmt.Errorf("raw: %w", err)
		}
	}
	res, err := d.store.Ingest(ctx, event)
	if err != nil {
		if ctx.Err() != nil || db.Unavailable(err) {
			return fmt.Errorf("ingest: %w", err)
		}
		d.fail(inflight, name, "ingest: "+err.Error())
		return nil
	}
	if noop && perr == nil && !res.Duplicate {
		// Cannot happen with one drainer and a quiesced purge; if it does,
		// restore custody for the event that was just stored.
		d.logger.Warn("duplicate probe disagreed with ingest; copying raw", "file", name, "event_id", res.ID)
		if err := d.copyRaw(inflight, name); err != nil {
			d.logger.Error("raw custody copy after ingest failed", "file", name, "err", err)
		}
	}
	if err := os.Remove(inflight); err != nil {
		d.logger.Warn("remove ingested queue file", "file", name, "event_id", res.ID, "err", err)
	}
	return nil
}

func (d Drainer) fail(path, name, reason string) {
	failed := filepath.Join(d.cfg.Queue.Failed, name)
	if err := os.Rename(path, failed); err != nil {
		d.logger.Warn("move queue item to failed", "file", name, "reason", reason, "err", err)
		return
	}
	body, _ := json.MarshalIndent(map[string]any{
		"reason":          reason,
		"failed_at_epoch": time.Now().Unix(),
	}, "", "  ")
	body = append(body, '\n')
	_ = os.WriteFile(failed+".error.json", body, 0o600)
	d.logger.Warn("queue item failed", "file", name, "reason", reason)
}

// beforeRawPublish is a test seam: it runs after the raw copy is complete
// and synced in the staging dir, before it becomes visible in raw/.
var beforeRawPublish = func() {}

// copyRaw publishes the queue item into raw/ custody. The copy is staged in
// rawstore.IncomingDir (beside raw/, same filesystem), fsynced, then linked
// to its final name: raw/ only ever shows a complete file, so the packer
// can never pack a prefix of a file still being written (cold-archive
// review R4). link(2) refuses an existing name, which keeps the original
// first-copy-wins semantics of O_EXCL.
func (d Drainer) copyRaw(src, name string) error {
	if err := os.MkdirAll(d.cfg.Raw, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(d.cfg.Raw, name)
	if _, err := os.Lstat(dst); err == nil {
		return nil
	}
	stage := rawstore.IncomingDir(d.cfg.Raw)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(stage, name+".*.tmp")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp)
	if err := out.Chmod(0o600); err != nil {
		_ = out.Close()
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	beforeRawPublish()
	if err := os.Link(tmp, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	_ = syncDir(d.cfg.Raw)
	return nil
}

// NormalizeEnvelope maps a queue/raw envelope to the canonical EventInput —
// including the source_event_id fallback derivation. Exported so memoire-purge
// matches raw/queue files by the exact identity ingest would assign them
// (envelopes from direct HTTP producers may omit source_event_id on disk).
// An envelope without received_at is stamped with the current time, which is
// right only while it is being received; a reader of old custody uses
// ParseEnvelope and picks its own fallback.
func NormalizeEnvelope(b []byte) (db.EventInput, error) {
	event, err := ParseEnvelope(b)
	if err != nil {
		return db.EventInput{}, err
	}
	if event.ReceivedAtEpoch == 0 {
		event.ReceivedAtEpoch = time.Now().Unix()
	}
	return event, nil
}

// ParseEnvelope is NormalizeEnvelope without the clock: ReceivedAtEpoch stays
// 0 when the envelope carries no received_at.
func ParseEnvelope(b []byte) (db.EventInput, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return db.EventInput{}, err
	}
	var event db.EventInput
	if err := json.Unmarshal(b, &event); err != nil {
		return db.EventInput{}, err
	}
	if event.SchemaVersion != 1 {
		return db.EventInput{}, fmt.Errorf("unsupported schema_version %d", event.SchemaVersion)
	}
	if event.SourceAdapter == "" && event.ProducerID != "" {
		event.SourceAdapter = event.ProducerID
	}
	if event.Project == "" || event.SessionID == "" || event.SourceAdapter == "" || event.EventType == "" {
		return db.EventInput{}, errors.New("project, session_id, source_adapter or producer_id, and event_type are required")
	}
	payload, ok := raw["payload"]
	if !ok {
		return db.EventInput{}, errors.New("payload is required")
	}
	if !json.Valid(payload) {
		return db.EventInput{}, errors.New("payload must be valid JSON")
	}
	event.Payload = payload
	if len(event.Metadata) > 0 && !json.Valid(event.Metadata) {
		return db.EventInput{}, errors.New("metadata must be valid JSON")
	}
	if event.SourceEventID == "" {
		event.SourceEventID = deriveSourceEventID(event)
	}
	if event.SourceEventID == "" {
		return db.EventInput{}, errors.New("source_event_id is required or must be derivable")
	}
	return event, nil
}

func deriveSourceEventID(event db.EventInput) string {
	toolUseID := payloadString(event.Payload, "tool_use_id", "toolUseID", "tool_use.id")
	userPrompt := payloadString(event.Payload, "prompt", "user_prompt", "userPrompt", "message", "text")
	switch {
	case strings.Contains(strings.ToLower(event.EventType), "posttooluse") && toolUseID != "":
		return "derived-" + hashString(event.SessionID+":"+toolUseID)
	case strings.Contains(strings.ToLower(event.EventType), "userpromptsubmit") && userPrompt != "":
		return "derived-" + hashString(event.SessionID+":"+event.EventType+":"+userPrompt)
	case event.EventType == "session_start" || event.EventType == "session_end":
		return "derived-" + hashString(event.SessionID+":"+event.EventType)
	default:
		return "derived-" + canonicalEventHash(event)
	}
}

func payloadString(payload json.RawMessage, keys ...string) string {
	var v map[string]any
	if err := json.Unmarshal(payload, &v); err != nil {
		return ""
	}
	for _, key := range keys {
		if strings.Contains(key, ".") {
			parts := strings.Split(key, ".")
			var cur any = v
			for _, part := range parts {
				m, ok := cur.(map[string]any)
				if !ok {
					cur = nil
					break
				}
				cur = m[part]
			}
			if s, ok := cur.(string); ok && s != "" {
				return s
			}
			continue
		}
		if s, ok := v[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func canonicalEventHash(event db.EventInput) string {
	var payload any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		payload = string(event.Payload)
	}
	stable := struct {
		SchemaVersion int    `json:"schema_version"`
		Project       string `json:"project"`
		SessionID     string `json:"session_id"`
		SourceAdapter string `json:"source_adapter"`
		ProducerID    string `json:"producer_id,omitempty"`
		EventType     string `json:"event_type"`
		Payload       any    `json:"payload"`
	}{
		SchemaVersion: event.SchemaVersion,
		Project:       event.Project,
		SessionID:     event.SessionID,
		SourceAdapter: event.SourceAdapter,
		ProducerID:    event.ProducerID,
		EventType:     event.EventType,
		Payload:       payload,
	}
	b, _ := json.Marshal(stable)
	return hashBytes(b)
}

func hashString(s string) string {
	return hashBytes([]byte(s))
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
