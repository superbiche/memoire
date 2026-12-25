// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"memoire/services/api/internal/pgtest"
)

// readEngines are the stores a read predicate must agree on: each has its own
// query for a search.
var readEngines = []struct {
	name string
	open func(t *testing.T) *Store
}{
	{"fts5", func(t *testing.T) *Store { return openReadStore(t, filepath.Join(t.TempDir(), "memoire.db")) }},
	{"tsvector", func(t *testing.T) *Store { return openReadStore(t, pgtest.Database(t)) }},
	{"bm25", func(t *testing.T) *Store {
		store := bm25Provisioned(t, bm25PGURL(t))
		if !store.HasPGSearch() {
			t.Fatalf("the bm25 index is not in use (engine %s)", store.SearchEngine())
		}
		return store
	}},
}

func openReadStore(t *testing.T, dsn string) *Store {
	t.Helper()
	store, err := Open(dsn, schemaDirForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// The captures of Memoire's own reads echo the text they found, so they match
// the next search as well as the evidence does. They stay stored and are left
// out when the read asks for it (Fibery #3097): by the adapters' mark, and for
// events older than the mark by the name of the tool.
func TestOwnReadsAreLeftOut(t *testing.T) {
	js := func(v any) string {
		b, err := json.Marshal(v) // sorted keys, as the queue writer stores them
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	type m = map[string]any
	const claudeText = "Claude Code hook event=%s tool=%s tool_use_id=toolu_1 project=p quokka"
	cases := []struct {
		name, adapter, event, text, payload string
		own                                 bool
	}{
		{"claude call", "claude-code", "claude_PostToolUse", fmt.Sprintf(claudeText, "PostToolUse", "mcp__memoire__memoire_search"), `{}`, true},
		{"claude failed call", "claude-code", "claude_PostToolUseFailure", fmt.Sprintf(claudeText, "PostToolUseFailure", "mcp__memoire__memoire_context"), `{}`, true},
		{"claude call of another tool", "claude-code", "claude_PostToolUse", fmt.Sprintf(claudeText, "PostToolUse", "mcp__other__search"), `{}`, false},
		{"claude prompt that names the tool", "claude-code", "claude_UserPromptSubmit", "why does tool=mcp__memoire__memoire_search return quokka", `{}`, false},

		{"codex marked result", "codex-cli", "codex_tool_result", "", js(m{"call_id": "c1", "output": "quokka", "source_tool": "memoire"}), true},
		{"codex marked long result", "codex-cli", "codex_tool_result", "", js(m{"call_id": "c1", "output": "quokka " + strings.Repeat("long result ", 20000), "source_tool": "memoire"}), true},
		{"codex marked hook message", "codex-cli", "codex_developer_message", "", js(m{"content": []m{{"text": "# [memoire] recent context quokka"}}, "source_tool": "memoire"}), true},
		{"codex result", "codex-cli", "codex_tool_result", "", js(m{"call_id": "c2", "output": "quokka"}), false},
		{"codex result that quotes the mark", "codex-cli", "codex_tool_result", "", js(m{"call_id": "c2", "output": `quokka {"source_tool":"memoire"}`}), false},
		{"codex result marked by another tool", "codex-cli", "codex_tool_result", "", js(m{"call_id": "c2", "output": "quokka", "source_tool": "other"}), false},

		{"codex item before the mark", "codex-cli", "codex_item", "", js(m{"item": m{"type": "McpToolCall", "server": "memoire", "tool": "memoire_search", "result": "quokka"}}), true},
		{"codex call before the mark", "codex-cli", "codex_tool_call", "", js(m{"name": "memoire_search", "namespace": "mcp__memoire", "arguments": "quokka"}), true},
		{"codex qualified call before the mark", "codex-cli", "codex_tool_call", "", js(m{"name": "mcp__memoire__memoire_search", "arguments": "quokka"}), true},
		{"codex hook message before the mark", "codex-cli", "codex_developer_message", "", js(m{"content": []m{{"text": "# [memoire] pull mode quokka", "type": "input_text"}}}), true},
		{"codex item of another server", "codex-cli", "codex_item", "", js(m{"item": m{"type": "McpToolCall", "server": "other", "tool": "search", "result": "quokka"}}), false},
		{"codex developer message", "codex-cli", "codex_developer_message", "", js(m{"content": []m{{"text": "quokka is not # [memoire] text"}}}), false},

		{"pi result", "pi", "pi_entry", "", js(m{"message": m{"role": "toolResult", "toolName": "mcp__memoire__memoire_search", "content": "quokka"}}), true},
		{"pi result of another tool", "pi", "pi_entry", "", js(m{"message": m{"role": "toolResult", "toolName": "bash", "content": "quokka mcp__memoire__"}}), false},
		{"opencode result", "opencode", "opencode_tool_result", "", js(m{"tool": "memoire_memoire_search", "state_out": "quokka"}), true},
		{"opencode result of another tool", "opencode", "opencode_tool_result", "", js(m{"tool": "bash", "state_out": "quokka"}), false},
		{"no adapter event type", "manual-text", "note", "quokka note", `{}`, false},
	}

	for _, eng := range readEngines {
		t.Run(eng.name, func(t *testing.T) {
			ctx := context.Background()
			store := eng.open(t)
			var all, evidence []string
			byID := map[int64]string{}
			for i, tc := range cases {
				if _, err := store.Ingest(ctx, EventInput{
					Project: "p", SessionID: "own", SourceAdapter: tc.adapter, EventType: tc.event, Text: tc.text,
					SourceEventID: fmt.Sprintf("own-%d", i), Payload: json.RawMessage(tc.payload),
				}); err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
				rows, _, err := store.ListObservations(ctx, ObservationFilter{SessionID: "own", Limit: 200})
				if err != nil || len(rows) == 0 {
					t.Fatalf("%s: no observation: %v", tc.name, err)
				}
				for _, r := range rows {
					if _, seen := byID[r.ID]; !seen {
						byID[r.ID] = tc.name
					}
				}
				all = append(all, tc.name)
				if !tc.own {
					evidence = append(evidence, tc.name)
				}
			}
			slices.Sort(all)
			slices.Sort(evidence)
			for _, read := range []struct {
				name string
				run  func(ObservationFilter) ([]SearchHit, error)
			}{
				{"search", func(f ObservationFilter) ([]SearchHit, error) { return store.SearchWithFilter(ctx, "quokka", f) }},
				{"timeline", func(f ObservationFilter) ([]SearchHit, error) { return store.TimelineWithFilter(ctx, f) }},
			} {
				for _, exclude := range []bool{true, false} {
					want := all
					if exclude {
						want = evidence
					}
					hits, err := read.run(ObservationFilter{Project: "p", Kind: "raw", Limit: 100, ExcludeOwnReads: exclude})
					if err != nil {
						t.Fatalf("%s: %v", read.name, err)
					}
					var got []string
					for _, h := range hits {
						got = append(got, byID[h.ID])
					}
					slices.Sort(got)
					if !slices.Equal(got, want) {
						t.Errorf("%s, own reads left out = %v:\n got %q\nwant %q", read.name, exclude, got, want)
					}
				}
			}
			// The limit counts what is served, not what was left out.
			hits, err := store.SearchWithFilter(ctx, "quokka", ObservationFilter{Project: "p", Kind: "raw", Limit: 3, ExcludeOwnReads: true})
			if err != nil || len(hits) != 3 {
				t.Errorf("limit 3 served %d hits, err %v", len(hits), err)
			}
		})
	}
}

// A read can leave projects out, by key or by key prefix, on every engine; the
// limit counts what is served (Fibery #3055).
func TestReadsLeaveProjectsOut(t *testing.T) {
	projects := []string{"tools", "acme", "acme-api", "Acme-Web", "acmeology", "globex/front", "écho-1", "a_me"}
	for _, eng := range readEngines {
		t.Run(eng.name, func(t *testing.T) {
			ctx := context.Background()
			store := eng.open(t)
			for i, project := range projects {
				if _, err := store.Ingest(ctx, EventInput{
					Project: project, SessionID: "out-" + project, SourceAdapter: "test", EventType: "note", Text: "quokka",
					SourceEventID: fmt.Sprintf("out-%d", i),
				}); err != nil {
					t.Fatal(err)
				}
			}
			read := func(what string, filter ObservationFilter) []string {
				t.Helper()
				hits, err := store.SearchWithFilter(ctx, "quokka", filter)
				if err != nil {
					t.Fatalf("search, %s: %v", what, err)
				}
				latest, err := store.TimelineWithFilter(ctx, filter)
				if err != nil {
					t.Fatalf("timeline, %s: %v", what, err)
				}
				var found, listed []string
				for _, h := range hits {
					found = append(found, h.Project)
				}
				for _, h := range latest {
					listed = append(listed, h.Project)
				}
				slices.Sort(found)
				slices.Sort(listed)
				if len(found) != len(listed) || (filter.Limit > len(projects) && !slices.Equal(found, listed)) {
					t.Errorf("%s: search gives %q, timeline %q", what, found, listed)
				}
				return found
			}
			for _, tc := range []struct {
				name    string
				exclude []string
				want    []string
			}{
				{"nothing", nil, projects},
				{"a key", []string{"acme"}, []string{"tools", "acme-api", "Acme-Web", "acmeology", "globex/front", "écho-1", "a_me"}},
				{"a client", []string{"acme", "acme-*"}, []string{"tools", "acmeology", "globex/front", "écho-1", "a_me"}},
				{"several", []string{"ACME-API", "écho-*", "globex/front", "tools"}, []string{"acme", "Acme-Web", "acmeology", "a_me"}},
			} {
				want := slices.Sorted(slices.Values(tc.want))
				filter := ObservationFilter{Kind: "raw", Limit: 100, ExcludeOwnReads: true, ExcludeProjects: tc.exclude}
				if got := read(tc.name, filter); !slices.Equal(got, want) {
					t.Errorf("%s left out: got %q, want %q", tc.name, got, want)
				}
				filter.Limit = 2
				if got := read(tc.name+", limit 2", filter); len(got) != 2 {
					t.Errorf("%s left out, limit 2: got %q", tc.name, got)
				}
			}
		})
	}
}
