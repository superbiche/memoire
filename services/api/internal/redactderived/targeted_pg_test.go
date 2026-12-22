// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Michel Tomas

package redactderived

// Postgres legs of the targeted mode, and the evidence for running it beside
// a live hub: what happens when a hub write meets the same rows before,
// during and after the tool holds them.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"memoire/services/api/internal/db"
	"memoire/services/api/internal/redact/redacttest"
)

func newTargetedPG(t *testing.T) (string, *sql.DB, []int64) {
	t.Helper()
	dsn, pg := newPGStore(t)
	return dsn, pg, seedTargeted(t, pg)
}

func TestPGTargetedRun(t *testing.T) {
	dsn, pg, ids := newTargetedPG(t)
	checkTargeted(t, dsn, pg, ids)
}

func TestPGTargetedReportsMissingAndUnredactable(t *testing.T) {
	dsn, pg, ids := newTargetedPG(t)
	checkMissingAndUnredactable(t, dsn, pg, ids)
}

// Only the embeddings of the rewritten observations go; search follows.
func TestPGTargetedInvalidatesOnlySelectedEmbeddings(t *testing.T) {
	dsn, pg, ids := newTargetedPG(t)
	if _, err := pg.Exec(`INSERT INTO observation_embeddings_pg(observation_id, model, dim, embedding, text_hash, embedded_at_epoch)
		SELECT id, 'test-model', 384, array_fill(0.1::real, ARRAY[384])::vector, 'h', 100 FROM observations`); err != nil {
		t.Fatal(err)
	}
	var before, after int
	count := `SELECT count(*) FROM observation_embeddings_pg`
	if err := pg.QueryRow(count).Scan(&before); err != nil {
		t.Fatal(err)
	}
	r, err := Run(context.Background(), Options{DBPath: dsn, RedactionKeyPath: keyPath(t), Apply: true, EventIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(count).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if want := 2 * len(ids); before-after != want || r.Tables["observations"].EmbeddingsInvalidated != want {
		t.Fatalf("embeddings deleted = %d, reported = %d, want %d", before-after, r.Tables["observations"].EmbeddingsInvalidated, want)
	}
	if n := tsvCount(t, pg, redacttest.V8Shapes()[4].Value); n != 0 {
		t.Fatalf("text_tsv still finds a redacted value in %d rows", n)
	}
}

// waitForLockWait returns once a session of this database waits on a lock.
func waitForLockWait(t *testing.T, pg *sql.DB) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var n int
		if err := pg.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
	}
	t.Fatal("no session ever waited on a lock")
}

