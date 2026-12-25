// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"memoire/services/api/internal/pgtest"
)

// Identity-conflict detection at the ingest chokepoint (liaison:D239 item 4,
// adapter-passed roots): roots are learned from payload identity fields,
// non-curated new roots for a known key raise alerts, registry-sourced roots
// join silently and clear their alert.
func TestProjectIdentityConflictLifecycle(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "memoire.db"), "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	ingest := func(n int, project, root, source string) {
		t.Helper()
		payload := `{}`
		if root != "" {
			payload = fmt.Sprintf(`{"memoire_project_root":%q,"memoire_project_source":%q}`, root, source)
		}
		_, err := store.Ingest(ctx, EventInput{
			Project:       project,
			SessionID:     "ident-session",
			SourceAdapter: "test",
			EventType:     "note",
			Text:          fmt.Sprintf("event %d", n),
			SourceEventID: fmt.Sprintf("ident-%d", n),
			Payload:       []byte(payload),
		})
		if err != nil {
			t.Fatalf("ingest %d: %v", n, err)
		}
	}
	alerts := func() []ProjectIdentityAlert {
		t.Helper()
		out, err := store.ListProjectIdentityAlerts(ctx, "proj")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1. First root is learned silently, whatever the source.
	ingest(1, "proj", "/home/u/dev/proj", "memoire-file")
	if got := alerts(); len(got) != 0 {
		t.Fatalf("first root must not alert, got %+v", got)
	}

	// 2. Same root again: still quiet.
	ingest(2, "proj", "/home/u/dev/proj", "memoire-file")
	if got := alerts(); len(got) != 0 {
		t.Fatalf("known root must not alert, got %+v", got)
	}

	// 3. A NEW root via basename: alert, counting events.
	ingest(3, "proj", "/home/u/old/proj", "basename")
	ingest(4, "proj", "/home/u/old/proj", "basename")
	got := alerts()
	if len(got) != 1 {
		t.Fatalf("expected 1 alert, got %+v", got)
	}
	if got[0].KnownRoot != "/home/u/dev/proj" || got[0].Root != "/home/u/old/proj" || got[0].EventCount != 2 {
		t.Fatalf("alert fields wrong: %+v", got[0])
	}
	if !strings.Contains(got[0].Text(), "proj") || !strings.Contains(got[0].Text(), "/home/u/old/proj") {
		t.Fatalf("alert text must name key and root: %s", got[0].Text())
	}
	if !strings.Contains(got[0].Text(), "shared skill `my-memoire-rekey`") || strings.Contains(got[0].Text(), "memoire-rekey.md") {
		t.Fatalf("alert text must point at the my-memoire-rekey skill, not the removed manual: %s", got[0].Text())
	}

	// 4. The same root arriving via the registry (operator-curated multi-home):
	// joins silently and clears the alert.
	ingest(5, "proj", "/home/u/old/proj", "registry")
	if got := alerts(); len(got) != 0 {
		t.Fatalf("registry-sourced root must clear the alert, got %+v", got)
	}
	// ...and stays quiet afterwards even via basename (now a known root).
	ingest(6, "proj", "/home/u/old/proj", "basename")
	if got := alerts(); len(got) != 0 {
		t.Fatalf("root known after registry join must not re-alert, got %+v", got)
	}

	// 5. Events without identity payload never touch tracking.
	ingest(7, "other", "", "")
	other, err := store.ListProjectIdentityAlerts(ctx, "other")
	if err != nil || len(other) != 0 {
		t.Fatalf("no-identity events must not track: %v %+v", err, other)
	}

	// 6. A .memoire-sourced duplicate key from a different root still alerts
	// (a duplicated .memoire file is a real conflict).
	ingest(8, "proj", "/home/u/elsewhere/copy", "memoire-file")
	if got := alerts(); len(got) != 1 || got[0].Source != "memoire-file" {
		t.Fatalf("duplicated .memoire key must alert, got %+v", got)
	}
}

