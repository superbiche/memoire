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
// Without a registry there is no group and nothing is left out. A registry that
// is there and cannot be read says nothing about whose a project is: such a read
// serves the session's own project only.
type clientGroup struct {
	name   string
	client bool            // name is a client's, not that of one lone project
	dirs   []string        // directories whose content is this client's
	keys   map[string]bool // project keys, lower case
}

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

// loadClientGroups reads the registries and returns the client groups by name.
func loadClientGroups() (map[string]*clientGroup, error) {
	entries, err := readRegistry[registryEntry](agentsFile("LIAISON_PROJECTS_REGISTRY", "projects.json"))
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	var roots []string
	for _, root := range strings.Split(envOr("MEMOIRE_KEY_PREFIXES", filepath.Join(home, "dev")), ":") {
		if root != "" {
			roots = append(roots, expandHome(root))
		}
	}
	// clientDir is the directory under a root that holds the path, if it names a client.
	clientDir := func(path string) (dir, name string) {
		for _, root := range roots {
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

	groups := map[string]*clientGroup{}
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
	groupOf := func(path string) *clientGroup {
		if path == "" {
			return nil
		}
		for _, g := range groups {
			for _, dir := range g.dirs {
				if within(path, dir) {
					return g
				}
			}
		}
		return nil
	}

	// The keys each project's captures carry. A key that a project of no client
	// uses too is nobody's in particular: it stays readable.
	others := map[string]bool{}
	claim := func(g *clientGroup, keys ...string) {
		for _, key := range keys {
			key = strings.ToLower(strings.TrimSpace(key))
			switch {
			case key == "" || key == "." || key == "/":
			case g == nil:
				others[key] = true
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
			g = groupOf(path)
		}
		claim(g, key, filepath.Base(path), memoireFileProject(path))
	}
	type captureEntry struct {
		Paths   []string `json:"paths"`
		Aliases []string `json:"aliases"`
	}
	captures, err := readRegistry[captureEntry](agentsFile("MEMOIRE_PROJECTS_REGISTRY", "memoire-projects.json"))
	if err != nil {
		return nil, err
	}
	for id, e := range captures {
		var g *clientGroup
		for _, path := range e.Paths {
			if g = groupOf(expandHome(path)); g != nil {
				break
			}
		}
		claim(g, append(e.Aliases, id)...)
	}
	for _, g := range groups {
		for key := range others {
			delete(g.keys, key)
		}
	}
	return groups, nil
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
type foreignProjects []*clientGroup

func (f foreignProjects) has(project string) bool {
	return slices.ContainsFunc(f, func(g *clientGroup) bool { return g.has(project) })
}

// exclusions is the same set as the API's exclude_project entries.
func (f foreignProjects) exclusions() []string {
	var out []string
	for _, g := range f {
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
func foreignTo(groups map[string]*clientGroup, s session) foreignProjects {
	var foreign foreignProjects
	for _, g := range groups {
		own := s.project != "" && g.has(s.project)
		for _, dir := range g.dirs {
			own = own || within(s.root, dir) || within(s.dir, dir)
		}
		if !own {
			foreign = append(foreign, g)
		}
	}
	return foreign
}
