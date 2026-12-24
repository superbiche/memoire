// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"memoire/services/api/internal/buildinfo"
)

// runMainEnv makes the test binary behave as memoire-api: the tests below run
// the real main() in a subprocess, so they see its exit code, its output and
// every file it touches.
const runMainEnv = "MEMOIRE_API_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const queuedName = "1790000000000-claude-code-" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.json"

const queuedBody = `{"schema_version":1,"project":"p","session_id":"s","source_adapter":"claude-code",` +
	`"source_event_id":"e1","event_type":"note","payload":{"message":"hello"}}`

// sandbox is a throwaway HOME whose default store (~/.memoire, the one a
// server started by mistake would use) holds one pending queue item.
type sandbox struct{ root, store string }

func newSandbox(t *testing.T) sandbox {
	t.Helper()
	root := t.TempDir()
	s := sandbox{root: root, store: filepath.Join(root, ".memoire")}
	pending := filepath.Join(s.store, "queue", "pending")
	if err := os.MkdirAll(pending, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pending, queuedName), []byte(queuedBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// command runs main() with args. The environment is built from nothing, so no
// MEMOIRE_* variable of the caller can point the subprocess at a real store.
func (s sandbox) command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	schema, err := filepath.Abs("../../../../schema")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = s.root
	cmd.Env = []string{
		runMainEnv + "=1",
		"HOME=" + s.root,
		"MEMOIRE_ADDR=127.0.0.1:0",
		"MEMOIRE_SCHEMA_DIR=" + schema,
	}
	return cmd
}

// tree maps every path under root to its mode, mtime and content.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := info.Mode().String() + " " + info.ModTime().Format(time.RFC3339Nano)
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entry += " " + string(b)
		}
		out[path] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestArgumentsNeverStartTheService(t *testing.T) {
	versionLine := "memoire-api " + buildinfo.Public() + "\n"
	cases := []struct {
		name   string
		args   []string
		code   int
		stdout string // exact, or a prefix when it ends with "..."
		stderr string // substring; "" means stderr stays empty
	}{
		{"version", []string{"--version"}, 0, versionLine, ""},
		{"version, one dash", []string{"-version"}, 0, versionLine, ""},
		{"help", []string{"--help"}, 0, "Usage: memoire-api...", ""},
		{"help, short", []string{"-h"}, 0, "Usage: memoire-api...", ""},
		{"unknown long flag", []string{"--bogus"}, 2, "", "-bogus"},
		{"unknown short flag", []string{"-x"}, 2, "", "-x"},
		{"positional", []string{"status"}, 2, "", `unexpected argument "status"`},
		{"empty positional", []string{""}, 2, "", `unexpected argument ""`},
		{"positional after a known flag", []string{"--version", "status"}, 2, "", `unexpected argument "status"`},
		{"unknown flag after a known one", []string{"--version", "--bogus"}, 2, "", "-bogus"},
		{"version switched off", []string{"--version=false"}, 2, "", `unexpected argument "--version=false"`},
		{"bare terminator", []string{"--"}, 2, "", `unexpected argument "--"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			before := tree(t, s.root)

			cmd := s.command(t, c.args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// A regression starts the server, which never exits by itself.
			watchdog := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
			err := cmd.Wait()
			if !watchdog.Stop() {
				t.Errorf("args %q did not exit; stdout %q stderr %q", c.args, stdout.String(), stderr.String())
			}
			var exit *exec.ExitError
			if err != nil && !errors.As(err, &exit) {
				t.Fatal(err)
			}

			if got := cmd.ProcessState.ExitCode(); got != c.code {
				t.Errorf("exit code = %d, want %d (stderr %q)", got, c.code, stderr.String())
			}
			if prefix, ok := strings.CutSuffix(c.stdout, "..."); ok {
				if !strings.HasPrefix(stdout.String(), prefix) {
					t.Errorf("stdout = %q, want prefix %q", stdout.String(), prefix)
				}
			} else if stdout.String() != c.stdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), c.stdout)
			}
			if c.stderr == "" && stderr.Len() > 0 {
				t.Errorf("stderr = %q, want nothing", stderr.String())
			}
			if !strings.Contains(stderr.String(), c.stderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), c.stderr)
			}

			if _, err := os.Stat(filepath.Join(s.store, "memoire.db")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a database was created (stat err %v)", err)
			}
			if _, err := os.Stat(filepath.Join(s.store, "queue", "pending", queuedName)); err != nil {
				t.Errorf("the pending queue item was drained: %v", err)
			}
			if after := tree(t, s.root); !reflect.DeepEqual(before, after) {
				t.Errorf("the store changed: %d paths before, %d after", len(before), len(after))
			}
		})
	}
}

// Without a store at all, answering the command line must not create one.
func TestArgumentsDoNotCreateAStore(t *testing.T) {
	for _, arg := range []string{"--version", "--help", "--bogus", "status"} {
		t.Run(arg, func(t *testing.T) {
			t.Parallel()
			s := sandbox{root: t.TempDir()}
			cmd := s.command(t, arg)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			watchdog := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
			_ = cmd.Wait()
			if !watchdog.Stop() {
				t.Error("did not exit")
			}
			entries, err := os.ReadDir(s.root)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("created %v", entries)
			}
		})
	}
}

// The control for the tests above, and the unchanged behaviour: no argument
// starts the service, which opens the database and drains the same queue item.
func TestNoArgumentsStartsTheService(t *testing.T) {
	t.Parallel()
	s := newSandbox(t)
	cmd := s.command(t)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.After(20 * time.Second)
	for drained := false; !drained; {
		select {
		case err := <-exited:
			t.Fatalf("the service exited (%v): %s", err, out.String())
		case <-deadline:
			_ = cmd.Process.Kill()
			<-exited
			t.Fatalf("the queue item was not drained: %s", out.String())
		case <-time.After(20 * time.Millisecond):
			_, pendingErr := os.Stat(filepath.Join(s.store, "queue", "pending", queuedName))
			_, rawErr := os.Stat(filepath.Join(s.store, "raw", queuedName))
			drained = errors.Is(pendingErr, os.ErrNotExist) && rawErr == nil
		}
	}
	if _, err := os.Stat(filepath.Join(s.store, "memoire.db")); err != nil {
		t.Errorf("no database after start: %v", err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("SIGTERM: %v: %s", err, out.String())
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-exited
		t.Fatal("the service did not stop on SIGTERM")
	}
}

func TestUsageNamesTheServiceVariables(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if done, code := handleArgs([]string{"--help"}, &stdout, &stderr); !done || code != 0 {
		t.Fatalf("done=%v code=%d", done, code)
	}
	for _, name := range []string{"MEMOIRE_HOME", "MEMOIRE_ADDR", "MEMOIRE_DB", "MEMOIRE_SCHEMA_DIR", "MEMOIRE_REDACT"} {
		if !strings.Contains(stdout.String(), name) {
			t.Errorf("usage does not name %s", name)
		}
	}
}
