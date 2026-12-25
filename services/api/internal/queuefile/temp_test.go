// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package queuefile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseTemp(t *testing.T) {
	h := strings.Repeat("ab", 32)
	item := "1790813648369-codex-cli.live-" + h + ".json"
	for name, want := range map[string]Temp{
		"." + item + ".tmp":               {Item: item, Hash: h},
		"." + item + ".tmp.42.7":          {Item: item, Hash: h, PID: 42},
		"." + item + ".tmp.99999999999.7": {Item: item, Hash: h, PID: -1},
		"." + item + ".tmp.0.7":           {Item: item, Hash: h, PID: -1},
		item + ".tmp":                     {},
		"." + item + ".tmp.":              {},
		"." + item + ".tmp.42":            {},
		"." + item:                        {},
		".readiness-probe-1.tmp":          {},
	} {
		if got, ok := ParseTemp(name); got != want || ok != (want != Temp{}) {
			t.Errorf("ParseTemp(%q) = %+v, %v; want %+v", name, got, ok, want)
		}
	}
}

// Unfinished counts what a killed writer left, not a write in progress and not
// what the depths count already.
func TestUnfinished(t *testing.T) {
	dir := t.TempDir()
	item := "1-claude-code-" + strings.Repeat("ab", 32) + ".json"
	for name, age := range map[string]time.Duration{
		"." + item + ".tmp":      2 * time.Minute,
		"." + item + ".tmp.42.7": 2 * time.Minute,
		"." + item + ".tmp.42.8": 0,
		item:                     2 * time.Minute,
		".readiness-probe-1.tmp": 2 * time.Minute,
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if n := Unfinished(dir); n != 2 {
		t.Fatalf("Unfinished = %d, want 2", n)
	}
	if n := Unfinished(filepath.Join(dir, "absent")); n != 0 {
		t.Fatalf("a missing directory has %d", n)
	}
}
