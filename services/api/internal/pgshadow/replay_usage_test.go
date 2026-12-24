// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package pgshadow

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	memdb "memoire/services/api/internal/db"
	"memoire/services/api/internal/drainer"
)

// usageCorpus is one raw/ directory fed to both sides: add ingests each
// envelope into the live SQLite store, as the drainer does, and leaves its
// file for Replay.
type usageCorpus struct {
	t      *testing.T
	rawDir string
	live   *memdb.Store
	lite   *sql.DB
	files  int
}

func newUsageCorpus(t *testing.T) *usageCorpus {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memoire.db")
	live, err := memdb.Open(path, "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = live.Close() })
	lite, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lite.Close() })
	rawDir := filepath.Join(t.TempDir(), "raw")
	if err := os.MkdirAll(rawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &usageCorpus{t: t, rawDir: rawDir, live: live, lite: lite}
}

func (c *usageCorpus) add(eventType, session, sourceEventID string, occurred int64, payload string) {
	c.t.Helper()
	c.files++
	body, err := json.Marshal(map[string]any{
		"schema_version": 1, "project": "usageproj", "session_id": session, "source_adapter": "claude-code",
		"source_event_id": sourceEventID, "event_type": eventType, "occurred_at_epoch": occurred,
		"received_at_epoch": occurred + 7, "payload": json.RawMessage(payload), "text": "text of " + sourceEventID,
	})
	if err != nil {
		c.t.Fatal(err)
	}
	name := fmt.Sprintf("%d-http-%064x.json", 1000+c.files, c.files)
	if err := os.WriteFile(filepath.Join(c.rawDir, name), body, 0o600); err != nil {
		c.t.Fatal(err)
	}
	event, err := drainer.ParseEnvelope(body)
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.live.Ingest(context.Background(), event); err != nil {
		c.t.Fatalf("live ingest %s: %v", sourceEventID, err)
	}
}

// longReason has a two-byte rune across the 2000-byte cut.
var longReason = strings.Repeat("a", 1999) + "é, then more"

// seed: two notes (raw observations 1 and 2), then usage events covering
// every rule of the live projection.
func (c *usageCorpus) seed() {
	c.add("note", "s0", "n1", 1000, `{}`)
	c.add("note", "s0", "n2", 1001, `{}`)
	// A duplicate consumes an events id on Postgres, not on SQLite: event ids
	// differ between the engines from here on.
	c.add("note", "s0", "n1", 1002, `{"later":true}`)
	c.add("memory_usage", "s1", "u1", 2000, `{"served_ids":[1,2,999999],"verdicts":[
		{"id":1,"verdict":"used","reason":"  carried the \"webhook\" ordering, é  "},
		{"id":1,"verdict":"unused","reason":"second line for the same id: first wins"},
		{"id":2,"verdict":"unused","reason":"   "},
		{"id":999999,"verdict":"used","reason":"names no observation"}]}`)
	// The same event again with other verdicts: first write wins.
	c.add("memory_usage", "s1", "u1", 2001, `{"served_ids":[1],"verdicts":[{"id":1,"verdict":"misapplied","reason":"later copy"}]}`)
	c.add("memory_usage", "s2", "u2", 2002, `{"served_ids":[1,2],"verdicts":[
		{"id":1,"verdict":"contradicted-by-files","reason":"the file says otherwise"},
		{"id":2,"verdict":"seen","reason":"not in the grammar"},
		{"id":2,"verdict":"misapplied"},
		{"id":3,"verdict":"used","reason":"exists, never served"},
		{"id":null,"verdict":"unparsed","reason":"no id"}]}`)
	c.add("memory_usage", "s3", "u3", 2003, `{"verdicts":"not a list"}`)
	c.add("memory_usage", "s3", "u4", 2004, `{"verdicts":[{"id":1,"verdict":"used","reason":"no served set"}]}`)
	c.add("note", "s3", "n3", 2005, `{"served_ids":[1],"verdicts":[{"id":1,"verdict":"used","reason":"not a usage event"}]}`)
	c.add("memory_usage", "s4", "u5", 2006, fmt.Sprintf(`{"served_ids":[1,2],"verdicts":[
		{"id":1,"verdict":"fetch-failed","reason":%q},
		{"id":2,"verdict":"used","reason":"nul \u0000 byte"}]}`, longReason))
}

