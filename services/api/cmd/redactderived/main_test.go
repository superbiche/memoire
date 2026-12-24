// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	memdb "memoire/services/api/internal/db"
	"memoire/services/api/internal/redact"
)

func fixture(t *testing.T) (dbPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "memoire.db")
	store, err := memdb.Open(dbPath, "../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	keyPath = filepath.Join(dir, "redaction-key")
	if _, err := redact.LoadOrCreateKey(keyPath); err != nil {
		t.Fatal(err)
	}
	return dbPath, keyPath
}

func TestApplyRefusedWithoutEnvGate(t *testing.T) {
	dbPath, keyPath := fixture(t)
	t.Setenv("MEMOIRE_REDACT_DERIVED_APPLY", "")
	var out, errBuf bytes.Buffer
	err := run([]string{"--db", dbPath, "--redaction-key", keyPath, "--apply"}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "double gate") {
		t.Fatalf("apply without env gate must refuse, got: %v", err)
	}
}

func TestApplyRefusedWhileDeriveRuns(t *testing.T) {
	dbPath, keyPath := fixture(t)
	decoy := filepath.Join(t.TempDir(), "memoire-derive-decoy")
	if err := os.WriteFile(decoy, []byte("#!/usr/bin/env bash\nsleep 20\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(decoy)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	t.Setenv("MEMOIRE_REDACT_DERIVED_APPLY", "yes")
	// The legacy bypass variable must change nothing, with the real process
	// check in place (the seam is not substituted here).
	for _, legacy := range []string{"", "yes"} {
		t.Setenv("MEMOIRE_REDACT_DERIVED_SKIP_QUIESCE", legacy)
		var out, errBuf bytes.Buffer
		err := run([]string{"--db", dbPath, "--redaction-key", keyPath, "--apply"}, &out, &errBuf)
		if err == nil || !strings.Contains(err.Error(), "quiesce") {
			t.Fatalf("legacy env %q: apply must refuse while a memoire-derive process runs, got: %v", legacy, err)
		}
		if out.Len() != 0 {
			t.Fatalf("legacy env %q: a refused apply must not report a run, got: %s", legacy, out.String())
		}
	}
}

// skipQuiesceGuard substitutes the in-process guard seam for a hermetic
// fixture; the environment cannot disarm the guard.
func skipQuiesceGuard(t *testing.T) {
	t.Helper()
	prev := guardedProcessRunning
	guardedProcessRunning = func() (string, []byte) { return "", nil }
	t.Cleanup(func() { guardedProcessRunning = prev })
}

// TestEnvCannotBypassQuiesceGuard pins the removal of the env bypass: with
// the legacy variable set and a guarded process alive, apply still refuses.
func TestEnvCannotBypassQuiesceGuard(t *testing.T) {
	dbPath, keyPath := fixture(t)
	t.Setenv("MEMOIRE_REDACT_DERIVED_APPLY", "yes")
	t.Setenv("MEMOIRE_REDACT_DERIVED_SKIP_QUIESCE", "yes")
	prev := guardedProcessRunning
	guardedProcessRunning = func() (string, []byte) { return "memoire-derive", []byte("4242 memoire-derive\n") }
	t.Cleanup(func() { guardedProcessRunning = prev })
	var out, errBuf bytes.Buffer
	err := run([]string{"--db", dbPath, "--redaction-key", keyPath, "--apply"}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "quiesce") {
		t.Fatalf("legacy env var must not disarm the guard, got: %v", err)
	}
	if !strings.Contains(errBuf.String(), "4242 memoire-derive") {
		t.Fatalf("the refusal must list the live process on stderr, got: %s", errBuf.String())
	}
}

func TestDryRunMessageAndReportFile(t *testing.T) {
	dbPath, keyPath := fixture(t)
	reportPath := filepath.Join(t.TempDir(), "report.json")
	var out, errBuf bytes.Buffer
	if err := run([]string{"--db", dbPath, "--redaction-key", keyPath, "--report", reportPath}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errBuf.String(), "dry-run: no changes made") {
		t.Fatalf("dry-run must announce itself on stderr, got: %s", errBuf.String())
	}
	var report struct {
		Applied      bool `json:"applied"`
		TotalChanged int  `json:"total_changed"`
	}
	b, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &report); err != nil {
		t.Fatal(err)
	}
	if report.Applied || report.TotalChanged != 0 {
		t.Fatalf("empty fixture dry-run report wrong: %+v", report)
	}
}

func TestGatedApplyRunsOnFixture(t *testing.T) {
	dbPath, keyPath := fixture(t)
	t.Setenv("MEMOIRE_REDACT_DERIVED_APPLY", "yes")
	skipQuiesceGuard(t)
	var out, errBuf bytes.Buffer
	if err := run([]string{"--db", dbPath, "--redaction-key", keyPath, "--apply"}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Applied bool `json:"applied"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.Applied {
		t.Fatal("gated apply must report applied=true")
	}
}

// --event-ids with no usable id is an error, never a whole-store run.
func TestEventIDsRefusesAnEmptyList(t *testing.T) {
	dbPath, keyPath := fixture(t)
	for _, v := range []string{"", ",", "abc", "0"} {
		var out, errBuf bytes.Buffer
		err := run([]string{"--db", dbPath, "--redaction-key", keyPath, "--event-ids", v}, &out, &errBuf)
		if err == nil || !strings.Contains(err.Error(), "--event-ids") || out.Len() != 0 {
			t.Fatalf("--event-ids %q must refuse before any scan, got: %v", v, err)
		}
	}
}

// A named event that does not exist is in the report and in the exit status.
func TestEventIDsReportsAMissingEvent(t *testing.T) {
	dbPath, keyPath := fixture(t)
	reportPath := filepath.Join(t.TempDir(), "report.json")
	var out, errBuf bytes.Buffer
	err := run([]string{"--db", dbPath, "--redaction-key", keyPath, "--event-ids", "41,42", "--report", reportPath}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "event ids not found: 41,42") {
		t.Fatalf("missing ids must fail the command, got: %v", err)
	}
	var report struct {
		Selection struct {
			Missing []int64 `json:"missing_event_ids"`
		} `json:"selection"`
	}
	b, rerr := os.ReadFile(reportPath)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if err := json.Unmarshal(b, &report); err != nil || len(report.Selection.Missing) != 2 {
		t.Fatalf("report selection = %+v, err %v", report.Selection, err)
	}
}
