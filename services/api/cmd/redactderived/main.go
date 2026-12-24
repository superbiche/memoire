// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// memoire-redact-derived — apply the current redaction ruleset to the derived stores
// (memoire:D144 residual; see internal/redactderived). DRY-RUN by default.
// Apply is double-gated: --apply AND MEMOIRE_REDACT_DERIVED_APPLY=yes, and
// refuses while a memoire-derive process is alive. The quiesce guard has no
// environment bypass (hermetic tests substitute guardedProcessRunning
// in-process).
// Operator runbook: stop memoire.service around --apply so the drainer's
// writes cannot queue behind the big IMMEDIATE transaction and poison.
//
// Postgres hub (redact-v5 S2a): --db postgres://… (or a postgres DSN in
// MEMOIRE_DB) selects the Postgres engine — the store is opened raw, no
// migrations or DDL, and every run rides ONE REPEATABLE READ transaction
// (apply: all-or-nothing; dry-run: READ ONLY). The process check is
// meaningless there (the API runs in another pod), so a Postgres apply
// instead refuses without the explicit operator attestation
// --i-have-quiesced-the-hub (RUNBOOK "Re-sweep on the Postgres hub"). The
// report names the store by its password-redacted DSN; the DSN password
// never reaches stdout, stderr or the report file.
//
// Targeted run: --event-ids 1,2,3 limits the run to those events and their
// linked observations. Same double gate; on Postgres the hub may keep serving,
// because the apply locks the rows it rewrites, but no derivation may run:
// --i-have-quiesced-derivation attests it (internal/redactderived/targeted.go
// gives the argument). A named event that does not exist, a row that cannot be
// redacted, and linked text left readable are in the report and make the exit
// status 1; the other rows are done all the same.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"

	memdb "memoire/services/api/internal/db"
	"memoire/services/api/internal/redactderived"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "memoire-redact-derived:", err)
		os.Exit(1)
	}
}

// guardedProcessRunning reports the live process the SQLite engine's quiesce
// guard watches, with the pgrep listing for stderr. It is a package variable
// so hermetic tests can substitute it in-process; there is deliberately NO
// environment override (an env bypass is reachable from an operator shell, a
// test seam is not). Same seam as memoire-purge.
var guardedProcessRunning = func() (proc string, listing []byte) {
	const name = "memoire-derive"
	out, err := exec.Command("pgrep", "-af", name).Output()
	if err == nil && len(out) > 0 {
		return name, out
	}
	return "", nil
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("memoire-redact-derived", flag.ContinueOnError)
	fs.SetOutput(stderr)

	home, _ := os.UserHomeDir()
	var opts redactderived.Options
	var reportPath string
	var hubQuiesced bool
	var derivationQuiesced bool
	var eventIDs string
	fs.StringVar(&opts.DBPath, "db", "", "store: SQLite path or postgres:// DSN (default: a postgres DSN in MEMOIRE_DB, else <home>/memoire.db)")
	fs.StringVar(&opts.RedactionKeyPath, "redaction-key", home+"/.memoire/redaction-key", "redaction HMAC key path")
	fs.BoolVar(&opts.Apply, "apply", false, "apply changes (also requires MEMOIRE_REDACT_DERIVED_APPLY=yes)")
	fs.BoolVar(&hubQuiesced, "i-have-quiesced-the-hub", false, "Postgres only: attest the hub is quiesced (no API/derive work against the store; required for --apply without --event-ids)")
	fs.BoolVar(&derivationQuiesced, "i-have-quiesced-derivation", false, "Postgres only: attest that no derivation runs against the store (enough for --apply with --event-ids; the hub API may keep serving)")
	fs.StringVar(&eventIDs, "event-ids", "", "comma-separated event ids: limit the run to these events and their linked observations")
	fs.StringVar(&reportPath, "report", "", "optional machine-readable JSON report path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// The flag's presence decides, not its value: --event-ids "" (an unset
	// shell variable) must fail, never fall back to the whole store.
	var parseErr error
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "event-ids" {
			opts.EventIDs, parseErr = redactderived.ParseEventIDs(eventIDs)
		}
	})
	if parseErr != nil {
		return fmt.Errorf("--event-ids: %w", parseErr)
	}

	// MEMOIRE_DB is consulted only for a Postgres DSN (the hub pods carry
	// it from the memoire-pg-app secret): an explicit --db wins, and the
	// default otherwise stays <home>/memoire.db (a non-postgres MEMOIRE_DB
	// is ignored).
	switch {
	case opts.DBPath != "":
	case memdb.IsPostgresDSN(os.Getenv("MEMOIRE_DB")):
		opts.DBPath = os.Getenv("MEMOIRE_DB")
	default:
		opts.DBPath = filepath.Join(home, ".memoire", "memoire.db")
	}
	isPG := memdb.IsPostgresDSN(opts.DBPath)
	if (hubQuiesced || derivationQuiesced) && !isPG {
		return errors.New("--i-have-quiesced-the-hub and --i-have-quiesced-derivation apply only to a Postgres store; the SQLite engine checks for a live memoire-derive process itself")
	}

	if !isPG {
		if _, err := os.Stat(opts.DBPath); err != nil {
			return fmt.Errorf("database not found: %s", opts.DBPath)
		}
	}

	if opts.Apply {
		if os.Getenv("MEMOIRE_REDACT_DERIVED_APPLY") != "yes" {
			return errors.New("REFUSING --apply: MEMOIRE_REDACT_DERIVED_APPLY=yes not set (double gate)")
		}
		if isPG {
			// No process check across pods: explicit operator attestation
			// (same model as memoire-purge's Postgres gate). A targeted
			// apply locks its rows, so the API may keep serving, but a
			// derivation could write back text it had already read.
			if opts.EventIDs != nil && !hubQuiesced && !derivationQuiesced {
				return errors.New("REFUSING --apply --event-ids on Postgres: pass --i-have-quiesced-derivation once no derivation runs against the store (the hub API may keep serving)")
			}
			if !hubQuiesced && opts.EventIDs == nil {
				return errors.New("REFUSING --apply on Postgres: pass --i-have-quiesced-the-hub after quiescing the hub — no API or derive work against the store (RUNBOOK \"Re-sweep on the Postgres hub\")")
			}
		} else if proc, listing := guardedProcessRunning(); proc != "" {
			fmt.Fprintf(stderr, "%s", listing)
			return fmt.Errorf("REFUSING --apply: a %s process is running — quiesce derivation first", proc)
		}
	}

	report, err := redactderived.Run(context.Background(), opts)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return err
	}
	if reportPath != "" {
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(reportPath, append(b, '\n'), 0o600); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}
	if !opts.Apply {
		fmt.Fprintln(stderr, "dry-run: no changes made (use --apply with MEMOIRE_REDACT_DERIVED_APPLY=yes)")
	}
	if why := report.Selection.Incomplete(); why != "" {
		return fmt.Errorf("targeted run incomplete: %s; the other selected rows were processed", why)
	}
	return nil
}