// Copies of a repository raise no alert and never become its known root, while
// a repository that moved, and two that share a key, still do (Fibery #1367).
func TestIdentityAlertsLeaveCopiesOut(t *testing.T) {
	const home = "/home/u/dev/proj"
	for _, eng := range []struct {
		name string
		dsn  func(t *testing.T) string
	}{
		{"sqlite", func(t *testing.T) string { return filepath.Join(t.TempDir(), "memoire.db") }},
		{"postgres", pgtest.Database},
	} {
		t.Run(eng.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := Open(eng.dsn(t), schemaDirForTest(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			n := 0
			ingest := func(project, root, source string) {
				t.Helper()
				n++
				if _, err := store.Ingest(ctx, EventInput{
					Project: project, SessionID: "copies", SourceAdapter: "test", EventType: "note", Text: "event",
					SourceEventID: fmt.Sprintf("copies-%d", n),
					Payload:       []byte(fmt.Sprintf(`{"memoire_project_root":%q,"memoire_project_source":%q}`, root, source)),
				}); err != nil {
					t.Fatalf("ingest %s from %s: %v", project, root, err)
				}
			}
			alertRoots := func(project string) string {
				t.Helper()
				alerts, err := store.ListProjectIdentityAlerts(ctx, project)
				if err != nil {
					t.Fatal(err)
				}
				var roots []string
				for _, a := range alerts {
					roots = append(roots, a.Root+" vs "+a.KnownRoot)
				}
				return strings.Join(roots, ", ")
			}

			for i, tc := range []struct {
				root, source string
				alert        bool
			}{
				{"/tmp/review/proj", "memoire-file", false},
				{"/tmp/review/proj", "basename", false},
				{"/var/tmp/proj", "memoire-file", false},
				{"/dev/shm/x/proj", "memoire-file", false},
				{"/home/u/dev/other/tmp/review/r1", "memoire-file", false},
				{"/home/u/.cache/bench/seed/workspace", "memoire-file", false},
				{"/home/u/dev/worktrees/proj/topic", "memoire-file", false},
				{"/home/u/dev/.worktrees/proj-topic", "memoire-file", false},
				// Directories nothing identifies share one key and have no home.
				{"/home/u/runs/2026-01-02-some-task", "scratch", false},
				// A real move, and a second repository under the same key.
				{"/home/u/work/proj", "memoire-file", true},
				{"/home/u/work/proj", "basename", true},
				// The key guessed from a worktree's name may be another project's.
				{"/home/u/.codex/worktrees/topic/proj", "basename", true},
				// Names that only look like a scratch directory.
				{"/home/u/tmpfiles/proj", "memoire-file", true},
				{"/home/u/dev/tmp", "memoire-file", true},
				{"/home/u/dev/worktrees", "memoire-file", true},
			} {
				project := fmt.Sprintf("proj-%d", i)
				ingest(project, home, "memoire-file")
				ingest(project, tc.root, tc.source)
				want := ""
				if tc.alert {
					want = tc.root + " vs " + home
				}
				if got := alertRoots(project); got != want {
					t.Errorf("%s (%s): alerts %q, want %q", tc.root, tc.source, got, want)
				}
				var recorded int
				if err := store.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM project_roots WHERE project = ? AND root = ?)
					+ (SELECT count(*) FROM project_identity_alerts WHERE project = ? AND root = ?)`,
					project, tc.root, project, tc.root).Scan(&recorded); err != nil {
					t.Fatal(err)
				}
				if (recorded > 0) != tc.alert {
					t.Errorf("%s (%s): %d row(s) recorded, alert wanted: %v", tc.root, tc.source, recorded, tc.alert)
				}
			}

			// A copy seen first is not the root the repository conflicts with.
			ingest("copy-first", "/tmp/review/proj", "memoire-file")
			ingest("copy-first", home, "memoire-file")
			ingest("copy-first", "/home/u/work/proj", "memoire-file")
			if got, want := alertRoots("copy-first"), "/home/u/work/proj vs "+home; got != want {
				t.Errorf("copy seen first: alerts %q, want %q", got, want)
			}

			// What an earlier version recorded: a copy as the known root, the
			// repository in conflict with it, and an alert on another copy.
			for _, q := range []string{
				`INSERT INTO project_roots(project, root, source, first_seen_epoch, last_seen_epoch)
					VALUES ('legacy', '/tmp/review/proj', 'memoire-file', 1, 1)`,
				`INSERT INTO project_identity_alerts(project, root, known_root, source, first_seen_epoch, last_seen_epoch, event_count)
					VALUES ('legacy', '/home/u/dev/proj', '/tmp/review/proj', 'memoire-file', 2, 2, 1),
						('legacy', '/home/u/.cache/proj', '/tmp/review/proj', 'memoire-file', 2, 2, 1)`,
			} {
				if _, err := store.db.ExecContext(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			if got, want := alertRoots("legacy"), home+" vs /tmp/review/proj"; got != want {
				t.Errorf("earlier alerts: %q, want %q (the one on a copy left out)", got, want)
			}
			ingest("legacy", home, "memoire-file")
			if got := alertRoots("legacy"); got != "" {
				t.Errorf("the repository's next event must clear its alert against a copy, got %q", got)
			}

			// A scratch root that the operator registered is a root like another.
			ingest("registered", "/tmp", "registry")
			ingest("registered", home, "memoire-file")
			if got, want := alertRoots("registered"), home+" vs /tmp"; got != want {
				t.Errorf("registered scratch root: alerts %q, want %q", got, want)
			}
		})
	}
}
