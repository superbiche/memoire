// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// memoire-forward is the client half of remote-capable capture (memoire:D147
// slice 3): it drains the LOCAL file queue to the hub in batches
// (POST /v1/events/batch, or POST /v1/events for a single envelope), deleting
// a local copy only once the hub acknowledged that envelope. See
// services/api/internal/forwarder for semantics.
//
// Modes:
//
//	memoire-forward            run the forward loop until signalled
//	memoire-forward -once      one drain cycle, then exit
//	memoire-forward -status    print client-visible queue depths + last
//	                           forwarder status as JSON, then exit (works
//	                           without MEMOIRE_FORWARD_URL — it never talks
//	                           to the hub)
//
// A positional argument is refused with exit code 2 before anything is read:
// `memoire-forward status` is not `-status`.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"memoire/services/api/internal/config"
	"memoire/services/api/internal/forwarder"
)

// errUnexpectedArgument is a refused command line, already reported on stderr.
var errUnexpectedArgument = errors.New("unexpected argument")

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, logger); err != nil {
		if errors.Is(err, errUnexpectedArgument) {
			os.Exit(2)
		}
		logger.Error("memoire-forward", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer, logger *slog.Logger) error {
	fs := flag.NewFlagSet("memoire-forward", flag.ContinueOnError)
	once := fs.Bool("once", false, "run one drain cycle and exit")
	statusOnly := fs.Bool("status", false, "print queue depths + forward status as JSON and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// Before any configuration is read: everything below creates directories,
	// and without a flag it forwards the live queue to the hub.
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "memoire-forward: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return errUnexpectedArgument
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		return fmt.Errorf("ensure directories: %w", err)
	}

	if *statusOnly {
		out := map[string]any{
			"depths":      forwarder.MeasureDepths(cfg),
			"forward_url": cfg.ForwardURL,
		}
		if b, err := os.ReadFile(forwarder.StatusPath(cfg)); err == nil {
			var st forwarder.Status
			if json.Unmarshal(b, &st) == nil {
				out["forward_status"] = st
			}
		}
		body, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, string(body))
		return nil
	}

	fwd, err := forwarder.New(cfg, logger.With("component", "forwarder"))
	if err != nil {
		return fmt.Errorf("init forwarder: %w", err)
	}

	if *once {
		fwd.Reconcile(ctx)
		fwd.ForwardOnce(ctx)
		return nil
	}
	logger.Info("memoire forward loop starting", "home", cfg.Home, "forward_url", cfg.ForwardURL)
	fwd.Run(ctx)
	return nil
}
