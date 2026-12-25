// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A client group is the set of projects of one client. A read that names no
// project leaves out the groups the calling session does not belong to, so that
// one client's captures do not turn up in another's work (Fibery #3055).
//
// The groups come from the project registry (LIAISON_PROJECTS_REGISTRY, default
// ~/.agents/projects.json), read at each such call. An entry belongs to a client
// when its `client` field names one, or when its tracker is not the operator's
// own (Liaison's rule for routing a client repository). The client is then the
// directory under a development root (MEMOIRE_KEY_PREFIXES, default ~/dev) that
// holds the entry, and every entry of that directory is of the same client. An
// entry held by no client directory is a group of its own.
//
// A capture belongs to a group by its project key. Keys from before the current
// identity rules are bare folder and worktree names that no registry lists, and a
// folder name can be a client's and the operator's at once, or two clients': a
// key that does not tell leaves every group, and the directory the capture was
// made in decides — or, when a hub sends no directory, every owner being left
// out (Fibery #4309).
//
// Without a registry there is no group and nothing is left out. A registry that
// is there and cannot be read says nothing about whose a project is: such a read
// serves the session's own project only.
type clientGroup struct {
	name   string
	client bool            // name is a client's, not that of one lone project
	dirs   []string        // directories whose content is this client's
	keys   map[string]bool // project keys, lower case
}

// clientGroups is what the registries say of clients.
type clientGroups struct {
	byName map[string]*clientGroup
	others map[string]bool // keys, lower case, that only projects of no client carry
	roots  []string        // development roots
	// multi holds the keys two clients' groups both claim, lower case, with the
	// groups that claim them. Such a key tells nothing whose a capture is, so it
	// is in no group's keys: only the capture's directory decides, or, for a hub
	// that sends no directory, every owner being left out.
	multi map[string][]*clientGroup
	// shared holds the keys claimed by both a client group and a project of no
	// client, lower case. Like multi, such a key does not identify one owner on
	// its own.
	shared map[string]bool
	// repos gives the groups of the registered projects that have a key or a
	// folder name, lower case: worktrees are kept under those. A project of no
	// client is there as nil.
	repos map[string][]*clientGroup
}

// scratchKey is the one key of every directory that nothing identifies.
const scratchKey = "scratch"

// ownTracker is the tracker of the operator's own projects.
const ownTracker = "fibery"

// sharedDirs hold projects of any owner: they name no client.
var sharedDirs = map[string]bool{"personal": true, "src": true, "worktrees": true, "tmp": true}

type registryEntry struct {
	Path    string `json:"path"`
	Client  string `json:"client"`
	Tracker string `json:"tracker"`
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func agentsFile(env, name string) string {
	home, _ := os.UserHomeDir()
	return envOr(env, filepath.Join(home, ".agents", name))
}

func expandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, rest)
		}
	}
	return filepath.Clean(path)
}

func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// readRegistry returns the entries of a registry file. An entry of another
// shape (a bare path) is read as far as it goes; a missing file has none.
func readRegistry[T any](path string) (map[string]T, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Projects map[string]json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := make(map[string]T, len(doc.Projects))
	for key, value := range doc.Projects {
		var entry T
		if json.Unmarshal(value, &entry) == nil {
			out[key] = entry
		}
	}
	return out, nil
}