const usageRowsQ = `SELECT e.source_event_id, oe.source_event_id, u.session_id, u.project, u.verdict, u.reason, u.occurred_at_epoch
	FROM observation_usage u JOIN events e ON e.id = u.event_id
	JOIN observations o ON o.id = u.observation_id JOIN events oe ON oe.id = o.event_id ORDER BY u.id`

func usageRow(vals ...any) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = formatVal(v)
	}
	return strings.Join(parts, "\x1f")
}

var seededUsageRows = []string{
	usageRow("u1", "n1", "s1", "usageproj", "used", `carried the "webhook" ordering, é`, int64(2000)),
	usageRow("u1", "n2", "s1", "usageproj", "unused", nil, int64(2000)),
	usageRow("u2", "n1", "s2", "usageproj", "contradicted-by-files", "the file says otherwise", int64(2002)),
	usageRow("u2", "n2", "s2", "usageproj", "misapplied", nil, int64(2002)),
	usageRow("u5", "n1", "s4", "usageproj", "fetch-failed", strings.Repeat("a", 1999), int64(2006)),
	usageRow("u5", "n2", "s4", "usageproj", "used", "nul  byte", int64(2006)),
}

// assertUsage reads the rows on both sides, then runs the check diff runs.
func (c *usageCorpus) assertUsage(shadow *sql.DB, want []string) {
	c.t.Helper()
	for _, side := range []struct {
		name string
		conn *sql.DB
	}{{"live", c.lite}, {"shadow", shadow}} {
		if got := queryStrings(c.t, side.conn, usageRowsQ); !slices.Equal(got, want) {
			c.t.Fatalf("%s usage rows\n%q\nwant\n%q", side.name, got, want)
		}
	}
	i := slices.IndexFunc(replayChecks, func(p parityCheck) bool { return p.name == "observation_usage (id-free)" })
	if i < 0 {
		c.t.Fatal("replayChecks does not cover observation_usage")
	}
	liveN, liveHash, err := hashRows(context.Background(), c.lite, replayChecks[i].sqliteQ)
	if err != nil {
		c.t.Fatal(err)
	}
	shadowN, shadowHash, err := hashRows(context.Background(), shadow, replayChecks[i].sqliteQ)
	if err != nil {
		c.t.Fatal(err)
	}
	if liveN != int64(len(want)) || shadowN != liveN || liveHash != shadowHash {
		c.t.Fatalf("parity: %d live and %d shadow rows, want %d; hashes %s / %s", liveN, shadowN, len(want), liveHash, shadowHash)
	}
}

func (c *usageCorpus) replay(shadow *sql.DB, delta bool, want ReplayStats) {
	c.t.Helper()
	got, err := Replay(context.Background(), shadow, c.rawDir, delta)
	if err != nil {
		c.t.Fatalf("replay (delta %v): %v", delta, err)
	}
	if got != want {
		c.t.Fatalf("replay (delta %v) stats %+v, want %+v", delta, got, want)
	}
}

// replayUsage drives a full pass, both repeat passes and a delta tail.
func (c *usageCorpus) replayUsage(shadow *sql.DB) {
	c.t.Helper()
	c.seed()
	c.replay(shadow, false, ReplayStats{Files: 10, Ingested: 8, Duplicates: 2})
	c.assertUsage(shadow, seededUsageRows)
	c.replay(shadow, false, ReplayStats{Files: 10, Duplicates: 10})
	c.replay(shadow, true, ReplayStats{Files: 10, Skipped: 10})
	c.assertUsage(shadow, seededUsageRows)

	c.add("memory_usage", "s5", "u6", 3000, `{"served_ids":[2],"verdicts":[{"id":2,"verdict":"used","reason":"tail"}]}`)
	c.replay(shadow, true, ReplayStats{Files: 11, Skipped: 10, Ingested: 1})
	c.assertUsage(shadow, append(slices.Clone(seededUsageRows),
		usageRow("u6", "n2", "s5", "usageproj", "used", "tail", int64(3000))))
}

// Replay's statements are valid on both engines, so a second SQLite store
// stands in for the shadow; the Postgres run is TestReplayProjectsUsage.
func TestReplayProjectsUsageWithoutPostgres(t *testing.T) {
	newUsageCorpus(t).replayUsage(newLiteStore(t))
}

func testPGAdmin(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("MEMOIRE_TEST_PG_URL")
	if admin == "" {
		t.Skip("MEMOIRE_TEST_PG_URL not set; postgres replay fixture skipped")
	}
	return admin
}

