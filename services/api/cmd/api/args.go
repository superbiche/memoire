// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"

	"memoire/services/api/internal/buildinfo"
)

const usageText = `Usage: memoire-api [--version | --help]

Without arguments, memoire-api starts the service: it creates MEMOIRE_HOME when
missing, applies the schema migrations, drains the file queue into the database
and serves HTTP until SIGINT or SIGTERM.

  --version    print the version and exit
  -h, --help   print this help and exit

The service takes its configuration from the environment:

  MEMOIRE_HOME                store root: database, queue, raw custody, token
                              (default ~/.memoire)
  MEMOIRE_ADDR                bind address (default 127.0.0.1:37778)
  MEMOIRE_DB                  SQLite path or postgres:// DSN
                              (default $MEMOIRE_HOME/memoire.db)
  MEMOIRE_SCHEMA_DIR          migrations directory (default: ./schema, then
                              next to the binary)
  MEMOIRE_REDACT              0 disables secret redaction (default 1)
  MEMOIRE_FAILED_TTL_DAYS     days a failed queue item is kept, 0 keeps it for
                              ever (default 30)
  MEMOIRE_SKEW_ALERT_SECONDS  future clock skew counted as a fault, 0 disables
                              (default 60)
  MEMOIRE_EMBED_URL           query-embedding service; unset leaves search
                              full-text only
  MEMOIRE_EMBED_TOKEN_FILE    bearer for that service (default: the API's own
                              token)
  MEMOIRE_EMBED_BUDGET_MS     time budget of one query embedding, 0 uses the
                              built-in default
  MEMOIRE_HYBRID_SEARCH       1 makes hybrid search the default
`

// handleArgs answers the command line. done is false only when there are no
// arguments at all, the one invocation that starts the service: `memoire-api
// --version` used to be ignored, and it opened the default database and drained
// a live queue into it. Exit codes: 0 for --version and --help, 2 for anything
// else.
func handleArgs(args []string, stdout, stderr io.Writer) (done bool, code int) {
	if len(args) == 0 {
		return false, 0
	}
	fs := flag.NewFlagSet("memoire-api", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors and usage are printed below, once each
	version := fs.Bool("version", false, "")

	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(stdout, usageText)
		return true, 0
	case err != nil:
	case fs.NArg() > 0:
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case !*version: // "--version=false" or a bare "--"
		err = fmt.Errorf("unexpected argument %q", args[0])
	default:
		fmt.Fprintf(stdout, "memoire-api %s\n", buildinfo.Public())
		return true, 0
	}
	fmt.Fprintf(stderr, "memoire-api: %v\nRun 'memoire-api --help' for usage.\n", err)
	return true, 2
}
