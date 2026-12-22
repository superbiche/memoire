// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Michel Tomas

package redactderived

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"memoire/services/api/internal/derive"
	"memoire/services/api/internal/redact/redacttest"
)

// The targeted fixture, on top of fixtureStmts (whose own secrets are all
// outside the selection). Shape i sits in event 100+i, in its raw projection
// (observation 200+i) and in a derived observation (300+i, linked only by
// observation_source_events). Event 150 holds shape 0 and is never selected;
// observation 350 derives from it.
const (
	eventBase    = 100
	rawBase      = 200
	derivedBase  = 300
	outsideEvent = 150
	outsideObs   = 350
)

func seedTargeted(t *testing.T, conn *sql.DB) []int64 {
	t.Helper()
	exec := func(q string) {
		t.Helper()
		if _, err := conn.Exec(q); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	add := func(event, raw, derived int, value string) {
		text := "saw " + value + " here"
		hash, err := derive.CanonicalContentHash("memoire", "fact", text)
		if err != nil {
			t.Fatal(err)
		}
		// The spacing inside the JSON is deliberate: an untouched row must
		// keep it, a rewritten one may not.
		exec(fmt.Sprintf(`INSERT INTO events(id, idempotency_key, session_id, project, source_adapter, event_type, cwd,
			payload_json, text, occurred_at_epoch, received_at_epoch, meta_json)
			VALUES (%d, 't%d', 's1', 'memoire', 'manual', 'note', '/x', '{ "note" : "%s" }', '%s', 100, 100, '{ "k" : 1 }')`,
			event, event, value, text))
		if raw != 0 {
			exec(fmt.Sprintf(`INSERT INTO observations(id, event_id, project, session_id, kind, text, occurred_at_epoch,
				created_at_epoch, meta_json, provenance) VALUES (%d, %d, 'memoire', 's1', 'raw', '%s', 100, 100, '{}', 'observed')`,
				raw, event, text))
		}
		exec(fmt.Sprintf(`INSERT INTO observations(id, project, session_id, kind, text, occurred_at_epoch,
			created_at_epoch, meta_json, provenance, content_hash)
			VALUES (%d, 'memoire', 's1', 'fact', '%s', 100, 100, '{}', 'inferred', '%s')`, derived, text, hash))
		exec(fmt.Sprintf(`INSERT INTO observation_source_events(observation_id, event_id, created_at_epoch) VALUES (%d, %d, 100)`,
			derived, event))
	}
	shapes := redacttest.V8Shapes()
	var ids []int64
	for i, s := range shapes {
		add(eventBase+i, rawBase+i, derivedBase+i, s.Value)
		ids = append(ids, int64(eventBase+i))
	}
	add(outsideEvent, 0, outsideObs, shapes[0].Value)
	// Text derived from the selection in a table a targeted run only reports.
	exec(fmt.Sprintf(`INSERT INTO observation_review_log(observation_id, from_state, to_state, actor, reason_text, occurred_at_epoch)
		VALUES (%d, 'proposed', 'accepted', 'local', 'quotes %s', 100)`, derivedBase, shapes[0].Value))
	exec(fmt.Sprintf(`INSERT INTO observation_usage(observation_id, event_id, session_id, project, verdict, reason, occurred_at_epoch)
		VALUES (%d, 1, 's1', 'memoire', 'used', 'quotes %s', 100)`, derivedBase, shapes[0].Value))
	exec(fmt.Sprintf(`INSERT INTO audit_log(action, resource_type, resource_id, details_json, created_at_epoch)
		VALUES ('observation.review', 'observation', '%d', '{"reason_text":"quotes %s"}', 100)`, derivedBase, shapes[0].Value))
	return ids
}

func newTargetedSQLite(t *testing.T) (string, *sql.DB, []int64) {
	t.Helper()
	dbPath := openFixture(t)
	conn := openSQLite(t, dbPath)
	return dbPath, conn, seedTargeted(t, conn)
}

// dropLinkedValues removes every value from the tables a targeted run only
// reports: the quotes above, and the one fixtureStmts puts in the session.
func dropLinkedValues(t *testing.T, conn *sql.DB) {
	t.Helper()
	for _, q := range []string{
		`DELETE FROM observation_review_log`, `DELETE FROM observation_usage`, `DELETE FROM audit_log`,
		`UPDATE sessions SET meta_json = '{}'`,
	} {
		if _, err := conn.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// splitRows separates the store image into the rows a targeted run over ids
// may rewrite and all the others.
func splitRows(t *testing.T, conn *sql.DB) (selected, others string) {
	t.Helper()
	var in, out strings.Builder
	for _, tg := range targets {
		cols := append([]string{tg.idCol}, Targets()[tg.table]...)
		if tg.table == "observations" {
			cols = append(cols, "content_hash")
		}
		for i, c := range cols {
			cols[i] = "COALESCE(CAST(" + c + " AS TEXT), '<NULL>')"
		}
		rows, err := conn.Query("SELECT " + strings.Join(cols, " || '|' || ") + ", CAST(" + tg.idCol + " AS TEXT) FROM " + tg.table + " ORDER BY " + tg.idCol)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line, id string
			if err := rows.Scan(&line, &id); err != nil {
				t.Fatal(err)
			}
			n := 0
			_, _ = fmt.Sscan(id, &n)
			dst := &out
			if tg.table == "events" && n >= eventBase && n < outsideEvent ||
				tg.table == "observations" && n >= rawBase && n < outsideObs {
				dst = &in
			}
			dst.WriteString(tg.table + ": " + line + "\n")
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return in.String(), out.String()
}

// checkTargeted is the engine-neutral contract of a targeted run.
func checkTargeted(t *testing.T, db string, conn *sql.DB, ids []int64) {
	t.Helper()
	kp := keyPath(t)
	run := func(apply bool) Report {
		t.Helper()
		r, err := Run(context.Background(), Options{DBPath: db, RedactionKeyPath: kp, Apply: apply, EventIDs: ids})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	shapes := redacttest.V8Shapes()
	selBefore, othersBefore := splitRows(t, conn)

	dry := run(false)
	if s, o := splitRows(t, conn); s != selBefore || o != othersBefore {
		t.Fatal("a targeted dry-run changed the store")
	}
	if dry.Applied || dry.TotalChanged != 3*len(shapes) {
		t.Fatalf("dry-run applied=%v total_changed=%d, want false/%d", dry.Applied, dry.TotalChanged, 3*len(shapes))
	}
	if len(dry.Tables) != 2 {
		t.Fatalf("tables covered = %v, want events and observations only", dry.Tables)
	}
	for _, table := range []string{"observation_review_log", "observation_usage", "audit_log"} {
		if got := dry.Selection.LinkedNotRewritten[table].RowsChanged; got != 1 {
			t.Errorf("linked_not_rewritten[%s].rows_changed = %d, want 1", table, got)
		}
	}
	// Text that stays readable is never a clean result, dry-run included.
	if why := dry.Selection.Incomplete(); !strings.Contains(why, "observation_review_log") ||
		!strings.Contains(why, "observation_usage") || !strings.Contains(why, "audit_log") {
		t.Errorf("Incomplete() = %q, want the three tables that keep a value", why)
	}
	if len(dry.Selection.LinkedNotRewritten) != len(targets)-2 {
		t.Errorf("linked_not_rewritten names %d tables, want every other target (%d)", len(dry.Selection.LinkedNotRewritten), len(targets)-2)
	}

	applied := run(true)
	if !applied.Applied {
		t.Fatal("apply must report applied")
	}
	dry.Applied = true
	if !reflect.DeepEqual(dry, applied) {
		t.Fatalf("the dry-run did not predict the apply:\ndry:   %+v\napply: %+v", dry, applied)
	}
	selAfter, othersAfter := splitRows(t, conn)
	if othersAfter != othersBefore {
		t.Fatalf("a row outside the selection changed:\nbefore:\n%s\nafter:\n%s", othersBefore, othersAfter)
	}
	if strings.Contains(selAfter, "SyntheticFiller") {
		t.Fatalf("a value survived in the selection:\n%s", selAfter)
	}
	for _, s := range shapes {
		// event text, event payload, raw projection, derived observation
		if n := strings.Count(selAfter, "[REDACTED:"+s.Rule+":"); n != 4 {
			t.Errorf("%s: %d markers in the selection, want 4", s.Rule, n)
		}
	}
	if !strings.Contains(selAfter, `{ "k" : 1 }`) {
		t.Error("a JSON column without a hit lost its exact bytes")
	}
	for i := range shapes {
		var text, hash string
		if err := conn.QueryRow(fmt.Sprintf(`SELECT text, content_hash FROM observations WHERE id = %d`, derivedBase+i)).Scan(&text, &hash); err != nil {
			t.Fatal(err)
		}
		want, err := derive.CanonicalContentHash("memoire", "fact", text)
		if err != nil {
			t.Fatal(err)
		}
		if hash != want {
			t.Errorf("observation %d: content_hash does not match the redacted text", derivedBase+i)
		}
	}

	if again := run(true); again.TotalChanged != 0 {
		t.Fatalf("second targeted apply changed %d rows, want 0", again.TotalChanged)
	}
	if s, o := splitRows(t, conn); s != selAfter || o != othersBefore {
		t.Fatal("the second targeted apply changed the store")
	}

	// Once no linked row holds a value, nothing is left to say.
	dropLinkedValues(t, conn)
	if clean := run(true).Selection; clean.Incomplete() != "" {
		t.Fatalf("Incomplete() = %q, want nothing", clean.Incomplete())
	}
}

func TestTargetedRun(t *testing.T) {
	dbPath, conn, ids := newTargetedSQLite(t)
	if n := ftsCount(t, dbPath, "SyntheticFiller*"); n == 0 {
		t.Fatal("premise: the search index must find the planted values")
	}
	checkTargeted(t, dbPath, conn, ids)
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM observations_fts WHERE observations_fts MATCH 'SyntheticFiller*' AND rowid <> ?`, outsideObs).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("the search index still finds %d redacted observations", n)
	}
}

func checkMissingAndUnredactable(t *testing.T, db string, conn *sql.DB, ids []int64) {
	t.Helper()
	if _, err := conn.Exec(fmt.Sprintf(`UPDATE events SET payload_json = '%s' WHERE id = %d`, deepDoc(), ids[0])); err != nil {
		t.Fatal(err)
	}
	r, err := Run(context.Background(), Options{DBPath: db, RedactionKeyPath: keyPath(t), Apply: true,
		EventIDs: append([]int64{999999, ids[0]}, ids...)})
	if err != nil {
		t.Fatalf("a missing id or an unredactable row must not fail the run: %v", err)
	}
	sel := r.Selection
	if !reflect.DeepEqual(sel.EventIDs, append(append([]int64{}, ids...), 999999)) {
		t.Errorf("event_ids = %v, want the sorted distinct selection", sel.EventIDs)
	}
	if !reflect.DeepEqual(sel.MissingEventIDs, []int64{999999}) {
		t.Errorf("missing_event_ids = %v, want [999999]", sel.MissingEventIDs)
	}
	if len(sel.UnredactableRows) != 1 || sel.UnredactableRows[0].Table != "events" ||
		sel.UnredactableRows[0].ID != fmt.Sprint(ids[0]) || sel.UnredactableRows[0].Column != "payload_json" {
		t.Errorf("unredactable_rows = %+v, want events/%d/payload_json", sel.UnredactableRows, ids[0])
	}
	if why := sel.Incomplete(); !strings.Contains(why, "999999") || !strings.Contains(why, "1 row(s)") {
		t.Errorf("Incomplete() = %q", why)
	}
	if got, want := r.TotalChanged, 3*len(ids)-1; got != want {
		t.Errorf("total_changed = %d, want %d (every row but the unredactable one)", got, want)
	}
	// Left whole: its text column is not half-redacted behind the report.
	var text string
	if err := conn.QueryRow(fmt.Sprintf(`SELECT text FROM events WHERE id = %d`, ids[0])).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "SyntheticFiller") {
		t.Error("the unredactable row was partly rewritten")
	}
}

func TestTargetedReportsMissingAndUnredactable(t *testing.T) {
	dbPath, conn, ids := newTargetedSQLite(t)
	checkMissingAndUnredactable(t, dbPath, conn, ids)
}

// A hit in an identity path refuses the full apply. A targeted run reports it
// and goes on: it does not rewrite those columns.
func TestTargetedReportsIdentityHitsWithoutRefusing(t *testing.T) {
	dbPath, conn, ids := newTargetedSQLite(t)
	if _, err := conn.Exec(`INSERT INTO project_roots(project, root, source, first_seen_epoch, last_seen_epoch) VALUES ('p', ?, 'test', 1, 1)`,
		"/x/"+redacttest.V8Shapes()[1].Value); err != nil {
		t.Fatal(err)
	}
	r, err := Run(context.Background(), Options{DBPath: dbPath, RedactionKeyPath: keyPath(t), Apply: true, EventIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	if r.PreflightHits["project_roots.root"] != 1 || r.TotalChanged == 0 {
		t.Fatalf("preflight_hits=%v total_changed=%d", r.PreflightHits, r.TotalChanged)
	}
}

func TestEmptySelectionNeverMeansEverything(t *testing.T) {
	dbPath, conn, _ := newTargetedSQLite(t)
	before := targetRows(t, conn, false)
	if _, err := Run(context.Background(), Options{DBPath: dbPath, RedactionKeyPath: keyPath(t), Apply: true, EventIDs: []int64{}}); err == nil {
		t.Fatal("an empty selection must be refused")
	}
	if targetRows(t, conn, false) != before {
		t.Fatal("an empty selection changed the store")
	}
	for _, bad := range []string{"", " ", "1,", "x", "0", "-3", "1;2"} {
		if ids, err := ParseEventIDs(bad); err == nil {
			t.Errorf("ParseEventIDs(%q) = %v, want an error", bad, ids)
		}
	}
	if ids, err := ParseEventIDs("3, 1,2"); err != nil || !reflect.DeepEqual(ids, []int64{3, 1, 2}) {
		t.Errorf("ParseEventIDs = %v, %v", ids, err)
	}
}

// Every target is either rewritten by a targeted run or reported by it.
func TestTargetedAccountsForEveryTarget(t *testing.T) {
	for _, tg := range targets {
		rewritten := tg.table == "events" || tg.table == "observations"
		if rewritten == (tg.linked != nil) {
			t.Errorf("%s: rewritten=%v but linked set=%v", tg.table, rewritten, tg.linked != nil)
		}
	}
}