func (c *usageCorpus) diff(pg *sql.DB) (bool, string) {
	c.t.Helper()
	var report bytes.Buffer
	pass, err := Diff(context.Background(), pg, c.lite, DiffOptions{ReplayLane: true}, &report)
	if err != nil {
		c.t.Fatalf("diff: %v", err)
	}
	return pass, report.String()
}

// Runs only with MEMOIRE_TEST_PG_URL (the local pg-shadow container).
func TestReplayProjectsUsage(t *testing.T) {
	c, pg := newUsageCorpus(t), newPGShadow(t, testPGAdmin(t))
	c.replayUsage(pg)
	pass, report := c.diff(pg)
	if !pass || !strings.Contains(report, "| observation_usage (id-free) | 7 | 7 |") {
		t.Fatalf("diff after replay:\n%s", report)
	}
	if _, err := pg.Exec(`DELETE FROM observation_usage WHERE verdict = 'fetch-failed'`); err != nil {
		t.Fatal(err)
	}
	if pass, report := c.diff(pg); pass {
		t.Fatalf("diff must fail on a missing verdict:\n%s", report)
	}
}

// The standing-shadow and cutover-tail order: copy, then replay -delta. The
// copied ids are the live ones, so a tail verdict finds its observation, a
// derived one included, and its row takes an id above the copied ones.
func TestReplayUsageTailAfterCopy(t *testing.T) {
	c, pg := newUsageCorpus(t), newPGShadow(t, testPGAdmin(t))
	c.seed()
	if _, err := c.lite.Exec(`INSERT INTO observations(id, project, session_id, kind, text, occurred_at_epoch, created_at_epoch, review_state, provenance)
		VALUES (50, 'usageproj', 's0', 'fact', 'derived', 1000, 1000, 'proposed', 'inferred')`); err != nil {
		t.Fatal(err)
	}
	if _, err := Copy(context.Background(), pg, c.lite); err != nil {
		t.Fatalf("copy: %v", err)
	}
	c.add("memory_usage", "s5", "u6", 3000, `{"served_ids":[2,50],"verdicts":[{"id":2,"verdict":"used"},{"id":50,"verdict":"unused"}]}`)
	c.replay(pg, true, ReplayStats{Files: 11, Skipped: 10, Ingested: 1})
	const q = `SELECT id, observation_id, verdict FROM observation_usage WHERE session_id = 's5' ORDER BY id`
	want := []string{usageRow(int64(7), int64(2), "used"), usageRow(int64(8), int64(50), "unused")}
	if got := queryStrings(t, pg, q); !slices.Equal(got, want) {
		t.Fatalf("tail rows %q, want %q", got, want)
	}
	pass, report := c.diff(pg)
	if !pass || !strings.Contains(report, "- usage verdicts outside the id-free check: sqlite=1 pg=1 PASS") {
		t.Fatalf("diff after copy and tail:\n%s", report)
	}
}

// Verdicts carry the live store's numeric observation ids and a fresh replay
// mints its own. Once the live store holds a derived observation the two
// numberings part, a verdict can land on another observation, and diff must
// not pass it.
func TestDiffFailsWhenReplayedUsageLandsOnAnotherObservation(t *testing.T) {
	c, pg := newUsageCorpus(t), newPGShadow(t, testPGAdmin(t))
	c.add("note", "s0", "n1", 1000, `{}`)
	if _, err := c.lite.Exec(`INSERT INTO observations(project, session_id, kind, text, occurred_at_epoch, created_at_epoch, review_state, provenance)
		VALUES ('usageproj', 's0', 'fact', 'derived', 1000, 1000, 'proposed', 'inferred')`); err != nil {
		t.Fatal(err)
	}
	c.add("note", "s0", "n2", 1001, `{}`) // live observation 3, shadow observation 2
	c.add("note", "s0", "n3", 1002, `{}`) // live observation 4, shadow observation 3
	c.add("memory_usage", "s1", "u1", 2000, `{"served_ids":[3],"verdicts":[{"id":3,"verdict":"used"}]}`)
	c.replay(pg, false, ReplayStats{Files: 4, Ingested: 4})
	if pass, report := c.diff(pg); pass || !strings.Contains(report, "| observation_usage (id-free) | 1 | 1 |") {
		t.Fatalf("diff must fail on a misplaced verdict:\n%s", report)
	}
}
