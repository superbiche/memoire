// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeFiles writes path -> content under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// clientHome is a home with two clients (acme, globex), a lone client project
// (shop) and the operator's own projects.
func clientHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	// The fixtures' Git config is the test's own: the host's signing or hooks,
	// wherever it sets them, do not reach the fixture commits.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, name := range []string{"LIAISON_PROJECTS_REGISTRY", "MEMOIRE_PROJECTS_REGISTRY", "MEMOIRE_KEY_PREFIXES", "MEMOIRE_CWD", "MEMOIRE_PROJECT", "CLAUDE_PROJECT_DIR"} {
		t.Setenv(name, "")
	}
	t.Setenv("MEMOIRE_RESOLVE_PROJECT", "/no/such/resolver.sh")
	writeFiles(t, home, map[string]string{
		".agents/projects.json": `{"projects":{
			"acme-api":   {"path":"~/dev/acme/api","tracker":"jira","remote":"git@git.example.org:acme/api.git"},
			"acme-notes": {"path":"~/dev/acme/notes","tracker":"fibery"},
			"front":      {"path":"~/dev/globex/front-app","tracker":"ClickUp"},
			"infra-g":    {"path":"~/dev/globex/infra","tracker":"clickup"},
			"acme-web":   {"path":"~/dev/acme/web","tracker":"jira"},
			"globex-web": {"path":"~/dev/globex/web","tracker":"clickup"},
			"consulting": {"path":"~/dev/src/initech-site","tracker":"fibery","client":"initech"},
			"shop":       {"path":"~/dev/src/shop","tracker":"clickup"},
			"tools":      {"path":"~/dev/src/tools","tracker":"fibery"},
			"infra":      {"path":"~/dev/src/infra","tracker":"fibery"},
			"bare":       "~/dev/src/bare"
		}}`,
		".agents/memoire-projects.json": `{"projects":{
			"globex-legacy": {"paths":["~/dev/globex/old-front"],"aliases":["old-front","infra"]},
			"lab":           {"paths":["~/dev/src/lab"],"aliases":["bench"]},
			"acme-mirror":   {"paths":["~/dev/acme/mirror-site"],"aliases":["shared-name"]},
			"globex-mirror": {"paths":["~/dev/globex/globex-site"],"aliases":["shared-name"]}
		}}`,
		"dev/globex/front-app/.memoire": "# key\nproject: globex/front \n",
	})
	return home
}

func TestClientGroupsOwnTheirKeys(t *testing.T) {
	clientHome(t)
	load := func() map[string]*clientGroup {
		clients, err := loadClientGroups()
		if err != nil {
			t.Fatal(err)
		}
		return clients.byName
	}
	groups := load()
	owner := func(project string) string {
		var owners []string
		for name, g := range groups {
			if g.has(project) {
				owners = append(owners, name)
			}
		}
		slices.Sort(owners)
		return strings.Join(owners, ",")
	}
	for project, want := range map[string]string{
		"acme-api": "acme", "api": "acme", "acme": "acme", "ACME-Api": "acme",
		"acme-notes": "acme", "notes": "acme", // the client's, whatever its tracker
		"acme-fix-12":  "acme", // a key nobody registered, made of the client's name
		"globex/front": "globex", "front": "globex", "front-app": "globex",
		"globex-legacy": "globex", "old-front": "globex",
		"consulting": "initech", "initech-site": "initech", "initech-next": "initech",
		"shop": "shop", "shop-window": "",
		"infra-g": "globex", "infra": "", // the operator has an infra too
		"web": "", "shared-name": "", // two clients carry them: nobody's alone
		"tools": "", "bare": "", "lab": "", "bench": "", "scratch": "", "acmeology": "",
	} {
		if got := owner(project); got != want {
			t.Errorf("project %q belongs to %q, want %q", project, got, want)
		}
	}

	// A directory that mixes projects is not a client, under any root.
	work := t.TempDir()
	t.Setenv("MEMOIRE_KEY_PREFIXES", work)
	t.Setenv("LIAISON_PROJECTS_REGISTRY", filepath.Join(work, "projects.json"))
	for _, shared := range []string{"personal", "src", "worktrees", "tmp"} {
		writeFiles(t, work, map[string]string{"projects.json": fmt.Sprintf(
			`{"projects":{"one":{"path":"%[1]s/one","tracker":"jira"},"two":{"path":"%[1]s/two","tracker":"fibery"}}}`,
			filepath.Join(work, shared))})
		groups = load()
		if owner("one") != "one" || owner("two") != "" || owner(shared) != "" {
			t.Errorf("%s: one=%q two=%q %s=%q, want only one in a group", shared, owner("one"), owner("two"), shared, owner(shared))
		}
	}

	t.Setenv("LIAISON_PROJECTS_REGISTRY", "/no/such/registry.json")
	if groups := load(); len(groups) != 0 {
		t.Errorf("without a registry there is no group, got %d", len(groups))
	}
}