// loadClientGroups reads the registries.
func loadClientGroups() (clientGroups, error) {
	c := clientGroups{byName: map[string]*clientGroup{}, others: map[string]bool{}, multi: map[string][]*clientGroup{}, shared: map[string]bool{}, repos: map[string][]*clientGroup{}}
	entries, err := readRegistry[registryEntry](agentsFile("LIAISON_PROJECTS_REGISTRY", "projects.json"))
	if err != nil {
		return c, err
	}
	home, _ := os.UserHomeDir()
	for _, root := range strings.Split(envOr("MEMOIRE_KEY_PREFIXES", filepath.Join(home, "dev")), ":") {
		if root != "" {
			c.roots = append(c.roots, expandHome(root))
		}
	}
	// clientDir is the directory under a root that holds the path, if it names a client.
	clientDir := func(path string) (dir, name string) {
		for _, root := range c.roots {
			rel, ok := strings.CutPrefix(path, root+"/")
			if !ok {
				continue
			}
			if first, _, nested := strings.Cut(rel, "/"); nested && !sharedDirs[first] {
				return filepath.Join(root, first), strings.ToLower(first)
			}
		}
		return "", ""
	}

	groups := c.byName
	owner := map[string]*clientGroup{} // by registry key
	join := func(key, name string, client bool, dir string) {
		g := groups[name]
		if g == nil {
			g = &clientGroup{name: name, client: client, keys: map[string]bool{name: true}}
			groups[name] = g
		}
		if dir != "" && !slices.Contains(g.dirs, dir) {
			g.dirs = append(g.dirs, dir)
		}
		owner[key] = g
	}
	for key, e := range entries {
		path := ""
		if e.Path != "" {
			path = expandHome(e.Path)
		}
		dir, dirName := clientDir(path)
		tracker := strings.ToLower(strings.TrimSpace(e.Tracker))
		switch client := strings.ToLower(strings.TrimSpace(e.Client)); {
		case client != "" && client == dirName:
			join(key, client, true, dir)
		case client != "":
			join(key, client, true, path)
		case tracker == "" || tracker == ownTracker:
		case dir != "":
			join(key, dirName, true, dir)
		default:
			join(key, strings.ToLower(key), false, path)
		}
	}
	// The keys each project's captures carry. A key that a project of no client
	// uses too is nobody's in particular: it stays readable.
	claim := func(g *clientGroup, keys ...string) {
		for _, key := range keys {
			key = strings.ToLower(strings.TrimSpace(key))
			switch {
			case key == "" || key == "." || key == "/":
			case g == nil:
				c.others[key] = true
			default:
				g.keys[key] = true
			}
		}
	}
	for key, e := range entries {
		g := owner[key]
		if e.Path == "" {
			claim(g, key)
			continue
		}
		path := expandHome(e.Path)
		if g == nil {
			g = c.holding(path)
		}
		claim(g, key, filepath.Base(path), memoireFileProject(path))
		for _, name := range []string{strings.ToLower(key), strings.ToLower(filepath.Base(path))} {
			c.repos[name] = append(c.repos[name], g)
		}
	}
	type captureEntry struct {
		Paths   []string `json:"paths"`
		Aliases []string `json:"aliases"`
	}
	captures, err := readRegistry[captureEntry](agentsFile("MEMOIRE_PROJECTS_REGISTRY", "memoire-projects.json"))
	if err != nil {
		return c, err
	}
	for id, e := range captures {
		var g *clientGroup
		for _, path := range e.Paths {
			if g = c.holding(expandHome(path)); g != nil {
				break
			}
		}
		claim(g, append(e.Aliases, id)...)
	}
	for _, g := range groups {
		for key := range c.others {
			if g.keys[key] {
				delete(g.keys, key)
				c.shared[key] = true
			}
		}
	}
	for key := range c.shared {
		delete(c.others, key)
	}
	// A key two clients' groups both claim — a folder name such as "web" kept
	// under two clients' development roots, or an alias both register — tells
	// nothing whose a capture is: it leaves every group's keys, so that no
	// session leaves another client out by it and no session hides its own
	// client's captures behind it. The owners stay in c.multi, for a hub that
	// sends no directory (Fibery #4309).
	claimers := map[string][]*clientGroup{}
	for _, g := range groups {
		for key := range g.keys {
			claimers[key] = append(claimers[key], g)
		}
	}
	for key, owners := range claimers {
		if len(owners) < 2 {
			continue
		}
		for _, g := range owners {
			delete(g.keys, key)
		}
		c.multi[key] = owners
	}
	return c, nil
}

// holding returns the group whose directory holds the path, the closest one when
// several do, or nil.
func (c clientGroups) holding(path string) *clientGroup {
	var holder *clientGroup
	closest := 0
	for _, g := range c.byName {
		for _, dir := range g.dirs {
			if len(dir) > closest && within(path, dir) {
				holder, closest = g, len(dir)
			}
		}
	}
	return holder
}

// namedAfter returns the groups of the repositories that a worktree kept beside
// the repositories can be named after (`<root>/worktrees/<repository>/<tree>`,
// `<root>/.worktrees/<repository>-<topic>`), the longest name first.
func (c clientGroups) namedAfter(dir string) []*clientGroup {
	for _, root := range c.roots {
		rel, ok := strings.CutPrefix(dir, root+"/")
		if !ok {
			continue
		}
		parent, rest, _ := strings.Cut(rel, "/")
		if parent != "worktrees" && parent != ".worktrees" {
			continue
		}
		name, _, _ := strings.Cut(strings.ToLower(rest), "/")
		for name != "" {
			if groups := c.repos[name]; len(groups) > 0 {
				return groups
			}
			name = name[:max(strings.LastIndex(name, "-"), 0)]
		}
	}
	return nil
}

// knows reports whether the registries say whose a project key is.
func (c clientGroups) knows(project string) bool {
	project = strings.ToLower(project)
	if project == scratchKey {
		return false
	}
	if c.others[project] {
		return true
	}
	for _, g := range c.byName {
		if g.has(project) {
			return true
		}
	}
	return false
}

