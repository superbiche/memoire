// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// Package queuefile is the single naming contract for queue-directory
// entries. What consumers process and what accounting reports must be the
// SAME predicate (review 2026-08-03 N2): a name the drainer or forwarder
// would pick up is backlog, and nothing else is — a per-surface temp
// heuristic forks the semantics and either hides real work or reports
// phantom work.
package queuefile

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// hashHexLen is the length of the full sha256 hex content hash that ends every
// queue item name (queuewriter.queueFileNameAt).
const hashHexLen = 64

// LiveSuffix ends the adapter field of a queue item that a capture trigger
// wrote for a turn that just ended ("codex-cli.live"), as opposed to the
// catch-up reader's items of the same adapter ("codex-cli"). It exists in the
// file name only, for consumers that order the queue. The envelope keeps the
// plain source_adapter: event identity hashes it, and the trigger and the
// catch-up reader must produce the same identity for the same record.
const LiveSuffix = ".live"

// IsItem reports whether a queue-directory entry is a processable item.
// The drainer's pending pick and the forwarder's pick select exactly
// these; every accounting surface (/v1/health depths and age, /metrics,
// the forwarder's -status) counts exactly these. Temp artifacts — the
// queue writer's ".<name>.json.tmp", the readiness probe's
// ".readiness-probe-*.tmp" — do not match, so a crash-leaked temp can
// neither be ingested nor become permanent fake backlog (review F3). What
// waits under a temp name is counted apart, by Unfinished.
func IsItem(name string) bool {
	return strings.HasSuffix(name, ".json")
}

// IsErrorSidecar reports the drainer's ".error.json" failure sidecar. A
// sidecar rides its base item (they live and die as a unit) and is
// excluded from failed-depth counts: one poison item reports as depth 1.
func IsErrorSidecar(name string) bool {
	return strings.HasSuffix(name, ".error.json")
}

// Adapter extracts the adapter field of a queue item name,
// "<ms>-<adapter>-<hash>.json" (queuewriter.queueFileNameAt). The adapter may
// itself contain dashes ("claude-code"), so the name is parsed from both ends:
// a decimal millisecond stamp up to the first dash, a 64-character hex hash
// after the last one. A name that does not have that shape reports false.
func Adapter(name string) (string, bool) {
	base, ok := strings.CutSuffix(name, ".json")
	if !ok {
		return "", false
	}
	first := strings.IndexByte(base, '-')
	last := strings.LastIndexByte(base, '-')
	if first <= 0 || last <= first+1 || len(base)-last-1 != hashHexLen {
		return "", false
	}
	for _, c := range base[:first] {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	for _, c := range base[last+1:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return base[first+1 : last], true
}

// Temp is what the name of a queue writer's temporary file says.
type Temp struct {
	Item string // the item name the writer was about to give the file
	Hash string // sha256 of the whole item, lower-case hex
	PID  int    // the batch writer's process; 0 in the single-item form
}

// tempRE matches exactly the two temporary names the queue writer creates: the
// single-item form ".<item>.tmp" and the batch form ".<item>.tmp.<pid>.<seq>".
var tempRE = regexp.MustCompile(`^\.([0-9]+-[a-zA-Z0-9._-]+-([0-9a-f]{64})\.json)\.tmp(?:\.([0-9]+)\.[0-9]+)?$`)

// ParseTemp reads a temporary name. The item name carries the hash of the
// content, so whether such a file is a whole event can be checked without its
// writer. A pid that is not a number that fits reads as -1.
func ParseTemp(name string) (Temp, bool) {
	m := tempRE.FindStringSubmatch(name)
	if m == nil {
		return Temp{}, false
	}
	t := Temp{Item: m[1], Hash: m[2]}
	if m[3] != "" {
		pid, err := strconv.ParseInt(m[3], 10, 32)
		if err != nil || pid <= 0 {
			pid = -1
		}
		t.PID = int(pid)
	}
	return t, true
}

// unfinishedAfter is the age from which a temporary file is no longer a write in
// progress: a writer holds one for milliseconds, seconds on a loaded disk.
const unfinishedAfter = time.Minute

// Unfinished counts the captures that wait under a temporary name because their
// writer was killed. No consumer picks them until the sweep of the queue writer
// finishes them, so they are in no depth: every accounting surface reports this
// count next to the pending one.
func Unfinished(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, entry := range entries {
		if _, ok := ParseTemp(entry.Name()); !ok {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) >= unfinishedAfter {
			n++
		}
	}
	return n
}
