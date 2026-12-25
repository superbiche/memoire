// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package queuewriter

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"memoire/services/api/internal/config"
)

// leftTemp puts body in pending/ under the temporary name its writer gave it
// before it was killed, and returns the item name.
func leftTemp(t *testing.T, cfg config.Config, ms int64, body, suffix string, age time.Duration) string {
	t.Helper()
	item := queueFileNameAt(ms, "claude-code", false, []byte(body))
	p := filepath.Join(cfg.Queue.Pending, "."+item+".tmp"+suffix)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	return item
}

// A temp file that holds the whole item is never deleted, however old: the sweep
// gives it the final name (Fibery #4308), in both temporary forms and also when
// that name exists already.
func TestSweepFinishesWholeItems(t *testing.T) {
	cfg := testConfig(t)
	dead := fmt.Sprintf(".%d.3", deadPID(t))
	single := leftTemp(t, cfg, 1, `{"n":1}`, "", 11*time.Minute)
	old := leftTemp(t, cfg, 2, `{"n":2}`, "", 40*24*time.Hour)
	batch := leftTemp(t, cfg, 3, `{"n":3}`, dead, 11*time.Minute)
	twice := leftTemp(t, cfg, 4, `{"n":4}`, "", 11*time.Minute)
	if err := os.WriteFile(filepath.Join(cfg.Queue.Pending, twice), []byte(`{"n":4}`), 0o600); err != nil {
		t.Fatal(err)
	}
	young := "." + leftTemp(t, cfg, 5, `{"n":5}`, "", 9*time.Minute) + ".tmp"
	live := fmt.Sprintf(".%d.1", os.Getpid())
	owned := "." + leftTemp(t, cfg, 6, `{"n":6}`, live, time.Hour) + ".tmp" + live

	n, err := SweepStaleTemps(cfg.Queue.Pending, StaleTempAge)
	if err != nil || n != (SweepResult{Recovered: 4}) {
		t.Fatalf("sweep: %+v, %v; want 4 recovered", n, err)
	}
	want := []string{single, old, batch, twice, young, owned}
	slices.Sort(want)
	if got := pendingNames(t, cfg.Queue.Pending); !slices.Equal(got, want) {
		t.Fatalf("pending holds\n%v, want\n%v", got, want)
	}
	for i, name := range []string{single, old, batch, twice} {
		if b, _ := os.ReadFile(filepath.Join(cfg.Queue.Pending, name)); string(b) != fmt.Sprintf(`{"n":%d}`, i+1) {
			t.Fatalf("%s holds %q", name, b)
		}
	}
}

// A file that cannot be read says nothing about its content: it stays.
func TestSweepKeepsUnreadableTemp(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	cfg := testConfig(t)
	p := filepath.Join(cfg.Queue.Pending, "."+leftTemp(t, cfg, 1, `{}`, "", 48*time.Hour)+".tmp")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if n, err := SweepStaleTemps(cfg.Queue.Pending, StaleTempAge); err != nil || n != (SweepResult{}) {
		t.Fatalf("sweep: %+v, %v", n, err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
}

// The writer is alive and slow: its file is whole but not yet renamed when a
// sweep finishes the rename. Both renames give the same name and the same bytes,
// and the writer reports success, also when a consumer took the item in between.
func TestSlowWriterAndSweepAgree(t *testing.T) {
	for _, taken := range []bool{false, true} {
		cfg := testConfig(t)
		body := []byte(`{"slow":true}`)
		var recovered string
		t.Cleanup(func() { beforePublish = func(string) {} })
		beforePublish = func(tmp string) {
			beforePublish = func(string) {}
			at := time.Now().Add(-time.Hour)
			if err := os.Chtimes(tmp, at, at); err != nil {
				t.Fatal(err)
			}
			if n, err := SweepStaleTemps(cfg.Queue.Pending, StaleTempAge); err != nil || n.Recovered != 1 {
				t.Fatalf("sweep: %+v, %v", n, err)
			}
			recovered = pendingNames(t, cfg.Queue.Pending)[0]
			if taken {
				if err := os.Remove(filepath.Join(cfg.Queue.Pending, recovered)); err != nil {
					t.Fatal(err)
				}
			}
		}
		res, err := writePendingBytes(cfg, "claude-code", false, body)
		if err != nil || res.Name != recovered {
			t.Fatalf("taken=%v: the writer got %q, %v; the sweep made %q", taken, res.Name, err, recovered)
		}
		if got := pendingNames(t, cfg.Queue.Pending); !slices.Equal(got, []string{recovered}) {
			t.Fatalf("taken=%v: pending holds %v", taken, got)
		}
		if b, _ := os.ReadFile(res.Path); string(b) != string(body) {
			t.Fatalf("taken=%v: the item holds %q", taken, b)
		}
	}
}

// The sync is where a writer under a time limit dies: the item has its final
// name by then, and a sync that fails takes nothing away.
func TestItemHasItsNameBeforeTheSync(t *testing.T) {
	cfg := testConfig(t)
	t.Cleanup(func() { syncFile = (*os.File).Sync })
	var during []string
	syncFile = func(*os.File) error {
		during = pendingNames(t, cfg.Queue.Pending)
		return errors.New("disk gone")
	}
	if _, err := writePendingBytes(cfg, "claude-code", false, []byte(`{}`)); err == nil {
		t.Fatal("a failed sync must be reported")
	}
	want := pendingNames(t, cfg.Queue.Pending)
	if len(want) != 1 || want[0][0] == '.' || !slices.Equal(during, want) {
		t.Fatalf("during the sync pending held %v, after it %v; want one item", during, want)
	}
}
