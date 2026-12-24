// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The container unit of this repository names the values it cannot run without,
// and the service refuses to start when one of them is missing. On 2026-07-22 a
// unit without MEMOIRE_DB opened a new SQLite file in place of the production
// store, and reported healthy.
func TestQuadletServiceRefusesAMissingRequiredValue(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/quadlet/memoire.container")
	if err != nil {
		t.Fatal(err)
	}
	unit := map[string]string{}
	envFile := false
	for _, line := range strings.Split(string(raw), "\n") {
		if assignment, ok := strings.CutPrefix(line, "Environment="); ok {
			name, value, _ := strings.Cut(assignment, "=")
			unit[name] = value
		}
		envFile = envFile || strings.HasPrefix(line, "EnvironmentFile=")
	}
	required := strings.Split(unit["MEMOIRE_REQUIRE_ENV"], ",")
	if !envFile || required[0] == "" {
		t.Fatalf("the unit takes values from a file (%v) and must name the ones it needs: %q", envFile, required)
	}
	for _, name := range required {
		if _, inline := unit[name]; inline {
			t.Errorf("%s is set in the unit itself, where every install would put it back: it belongs in the file", name)
		}
	}
	if _, inline := unit["MEMOIRE_DB"]; inline || !strings.Contains(unit["MEMOIRE_REQUIRE_ENV"], "MEMOIRE_DB") {
		t.Error("the unit must take MEMOIRE_DB from its file, and require it")
	}

	bin := build(t, "api")
	for _, missing := range required {
		for label, blank := range map[string]string{"absent": "", "empty": missing + "=", "blank": missing + "=  "} {
			t.Run(missing+" "+label, func(t *testing.T) {
				home := t.TempDir()
				cmd := exec.Command(bin)
				cmd.Dir = home
				cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
				for name, value := range unit {
					switch name { // the paths and the port of the container
					case "MEMOIRE_HOME":
						value = home
					case "MEMOIRE_ADDR":
						value = "127.0.0.1:0"
					case "MEMOIRE_SCHEMA_DIR":
						value = absolute(t, "../../../schema")
					}
					cmd.Env = append(cmd.Env, name+"="+value)
				}
				for _, name := range required {
					if name != missing {
						cmd.Env = append(cmd.Env, name+"=set")
					}
				}
				if blank != "" {
					cmd.Env = append(cmd.Env, blank)
				}
				var out bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &out
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				// A service that starts all the same is the failure: end it.
				stop := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
				defer stop.Stop()
				_ = cmd.Wait()
				if cmd.ProcessState.ExitCode() <= 0 || !strings.Contains(out.String(), "requires "+missing) {
					t.Errorf("want a refusal that names %s, got exit %d: %s", missing, cmd.ProcessState.ExitCode(), out.String())
				}
				if left, _ := filepath.Glob(filepath.Join(home, "*")); len(left) != 0 {
					t.Errorf("a refused start left %v", left)
				}
			})
		}
	}
}
