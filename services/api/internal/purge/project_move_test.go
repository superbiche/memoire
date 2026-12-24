// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package purge

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"testing"
)

// A fold (scripts/memoire-project-move.sh) followed by a purge of the old key:
// the verdicts of the moved events must survive under the new key (Fibery
// #3583). The purge deletes by observation_usage.project, so a fold that skips
// the table loses them although their event and observation have moved.
func TestProjectMoveThenPurgeKeepsMovedUsage(t *testing.T) {
	for _, tool := range []string{"bash", "sqlite3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	fx := newFixture(t)
	conn, err := sql.Open("sqlite3", fx.opts.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO sessions(session_id, project, client, started_at_epoch) VALUES ('sm', 'oldkey', 'cc', 100)`,
		`INSERT INTO events(id, idempotency_key, session_id, project, source_adapter, event_type, cwd, payload_json, occurred_at_epoch, received_at_epoch)
		 VALUES (50, 'k50', 'sm', 'oldkey', 'claude-code', 'memory_usage', '/srv/old/app', '{}', 100, 100),
		        (51, 'k51', 'sx', 'oldkey', 'claude-code', 'memory_usage', '/srv/other', '{}', 100, 100)`,
		`INSERT INTO observations(id, project, session_id, kind, text, occurred_at_epoch, created_at_epoch, review_state, provenance)
		 VALUES (50, 'oldkey', 'sm', 'fact', 'moved obs', 100, 100, 'accepted', 'inferred')`,
		// On the moved observation, on one of another project, and from an
		// event the fold does not reach.
		`INSERT INTO observation_usage(observation_id, event_id, session_id, project, verdict, reason, occurred_at_epoch)
		 VALUES (50, 50, 'sm', 'oldkey', 'used', 'moved', 100),
		        (12, 50, 'sm', 'oldkey', 'unused', 'moved', 100),
		        (12, 51, 'sx', 'oldkey', 'used', 'left behind', 100)`,
	} {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatalf("%v\n%s", err, stmt)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	fold := exec.Command("bash", "../../../../scripts/memoire-project-move.sh",
		"--db", fx.opts.DBPath, "--from-path", "/srv/old/app", "--to", "newkey", "--apply")
	fold.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + fx.home, "MEMOIRE_PROJECT_MOVE_APPLY=yes"}
	if out, err := fold.CombinedOutput(); err != nil {
		t.Fatalf("fold: %v\n%s", err, out)
	}

	fx.opts.Selector = Selector{Project: "oldkey"}
	fx.opts.Apply = true
	fx.opts.NoQuarantine = true
	report, err := Run(context.Background(), fx.opts)
	if err != nil {
		t.Fatal(err)
	}
	if report.UsageRowsDeleted != 1 {
		t.Errorf("purge of the old key deleted %d usage rows, want 1 (the event left behind)", report.UsageRowsDeleted)
	}
	if got := countRows(t, fx.opts.DBPath, `SELECT count(*) FROM observation_usage WHERE project = 'newkey' AND event_id = 50 AND reason = 'moved'`); got != 2 {
		t.Errorf("moved verdicts under the new key after the purge: %d, want 2", got)
	}
	if got := countRows(t, fx.opts.DBPath, `SELECT count(*) FROM observation_usage WHERE event_id = 51`); got != 0 {
		t.Errorf("verdict of a purged event survived: %d", got)
	}
}