// A writer got there first: the run waits for it, then redacts the version
// that writer committed. Nothing it wrote is lost.
func TestPGTargetedReadsTheRowAWriterJustCommitted(t *testing.T) {
	dsn, pg, ids := newTargetedPG(t)
	late := redacttest.V8Shapes()[1]
	tx, err := pg.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE events SET text = $1, deleted_at_epoch = 777 WHERE id = $2`, "late edit "+late.Value, ids[0]); err != nil {
		t.Fatal(err)
	}
	kp := keyPath(t)
	done := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), Options{DBPath: dsn, RedactionKeyPath: kp, Apply: true, EventIDs: ids})
		done <- err
	}()
	waitForLockWait(t, pg)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var text string
	var deleted int64
	if err := pg.QueryRow(`SELECT text, deleted_at_epoch FROM events WHERE id = $1`, ids[0]).Scan(&text, &deleted); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "late edit [REDACTED:"+late.Rule+":") || deleted != 777 {
		t.Fatalf("text = %q, deleted_at_epoch = %d: the concurrent write was lost or left readable", text, deleted)
	}
}

// The hub writes while the run holds its rows: an ingest goes through at
// once, an embedding insert too, and a delete of a selected event waits, then
// lands on the redacted row.
func TestPGTargetedBesideALiveHub(t *testing.T) {
	dsn, pg, ids := newTargetedPG(t)
	hub, err := db.Open(dsn, "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Close()

	deleted := make(chan error, 1)
	afterTargetedScan = func(table string) {
		if table != "observations" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := hub.Ingest(ctx, db.EventInput{SchemaVersion: 1, Project: "memoire", SessionID: "s1", SourceAdapter: "manual",
			SourceEventID: "during", EventType: "note", OccurredAtEpoch: 100, Payload: []byte(`{}`), Text: "ingested meanwhile"}); err != nil {
			t.Errorf("an ingest during the run failed: %v", err)
		}
		if _, err := pg.ExecContext(ctx, fmt.Sprintf(`INSERT INTO observation_embeddings_pg(observation_id, model, dim, embedding, text_hash, embedded_at_epoch)
			VALUES (%d, 'test-model', 384, array_fill(0.1::real, ARRAY[384])::vector, 'old', 100)`, derivedBase)); err != nil {
			t.Errorf("an embedding insert during the run failed: %v", err)
		}
		go func() { deleted <- hub.DeleteEvent(context.Background(), ids[0]) }()
		waitForLockWait(t, pg)
	}
	defer func() { afterTargetedScan = func(string) {} }()

	if _, err := Run(context.Background(), Options{DBPath: dsn, RedactionKeyPath: keyPath(t), Apply: true, EventIDs: ids}); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("the waiting delete failed: %v", err)
	}
	for _, q := range []string{
		`SELECT text || payload_json, COALESCE(deleted_at_epoch, 0) FROM events WHERE id = %d`,
		`SELECT text, COALESCE(deleted_at_epoch, 0) FROM observations WHERE event_id = %d`,
	} {
		var text string
		var at int64
		if err := pg.QueryRow(fmt.Sprintf(q, ids[0])).Scan(&text, &at); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, "SyntheticFiller") || !strings.Contains(text, "[REDACTED:") || at == 0 {
			t.Fatalf("after both: text = %q, deleted_at_epoch = %d; want redacted and deleted", text, at)
		}
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM events WHERE text = 'ingested meanwhile'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the event ingested during the run: %d rows, err %v", n, err)
	}
}

// What the attestation is for, and what happens without it: a derivation that
// read the old text inserts its observation, and a review quotes it, while the
// run holds its rows. The run must not report success; the next one finishes.
func TestPGTargetedReportsWhatADerivationInserted(t *testing.T) {
	dsn, pg, ids := newTargetedPG(t)
	dropLinkedValues(t, pg)
	const lateObs = 399
	afterTargetedScan = func(table string) {
		if table != "observations" {
			return
		}
		value := redacttest.V8Shapes()[0].Value
		for _, q := range []string{
			fmt.Sprintf(`INSERT INTO observations(id, project, session_id, kind, text, occurred_at_epoch, created_at_epoch, meta_json, provenance, content_hash)
				VALUES (%d, 'memoire', 's1', 'fact', 'late %s', 100, 100, '{}', 'inferred', 'late')`, lateObs, value),
			fmt.Sprintf(`INSERT INTO observation_source_events(observation_id, event_id, created_at_epoch) VALUES (%d, %d, 100)`, lateObs, ids[0]),
			fmt.Sprintf(`INSERT INTO observation_review_log(observation_id, from_state, to_state, actor, reason_text, occurred_at_epoch)
				VALUES (%d, 'proposed', 'accepted', 'local', 'quotes %s', 100)`, lateObs, value),
		} {
			if _, err := pg.Exec(q); err != nil {
				t.Errorf("insert during the run: %v", err)
			}
		}
	}
	defer func() { afterTargetedScan = func(string) {} }()
	opts := Options{DBPath: dsn, RedactionKeyPath: keyPath(t), Apply: true, EventIDs: ids}
	r, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	why := r.Selection.Incomplete()
	if r.Selection.StillReadable["observations"] != 1 || len(r.Selection.StillReadable) != 1 || !strings.Contains(why, "1 row(s) of observations") {
		t.Fatalf("still_readable = %v, Incomplete() = %q: the late observation is not reported", r.Selection.StillReadable, why)
	}
	if !strings.Contains(why, "observation_review_log") {
		t.Fatalf("Incomplete() = %q: the late review is not reported", why)
	}

	afterTargetedScan = func(string) {}
	if _, err := pg.Exec("DELETE FROM observation_review_log"); err != nil {
		t.Fatal(err)
	}
	if r, err = Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if r.TotalChanged != 1 || r.Selection.Incomplete() != "" {
		t.Fatalf("second run: total_changed = %d, Incomplete() = %q, want 1 and nothing", r.TotalChanged, r.Selection.Incomplete())
	}
}

// A linked row the redactor refuses, written during the run, is in the report.
func TestPGTargetedReportsALateUnredactableLinkedRow(t *testing.T) {
	dsn, pg, ids := newTargetedPG(t)
	dropLinkedValues(t, pg)
	afterTargetedScan = func(table string) {
		if table != "observations" {
			return
		}
		if _, err := pg.Exec(`INSERT INTO audit_log(action, resource_type, resource_id, details_json, created_at_epoch)
			VALUES ('observation.review', 'observation', $1, $2, 100)`, fmt.Sprint(derivedBase), deepDoc()); err != nil {
			t.Errorf("insert during the run: %v", err)
		}
	}
	defer func() { afterTargetedScan = func(string) {} }()
	r, err := Run(context.Background(), Options{DBPath: dsn, RedactionKeyPath: keyPath(t), Apply: true, EventIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	rows := r.Selection.UnredactableRows
	if len(rows) != 1 || rows[0].Table != "audit_log" || r.Selection.Incomplete() == "" {
		t.Fatalf("unredactable_rows = %+v, Incomplete() = %q, want the late audit_log row", rows, r.Selection.Incomplete())
	}
}

// One transaction: a failure on the observations leaves the events as they were.
func TestPGTargetedApplyIsAtomic(t *testing.T) {
	dsn, pg, ids := newTargetedPG(t)
	for _, s := range []string{
		`CREATE FUNCTION targeted_test_refuse() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'test: refused'; END; $$ LANGUAGE plpgsql`,
		`CREATE TRIGGER targeted_test_refuse BEFORE UPDATE ON observations FOR EACH ROW EXECUTE FUNCTION targeted_test_refuse()`,
	} {
		if _, err := pg.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	before := targetRows(t, pg, true)
	if _, err := Run(context.Background(), Options{DBPath: dsn, RedactionKeyPath: keyPath(t), Apply: true, EventIDs: ids}); err == nil {
		t.Fatal("the run must surface the failure")
	}
	if targetRows(t, pg, true) != before {
		t.Fatal("a failed targeted apply left rows rewritten")
	}
}