// memoireFileProject is the project a checkout's .memoire file names, or "".
func memoireFileProject(dir string) string {
	f, err := os.Open(filepath.Join(dir, ".memoire"))
	if err != nil {
		return ""
	}
	defer f.Close()
	for lines := bufio.NewScanner(f); lines.Scan(); {
		if value, ok := strings.CutPrefix(strings.TrimSpace(lines.Text()), "project:"); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// has reports whether a project key is one of the group's: a key it is known
// by, or one made of the client's name and a suffix (`acme-api`).
func (g *clientGroup) has(project string) bool {
	project = strings.ToLower(project)
	return g.keys[project] || (g.client && strings.HasPrefix(project, g.name+"-"))
}

// foreignProjects is what an unscoped read of this session leaves out.
type foreignProjects struct {
	groups  []*clientGroup
	clients clientGroups
	own     string // the session's project
}

// hasKey reports whether the key alone says that a project is left out.
func (f foreignProjects) hasKey(project string) bool {
	return slices.ContainsFunc(f.groups, func(g *clientGroup) bool { return g.has(project) })
}

// has reports whether a hit is left out: by its key or, when the key does not
// tell, by the directory it was captured in. A worktree's name is a weaker sign
// than the session's own project key, unless that key is shared.
func (f foreignProjects) has(h searchHit) bool {
	if f.hasKey(h.Project) {
		return true
	}
	if f.clients.knows(h.Project) {
		return false
	}
	if g := f.clients.holding(h.CWD); g != nil {
		return slices.Contains(f.groups, g)
	}
	key := strings.ToLower(h.Project)
	owners := f.clients.multi[key]
	if key != scratchKey && len(owners) == 0 && !f.clients.shared[key] && strings.EqualFold(h.Project, f.own) {
		return false
	}
	isForeign := func(g *clientGroup) bool { return slices.Contains(f.groups, g) }
	// Check worktree ownership before the shared-key fallback so a capture from
	// a uniquely named worktree is attributed to its repository's client even
	// when its project key is shared (Fibery #4356).
	if named := f.clients.namedAfter(h.CWD); len(named) > 0 {
		if !slices.ContainsFunc(named, func(g *clientGroup) bool { return !isForeign(g) }) {
			return true
		}
		if !slices.ContainsFunc(named, isForeign) {
			return false
		}
	}
	// A key two clients share tells nothing on its own. With no directory to
	// tell whose the capture is, it is left out only when every client that
	// carries the key is left out: a hub from before the directory filter sends
	// no directory (Fibery #4309).
	return len(owners) > 0 && !slices.ContainsFunc(owners, func(g *clientGroup) bool { return !isForeign(g) })
}

// exclusions is what hasKey knows, as the API's exclude_project entries. A key
// that only the directory tells apart is not in it: another project's captures can
// carry the same folder name.
func (f foreignProjects) exclusions() []string {
	var out []string
	for _, g := range f.groups {
		for key := range g.keys {
			out = append(out, key)
		}
		if g.client {
			out = append(out, g.name+"-*")
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// session is where the calling session runs.
type session struct{ dir, project, root string }

// resolveSession finds the session's project the way its captures do: with the
// shared resolver, which knows a worktree from its repository. The harness
// starts this server in the session's directory; Claude Code also names it.
// Without the resolver the directory alone answers.
func resolveSession(ctx context.Context) session {
	dir := envOr("MEMOIRE_CWD", os.Getenv("CLAUDE_PROJECT_DIR"))
	if dir == "" {
		dir, _ = os.Getwd()
	}
	s := session{dir: dir, root: dir}
	script := os.Getenv("MEMOIRE_RESOLVE_PROJECT")
	if script == "" {
		if exe, err := os.Executable(); err == nil {
			if real, err := filepath.EvalSymlinks(exe); err == nil {
				exe = real
			}
			script = filepath.Join(filepath.Dir(exe), "..", "scripts", "memoire-resolve-project.sh")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, script, "--verbose", dir).Output()
	if err != nil {
		return s
	}
	fields := strings.Split(strings.TrimRight(string(out), "\n"), "\t")
	s.project = fields[0]
	if len(fields) > 1 && fields[1] != "" {
		s.root = fields[1]
	}
	return s
}

// foreignTo returns the client groups the session is not part of.
func foreignTo(c clientGroups, s session) foreignProjects {
	foreign := foreignProjects{clients: c, own: s.project}
	for _, g := range c.byName {
		own := s.project != "" && g.has(s.project)
		for _, dir := range g.dirs {
			own = own || within(s.root, dir) || within(s.dir, dir)
		}
		if !own {
			foreign.groups = append(foreign.groups, g)
		}
	}
	return foreign
}