func TestSessionKnowsItsOwnClient(t *testing.T) {
	home := clientHome(t)
	foreign := func(dir string) string {
		t.Setenv("CLAUDE_PROJECT_DIR", dir)
		var names []string
		groups, err := loadClientGroups()
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range foreignTo(groups, resolveSession(t.Context())).groups {
			names = append(names, g.name)
		}
		slices.Sort(names)
		return strings.Join(names, ",")
	}
	dev := filepath.Join(home, "dev")
	for dir, want := range map[string]string{
		dev + "/acme/api":         "globex,initech,shop",
		dev + "/acme/not-known":   "globex,initech,shop",
		dev + "/src/shop":         "acme,globex,initech",
		dev + "/src/tools":        "acme,globex,initech,shop",
		dev + "/acme-api":         "acme,globex,initech,shop",
		"/somewhere/else":         "acme,globex,initech,shop",
		dev + "/globex/front-app": "acme,initech,shop",
	} {
		if got := foreign(dir); got != want {
			t.Errorf("a session in %s leaves out %q, want %q", dir, got, want)
		}
	}

	// A worktree and a clone lie outside the client's directory: the shared
	// resolver knows whose they are.
	resolver, err := filepath.Abs("../../scripts/memoire-resolve-project.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"bash", "git", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	t.Setenv("MEMOIRE_RESOLVE_PROJECT", resolver)
	t.Setenv("LIAISON_PROJECTS_REGISTRY", filepath.Join(home, ".agents/projects.json"))
	t.Setenv("MEMOIRE_PROJECT_DIRS", filepath.Join(home, "project-dirs"))
	repo, worktree, clone := dev+"/acme/api", dev+"/worktrees/api/topic", home+"/clone-1"
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", repo, "worktree", "add", "-q", worktree},
		{"init", "-q", clone},
		{"-C", clone, "remote", "add", "origin", "https://git.example.org/acme/api"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	for _, dir := range []string{worktree, clone} {
		if got := foreign(dir); got != "globex,initech,shop" {
			t.Errorf("a session in %s leaves out %q", dir, got)
		}
	}
}

// storeServer answers the three topical reads from a fixed list of captures,
// newest first, each a project key and, after a space, the directory it was made
// in. With knowsExclusion false it is an API from before the filter.
func storeServer(t *testing.T, captures []string, knowsExclusion bool) (*apiClient, *int) {
	t.Helper()
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads++
		var body struct {
			Project         string   `json:"project"`
			Limit           int      `json:"limit"`
			ExcludeProjects []string `json:"exclude_projects"`
		}
		q := r.URL.Query()
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		} else {
			body.Project, body.ExcludeProjects = q.Get("project"), q["exclude_project"]
			fmt.Sscan(q.Get("limit"), &body.Limit)
		}
		var hits []searchHit
		var lines []string
		for i, capture := range captures {
			project, cwd, _ := strings.Cut(capture, " ")
			out := slices.ContainsFunc(body.ExcludeProjects, func(entry string) bool {
				prefix, wild := strings.CutSuffix(entry, "*")
				return entry == project || wild && strings.HasPrefix(project, prefix)
			})
			if (body.Project != "" && body.Project != project) || (knowsExclusion && out) || len(hits) == body.Limit {
				continue
			}
			hits = append(hits, searchHit{ID: int64(i + 1), Kind: "raw", Project: project, CWD: cwd, ReviewState: "accepted", Snippet: "found"})
			lines = append(lines, fmt.Sprintf("[%d] %s: found", i+1, project))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"hits": hits, "context": strings.Join(lines, "\n")})
	}))
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	return newAPIClient(srv.URL, token, false, ""), &reads
}

