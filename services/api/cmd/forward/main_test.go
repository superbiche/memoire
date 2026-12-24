// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// runMainEnv makes the test binary behave as memoire-forward: the command-line
// tests run the real main() in a subprocess, so they see its exit code, its
// output and every file it touches.
const runMainEnv = "MEMOIRE_FORWARD_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func discard() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func fixtureHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("MEMOIRE_HOME", home)
	t.Setenv("MEMOIRE_FORWARD_URL", "")
	t.Setenv("MEMOIRE_FORWARD_TOKEN_FILE", "")
	return home
}

func TestForwardRefusedWithoutURL(t *testing.T) {
	fixtureHome(t)
	var out bytes.Buffer
	err := run(context.Background(), []string{"-once"}, &out, discard())
	if err == nil || !strings.Contains(err.Error(), "MEMOIRE_FORWARD_URL") {
		t.Fatalf("want forward-URL-required error, got: %v", err)
	}
}

func TestStatusWorksWithoutURLAndReportsDepths(t *testing.T) {
	home := fixtureHome(t)
	if err := os.MkdirAll(filepath.Join(home, "queue", "pending"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "queue", "pending", "001-a.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-status"}, &out, discard()); err != nil {
		t.Fatalf("status must not require a forward URL: %v", err)
	}
	var body struct {
		Depths struct {
			PendingDepth int `json:"pending_depth"`
		} `json:"depths"`
	}
	if err := json.Unmarshal(out.Bytes(), &body); err != nil {
		t.Fatalf("status output not JSON: %v\n%s", err, out.String())
	}
	if body.Depths.PendingDepth != 1 {
		t.Fatalf("pending_depth = %d, want 1 (output: %s)", body.Depths.PendingDepth, out.String())
	}
}

func TestOnceForwardsToHub(t *testing.T) {
	home := fixtureHome(t)
	var got [][]byte
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, b)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"queued": true})
	}))
	defer hub.Close()
	t.Setenv("MEMOIRE_FORWARD_URL", hub.URL+"/v1")
	tokenPath := filepath.Join(home, "forward-token")
	if err := os.WriteFile(tokenPath, []byte("hub-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "queue", "pending"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "queue", "pending", "001-a.json"), []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := run(context.Background(), []string{"-once"}, &out, discard()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || string(got[0]) != `{"a":1}` {
		t.Fatalf("hub saw %d bodies: %v", len(got), got)
	}
	entries, err := os.ReadDir(filepath.Join(home, "queue", "pending"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected pending drained after -once, found %d entries", len(entries))
	}
}

// cmdline is a throwaway HOME whose default store (~/.memoire) holds one
// pending item, and a loopback hub that would accept it.
type cmdline struct {
	root, store, pending string
	hubURL               string
	hubCalls             *atomic.Int32
}

func newCmdline(t *testing.T) cmdline {
	t.Helper()
	root := t.TempDir()
	c := cmdline{root: root, store: filepath.Join(root, ".memoire"), hubCalls: new(atomic.Int32)}
	c.pending = filepath.Join(c.store, "queue", "pending", "001-a.json")
	if err := os.MkdirAll(filepath.Dir(c.pending), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		c.pending:                               `{"a":1}`,
		filepath.Join(c.store, "forward-token"): "hub-token\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c.hubCalls.Add(1)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"queued": true})
	}))
	t.Cleanup(hub.Close)
	c.hubURL = hub.URL + "/v1"
	return c
}

// run executes main() with args. The environment is built from nothing, so no
// MEMOIRE_* variable of the caller can point the subprocess at a real store.
func (c cmdline) run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = c.root
	cmd.Env = []string{runMainEnv + "=1", "HOME=" + c.root, "MEMOIRE_FORWARD_URL=" + c.hubURL}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// A regression starts the forward loop, which never exits by itself.
	watchdog := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	err = cmd.Wait()
	if !watchdog.Stop() {
		t.Errorf("args %q did not exit; stderr %q", args, errOut.String())
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), out.String(), errOut.String()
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

func TestPositionalArgumentsNeverForward(t *testing.T) {
	cases := []struct {
		name string
		args []string
		arg  string // the argument named on stderr
	}{
		{"status without its dash", []string{"status"}, `"status"`},
		{"unknown word", []string{"bogus"}, `"bogus"`},
		{"empty", []string{""}, `""`},
		{"after a known flag", []string{"-once", "now"}, `"now"`},
		{"after -status", []string{"-status", "now"}, `"now"`},
		{"a flag behind a word", []string{"status", "-once"}, `"status"`},
		{"after the terminator", []string{"--", "-status"}, `"-status"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCmdline(t)
			before := tree(t, c.root)
			code, stdout, stderr := c.run(t, tc.args...)
			if code != 2 {
				t.Errorf("exit code = %d, want 2 (stderr %q)", code, stderr)
			}
			if want := "memoire-forward: unexpected argument " + tc.arg + "\n"; !strings.HasPrefix(stderr, want) {
				t.Errorf("stderr = %q, want prefix %q", stderr, want)
			}
			if !strings.Contains(stderr, "Usage of memoire-forward:") || !strings.Contains(stderr, "-status") {
				t.Errorf("stderr carries no usage: %q", stderr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if n := c.hubCalls.Load(); n != 0 {
				t.Errorf("the hub was called %d time(s)", n)
			}
			if after := tree(t, c.root); !reflect.DeepEqual(before, after) {
				t.Errorf("the store changed: %d paths before, %d after", len(before), len(after))
			}
		})
	}
}

// Without a store, a refused command line must not create one.
func TestPositionalArgumentDoesNotCreateAStore(t *testing.T) {
	t.Parallel()
	c := newCmdline(t)
	if err := os.RemoveAll(c.store); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := c.run(t, "status"); code != 2 {
		t.Errorf("exit code = %d, want 2 (stderr %q)", code, stderr)
	}
	entries, err := os.ReadDir(c.root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("created %v", entries)
	}
}

// The control for the tests above, and the unchanged behaviour of the flags:
// the same store and hub do forward with -once, and only then.
func TestFlagsKeepWorking(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		code     int
		hubCalls int32
		drained  bool
		stdout   string // substring
		stderr   string // substring
	}{
		{[]string{"-status"}, 0, 0, false, `"pending_depth": 1`, ""},
		{[]string{"--status"}, 0, 0, false, `"pending_depth": 1`, ""},
		{[]string{"-once"}, 0, 1, true, "", ""},
		{[]string{"--once"}, 0, 1, true, "", ""},
		{[]string{"--help"}, 1, 0, false, "", "Usage of memoire-forward:"},
		{[]string{"--bogus"}, 1, 0, false, "", "flag provided but not defined: -bogus"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			c := newCmdline(t)
			code, stdout, stderr := c.run(t, tc.args...)
			if code != tc.code {
				t.Errorf("exit code = %d, want %d (stderr %q)", code, tc.code, stderr)
			}
			if !strings.Contains(stdout, tc.stdout) || !strings.Contains(stderr, tc.stderr) {
				t.Errorf("stdout = %q, stderr = %q", stdout, stderr)
			}
			if n := c.hubCalls.Load(); n != tc.hubCalls {
				t.Errorf("hub calls = %d, want %d", n, tc.hubCalls)
			}
			if _, err := os.Stat(c.pending); errors.Is(err, os.ErrNotExist) != tc.drained {
				t.Errorf("pending item: stat err = %v, want drained = %v", err, tc.drained)
			}
		})
	}
}