func TestUnscopedReadsLeaveOtherClientsOut(t *testing.T) {
	home := clientHome(t)
	stored := []string{"globex-legacy", "acme-api", "tools", "globex/front", "scratch", "tools"}
	for _, knows := range []bool{true, false} {
		c, reads := storeServer(t, stored, knows)
		for name, h := range map[string]toolHandler{"search": handleSearch(c), "timeline": handleTimeline(c), "context": handleContext(c)} {
			t.Run(fmt.Sprintf("%s, API knows the filter: %v", name, knows), func(t *testing.T) {
				call := func(dir string, args map[string]any) string {
					t.Helper()
					t.Setenv("CLAUDE_PROJECT_DIR", dir)
					args["q"], args["limit"] = "found", float64(4)
					*reads = 0
					return resultText(t, callTool(t, h, args))
				}
				ids := func(text string) (got string) {
					for i := range stored {
						if strings.Contains(text, fmt.Sprintf("[%d]", i+1)) {
							got += fmt.Sprint(i + 1)
						}
					}
					return got
				}
				check := func(what, text, wantIDs, wantNote string) {
					t.Helper()
					if got := ids(text); got != wantIDs {
						t.Errorf("%s: served %s, want %s:\n%s", what, got, wantIDs, text)
					}
					if wantNote == "" && strings.Contains(text, "left out") {
						t.Errorf("%s: nothing was left out, yet:\n%s", what, text)
					}
					if !strings.Contains(text, wantNote) {
						t.Errorf("%s: the note must say %q:\n%s", what, wantNote, text)
					}
				}
				acme, tools := filepath.Join(home, "dev/acme/api"), filepath.Join(home, "dev/src/tools")

				// The limit counts what is served, also when the API cannot filter.
				want := [2]string{"2356", "356"}
				text := call(acme, map[string]any{})
				check("acme", text, want[0], "2 of the first 4 hits belong to other clients' projects")
				if strings.Contains(text, "globex") || !strings.Contains(text, "all_projects=true") {
					t.Errorf("the note names no client and says how to read them:\n%s", text)
				}
				check("own project", call(tools, map[string]any{}), want[1], "3 of the first 4 hits")
				check("all projects", call(acme, map[string]any{"all_projects": true}), "1234", "")
				check("a client's project by name", call(tools, map[string]any{"project": "globex/front"}), "4", "")
				if *reads != 1 {
					t.Errorf("a read by project takes %d requests, want 1", *reads)
				}
				t.Setenv("LIAISON_PROJECTS_REGISTRY", "/no/such/registry.json")
				check("no registry", call(acme, map[string]any{}), "1234", "")
				broken := filepath.Join(t.TempDir(), "projects.json")
				if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("LIAISON_PROJECTS_REGISTRY", broken)
				resolver := filepath.Join(t.TempDir(), "resolve")
				if err := os.WriteFile(resolver, []byte("#!/bin/sh\nprintf 'tools\\t%s\\n' \"$2\"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("MEMOIRE_RESOLVE_PROJECT", resolver)
				check("broken registry", call(tools, map[string]any{}), "3", "3 of the first 4 hits were left out")
			})
		}
	}

	c, _ := storeServer(t, []string{"globex-legacy"}, true)
	t.Setenv("CLAUDE_PROJECT_DIR", home)
	text := resultText(t, callTool(t, handleSearch(c), map[string]any{"q": "found"}))
	if !strings.HasPrefix(text, "no observations matched") || !strings.Contains(text, "1 of the first 1 hits") {
		t.Errorf("an answer emptied by the filter must say so:\n%s", text)
	}
}

// A project key from before the current identity rules is a bare folder name that
// no registry lists, and "scratch" is every directory's: the directory of the
// capture says whose it is (Fibery #4309).
func TestTheDirectoryTellsWhoseAnOldKeyIs(t *testing.T) {
	home := clientHome(t)
	dev := filepath.Join(home, "dev")
	resolver := filepath.Join(t.TempDir(), "resolve")
	if err := os.WriteFile(resolver, []byte("#!/bin/sh\nprintf '%s\\t%s\\n' \"$(basename \"$2\")\" \"$2\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMOIRE_RESOLVE_PROJECT", resolver)
	clients, err := loadClientGroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		session, project, cwd string
		out                   bool
	}{
		{"/src/tools", "shipping", "/acme/old/shipping", true},
		{"/acme/api", "shipping", "/acme/old/shipping", false}, // the caller's own, old key included
		{"/globex/infra", "shipping", "/acme/old/shipping", true},
		{"/src/tools", "shipping", "/src/shipping", false},
		{"/src/tools", "shipping", "", false}, // an API that sends no directory
		{"/src/tools", "scratch", "/acme", true},
		{"/src/tools", "scratch", "/src", false},
		{"/src/tools", "scratch", "/acmeology/x", false},
		// A key that a client and the operator both carry.
		{"/src/infra", "infra", "/globex/infra", true},
		{"/src/infra", "infra", "/src/infra", false},
		{"/globex/infra", "infra", "/globex/infra", false},
		// A key that only the operator carries, whatever the directory.
		{"/src/tools", "tools", "/acme/api", false},
		// Worktrees kept beside the repositories.
		{"/src/tools", "topic", "/worktrees/front-app/topic", true},
		{"/src/tools", "topic", "/worktrees/acme-api/topic", true}, // by the registry key
		{"/globex/infra", "topic", "/worktrees/front-app/topic", false},
		{"/src/tools", "api-fix-2", "/.worktrees/api-fix-2/sub", true},
		{"/src/tools", "topic", "/worktrees/tools/topic", false},
		// A repository name that a client and the operator, or two clients, share.
		{"/src/tools", "topic", "/worktrees/infra/topic", false},
		{"/src/tools", "topic", "/worktrees/web/topic", true},
		{"/acme/api", "topic", "/worktrees/web/topic", false},
		{"/globex/infra", "topic", "/worktrees/web/topic", false},
		{"/src/tools", "topic", "/src/front-app-topic", false},
		{"/src/api-mine", "api-mine", "/worktrees/api-mine/topic", false}, // the session's own key
	} {
		t.Setenv("CLAUDE_PROJECT_DIR", dev+tc.session)
		hit := searchHit{Project: tc.project, CWD: tc.cwd}
		if tc.cwd != "" {
			hit.CWD = dev + tc.cwd
		}
		if got := foreignTo(clients, resolveSession(t.Context())).has(hit); got != tc.out {
			t.Errorf("a session in %s, %q captured in %q: left out %v, want %v", tc.session, tc.project, tc.cwd, got, tc.out)
		}
	}
}

// A folder name two clients both carry ("web" under ~/dev/acme and ~/dev/globex,
// or an alias both register) is nobody's by the key alone: it leaves both groups'
// keys, so no session leaves another client out by it, no session hides its own
// client's captures behind it, and a hub that sends no directory leaves it out
// only when every owner is left out (Fibery #4309, review round 1 F1).
func TestTwoClientsShareAKey(t *testing.T) {
	home := clientHome(t)
	dev := filepath.Join(home, "dev")
	resolver := filepath.Join(t.TempDir(), "resolve")
	if err := os.WriteFile(resolver, []byte("#!/bin/sh\nprintf '%s\\t%s\\n' \"$(basename \"$2\")\" \"$2\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMOIRE_RESOLVE_PROJECT", resolver)
	clients, err := loadClientGroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"web", "shared-name"} {
		for name, g := range clients.byName {
			if g.keys[key] {
				t.Errorf("group %q still claims the shared key %q", name, key)
			}
		}
		if owners := clients.multi[key]; len(owners) != 2 {
			t.Errorf("the shared key %q has %d owners, want 2", key, len(owners))
		}
	}

	sess := func(dir string) session {
		t.Setenv("CLAUDE_PROJECT_DIR", dir)
		return resolveSession(t.Context())
	}
	// Failure mode 1: the shared key must not mark globex as the session's own.
	var names []string
	for _, g := range foreignTo(clients, sess(dev+"/acme/web")).groups {
		names = append(names, g.name)
	}
	slices.Sort(names)
	if got := strings.Join(names, ","); got != "globex,initech,shop" {
		t.Errorf("a session in acme/web whose project key is the shared one leaves out %q, want globex left out too", got)
	}
	// The API's exclusion must not carry the shared key: it would filter out the
	// own client's captures before their directory can tell them apart.
	f := foreignTo(clients, sess(dev+"/acme/api"))
	excl := f.exclusions()
	if slices.Contains(excl, "web") || slices.Contains(excl, "shared-name") {
		t.Errorf("a shared key is excluded server-side, hiding the own client's captures: %v", excl)
	}
	if !slices.Contains(excl, "front") || !slices.Contains(excl, "globex-*") {
		t.Errorf("the other client's own keys must still be excluded: %v", excl)
	}

	hit := func(project, cwd string) searchHit {
		h := searchHit{Project: project}
		if cwd != "" {
			h.CWD = dev + cwd
		}
		return h
	}
	for _, tc := range []struct {
		session, project, cwd string
		out                   bool
	}{
		// The session of failure mode 1: globex's captures stay filtered.
		{"/acme/web", "web", "/acme/web", false},        // its own client's, shared key
		{"/acme/web", "web", "/globex/web", true},       // the other client's, shared key
		{"/acme/web", "infra-g", "/globex/infra", true}, // the other client's, plain key
		{"/acme/web", "front", "/globex/front-app", true},
		// The session of failure mode 2: the shared key hides neither side.
		{"/acme/api", "web", "/acme/web", false},  // its own client's capture
		{"/acme/api", "web", "/globex/web", true}, // the other client's capture
		{"/acme/api", "web", "", false},           // no directory: the own client shares the key
		{"/acme/api", "shared-name", "", false},   // an alias both clients register
		// An unrelated session leaves both clients out, directory or not.
		{"/src/tools", "web", "/acme/web", true},
		{"/src/tools", "web", "/globex/web", true},
		{"/src/tools", "web", "", true}, // an old hub sends no directory: every owner is left out
		// The symmetric session behaves the same.
		{"/globex/web", "web", "/acme/web", true},
		{"/globex/web", "web", "/globex/web", false},
		{"/globex/web", "web", "", false},
		// Worktrees with shared keys: namedAfter(h.CWD) disambiguates before
		// falling back to multi, even when the session's own key is the shared
		// key (Fibery #4356).
		{"/acme/api", "web", "/worktrees/acme-web/topic", false},
		{"/acme/api", "web", "/.worktrees/acme-web-fix", false},
		{"/acme/api", "web", "/worktrees/globex-web/topic", true},
		{"/acme/api", "web", "/.worktrees/globex-web-fix", true},
		{"/acme/api", "shared-name", "/worktrees/front-app/topic", true},
		{"/acme/api", "shared-name", "/worktrees/acme-api/topic", false},
		{"/acme/web", "web", "/worktrees/acme-web/topic", false},
		{"/acme/web", "web", "/worktrees/globex-web/topic", true},
		{"/acme/web", "web", "/.worktrees/globex-web-fix", true},
		{"/acme/web", "web", "/worktrees/web/topic", false},
		{"/globex/infra", "web", "/worktrees/globex-web/topic", false},
		{"/globex/infra", "web", "/worktrees/acme-web/topic", true},
		{"/globex/infra", "shared-name", "/worktrees/acme-api/topic", true},
		{"/globex/web", "web", "/worktrees/globex-web/topic", false},
		{"/globex/web", "web", "/.worktrees/globex-web-fix", false},
		{"/globex/web", "web", "/worktrees/acme-web/topic", true},
		{"/globex/web", "web", "/.worktrees/acme-web-fix", true},
		// A third client or operator worktree carrying a multi-shared key is
		// kept for its own owner and left out for everyone else; empty,
		// unowned, or ambiguous CWDs stay blocked via the multi fallback.
		{"/src/shop", "web", "/worktrees/shop/topic", false},
		{"/src/shop", "web", "/src/shop/web", false},
		{"/src/shop", "web", "/worktrees/acme-web/topic", true},
		{"/src/shop", "web", "/worktrees/globex-web/topic", true},
		{"/src/shop", "web", "/worktrees/web/topic", true},
		{"/src/shop", "web", "/worktrees/unknown/topic", true},
		{"/src/shop", "web", "/src/unowned", true},
		{"/src/shop", "web", "", true},
		{"/acme/api", "web", "/worktrees/shop/topic", true},
		{"/acme/api", "web", "/src/shop/web", true},
		{"/src/tools", "web", "/worktrees/tools/topic", false},
		{"/src/tools", "web", "/worktrees/acme-web/topic", true},
		{"/src/tools", "web", "/worktrees/globex-web/topic", true},
		{"/src/tools", "web", "/worktrees/web/topic", true},
		{"/src/tools", "web", "/worktrees/infra/topic", true},
		{"/src/tools", "web", "/worktrees/unknown/topic", true},
		{"/src/tools", "web", "/src/unowned", true},
		// A key shared between one client and the operator still blocks that
		// client's uniquely named worktree when the operator's session shares
		// the key.
		{"/src/infra", "infra", "/worktrees/infra-g/topic", true},
		{"/src/infra", "infra", "/worktrees/infra/topic", false},
		{"/globex/infra", "infra", "/worktrees/infra-g/topic", false},
	} {
		if got := foreignTo(clients, sess(dev+tc.session)).has(hit(tc.project, tc.cwd)); got != tc.out {
			t.Errorf("a session in %s, %q captured in %q: left out %v, want %v", tc.session, tc.project, tc.cwd, got, tc.out)
		}
	}

	// End to end, each failure mode through handleSearch. The stored list carries
	// globex's plain-key captures, both clients' shared-key captures (regular
	// repos and uniquely named worktrees), and an acme capture of its own.
	stored := []string{
		"infra-g " + dev + "/globex/infra",
		"front " + dev + "/globex/front-app",
		"web " + dev + "/globex/web",
		"web " + dev + "/worktrees/globex-web/topic",
		"web " + dev + "/acme/web",
		"web " + dev + "/worktrees/acme-web/topic",
		"acme-api",
	}
	serve := func(session string) string {
		t.Setenv("CLAUDE_PROJECT_DIR", dev+session)
		c, _ := storeServer(t, stored, true)
		return resultText(t, callTool(t, handleSearch(c), map[string]any{"q": "found", "limit": float64(4)}))
	}
	for _, session := range []string{"/acme/web", "/acme/api"} {
		text := serve(session)
		for _, want := range []string{"[5]", "[6]", "[7]"} { // acme's own captures
			if !strings.Contains(text, want) {
				t.Errorf("a session in %s must be served %s:\n%s", session, want, text)
			}
		}
		for _, unwanted := range []string{"[1]", "[2]", "[3]", "[4]"} { // globex's
			if strings.Contains(text, unwanted) {
				t.Errorf("a session in %s must not be served %s:\n%s", session, unwanted, text)
			}
		}
		if !strings.Contains(text, "4 of the first 4 hits") {
			t.Errorf("a session in %s must count the left-out hits:\n%s", session, text)
		}
	}
	text := serve("/globex/web")
	for _, want := range []string{"[1]", "[2]", "[3]", "[4]"} { // globex's own captures
		if !strings.Contains(text, want) {
			t.Errorf("a session in /globex/web must be served %s:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"[5]", "[6]", "[7]"} { // acme's
		if strings.Contains(text, unwanted) {
			t.Errorf("a session in /globex/web must not be served %s:\n%s", unwanted, text)
		}
	}
}

// Hits that only their directory tells apart cannot be left out by the API: a
// wider read fills the page.
func TestAPageKeepsItsLimitWithoutTheOldKeys(t *testing.T) {
	home := clientHome(t)
	t.Setenv("CLAUDE_PROJECT_DIR", filepath.Join(home, "dev/src/tools"))
	old, own := "scratch "+home+"/dev/acme/x", "scratch "+home+"/dev/src/x"
	for name, tc := range map[string]struct {
		stored   []string
		ids      string
		requests int
		note     string
	}{
		"seen on the first page":  {[]string{old, own, old, own, own, own}, "245", 2, "2 of the first 3 hits"},
		"seen on the second page": {[]string{"acme-api", own, own, old, own, own}, "235", 3, "1 of the first 3 hits"},
		"nothing more to read":    {[]string{"acme-api", old, own}, "3", 2, "2 of the first 3 hits"},
		"nothing left out":        {[]string{own, own, own, old}, "123", 1, ""},
	} {
		c, reads := storeServer(t, tc.stored, true)
		for tool, h := range map[string]toolHandler{"search": handleSearch(c), "timeline": handleTimeline(c), "context": handleContext(c)} {
			*reads = 0
			text := resultText(t, callTool(t, h, map[string]any{"q": "found", "limit": float64(3)}))
			got := ""
			for i := range tc.stored {
				if strings.Contains(text, fmt.Sprintf("[%d]", i+1)) {
					got += fmt.Sprint(i + 1)
				}
			}
			if got != tc.ids || *reads != tc.requests || !strings.Contains(text, tc.note) || (tc.note == "") == strings.Contains(text, "left out") {
				t.Errorf("%s, %s: served %s in %d requests, want %s in %d and the note %q:\n%s", name, tool, got, *reads, tc.ids, tc.requests, tc.note, text)
			}
		}
	}
}
