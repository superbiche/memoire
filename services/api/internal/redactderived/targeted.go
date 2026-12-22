// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Michel Tomas

package redactderived

// Targeted mode: redact named events and the observations linked to them
// (their raw projection by observations.event_id, derived ones by
// observation_source_events), and no other row.
//
// Why a targeted apply may run beside a live hub on Postgres:
//   - It is one READ COMMITTED transaction. Each selected row is read with
//     FOR NO KEY UPDATE, so the read returns the latest committed version
//     and the row cannot be updated or deleted until this transaction ends.
//     What is redacted is therefore exactly what is overwritten.
//   - A hub write waiting on that lock re-reads the redacted row afterwards.
//     No hub statement writes back a text column of an existing event or
//     observation (they set review state, use flags and deletion marks), so
//     none can restore the old text.
//   - Inserts are not blocked: FOR NO KEY UPDATE is compatible with the key
//     share lock an embedding insert takes on its observation.
//   - Locks are taken in one order (events, then observations, by id), and
//     lock_timeout bounds each wait. A timeout or a deadlock rolls the whole
//     run back; the operator runs it again.
//
// What the locks do not cover: an observation inserted by a derivation that
// had already read the old text. No lock can: the text is in that process.
// So the command wants an attestation that no derivation is running, and an
// apply ends with a check on a fresh snapshot: the links are resolved again,
// and any selected row the ruleset would still change is counted in
// Selection.StillReadable, which makes the run incomplete.
//
// SQLite keeps its single IMMEDIATE transaction and the quiesce guard.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"memoire/services/api/internal/redact"
)

// targetedLockTimeout bounds each wait for a row held by a hub transaction.
const targetedLockTimeout = "10s"

// Selection describes what a targeted run looked at.
type Selection struct {
	EventIDs []int64 `json:"event_ids"`
	// MissingEventIDs are the named events with no row in the store.
	MissingEventIDs []int64 `json:"missing_event_ids"`
	// ObservationIDs are the linked observations.
	ObservationIDs []int64 `json:"observation_ids"`
	// UnredactableRows hit the depth limit and were left as they are.
	UnredactableRows []UnredactableRow `json:"unredactable_rows"`
	// LinkedNotRewritten reports, for every other table that can hold text
	// derived from the selection, its linked rows and how many of them the
	// ruleset would change. A targeted run never rewrites them.
	LinkedNotRewritten map[string]TableReport `json:"linked_not_rewritten"`
	// StillReadable counts, by table, the events and linked observations the
	// ruleset would still change once an apply has committed. Empty when the
	// apply covered them all; absent from a dry-run.
	StillReadable map[string]int `json:"still_readable,omitempty"`
}

// UnredactableRow names a row the scrub refused, never its content.
type UnredactableRow struct {
	Table  string `json:"table"`
	ID     string `json:"id"`
	Column string `json:"column"`
	Reason string `json:"reason"`
}

// Incomplete says why a targeted run did not cover all it was asked to, or
// leaves text derived from the selection readable, or returns "" when neither
// holds. A dry-run answers for the apply it describes.
func (s *Selection) Incomplete() string {
	if s == nil {
		return ""
	}
	var why []string
	if len(s.MissingEventIDs) > 0 {
		why = append(why, fmt.Sprintf("event ids not found: %s", idList(s.MissingEventIDs)))
	}
	if len(s.UnredactableRows) > 0 {
		why = append(why, fmt.Sprintf("%d row(s) could not be redacted and were left as they are (selection.unredactable_rows)", len(s.UnredactableRows)))
	}
	for _, table := range slices.Sorted(maps.Keys(s.StillReadable)) {
		why = append(why, fmt.Sprintf("%d row(s) of %s appeared or changed during the run and still hold a value the ruleset masks: run it again", s.StillReadable[table], table))
	}
	for _, table := range slices.Sorted(maps.Keys(s.LinkedNotRewritten)) {
		if n := s.LinkedNotRewritten[table].RowsChanged; n > 0 {
			why = append(why, fmt.Sprintf("%d linked row(s) of %s hold a value the ruleset masks, and this mode does not rewrite that table (selection.linked_not_rewritten)", n, table))
		}
	}
	return strings.Join(why, "; ")
}

// ParseEventIDs reads a comma-separated id list. An empty list is an error:
// it must never select the whole store.
func ParseEventIDs(s string) ([]int64, error) {
	var ids []int64
	for _, part := range strings.Split(s, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("bad event id %q (want positive integers separated by commas)", part)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// idList renders ids as an SQL IN list; an empty one matches nothing.
func idList(ids []int64) string {
	if len(ids) == 0 {
		return "NULL"
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

// afterTargetedScan is a test seam: it runs inside the apply transaction once
// a table's rows are read (and locked) and rewritten, before the commit.
var afterTargetedScan = func(table string) {}

func queryIDs(ctx context.Context, ex executor, query string) ([]int64, error) {
	rows, err := ex.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// resolve finds the named events that do not exist and the observations
// linked to the named events, as ex sees them now.
func (s *Selection) resolve(ctx context.Context, ex executor) error {
	events := idList(s.EventIDs)
	found, err := queryIDs(ctx, ex, "SELECT id FROM events WHERE id IN ("+events+")")
	if err != nil {
		return fmt.Errorf("resolve events: %w", err)
	}
	s.MissingEventIDs = []int64{}
	for _, id := range s.EventIDs {
		if !slices.Contains(found, id) {
			s.MissingEventIDs = append(s.MissingEventIDs, id)
		}
	}
	// A UNION, not an OR: each side uses its own index.
	s.ObservationIDs, err = queryIDs(ctx, ex, "SELECT id FROM observations WHERE event_id IN ("+events+")"+
		" UNION SELECT observation_id FROM observation_source_events WHERE event_id IN ("+events+") ORDER BY 1")
	if err != nil {
		return fmt.Errorf("resolve linked observations: %w", err)
	}
	return nil
}

func runTargeted(ctx context.Context, c *store, redactor *redact.Redactor, opts Options, report *Report) error {
	sel := &Selection{
		EventIDs:           slices.Compact(slices.Sorted(slices.Values(opts.EventIDs))),
		UnredactableRows:   []UnredactableRow{},
		LinkedNotRewritten: map[string]TableReport{},
	}
	report.Selection = sel

	// Reads first, on one read-only snapshot: a dry-run does everything
	// here; an apply only looks at what it will not rewrite, before it
	// takes any lock.
	err := c.inTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ex executor) error {
		// The identity paths are reported, not refused on: this run neither
		// rewrites them nor claims anything about the rest of the store.
		preflight, err := preflightScan(ctx, ex, redactor, true)
		if err != nil {
			return err
		}
		report.PreflightHits = preflight
		if err := sel.resolve(ctx, ex); err != nil {
			return err
		}
		if err := sel.scanLinked(ctx, ex, redactor, &sel.UnredactableRows); err != nil {
			return err
		}
		if opts.Apply {
			return nil
		}
		return sel.redact(ctx, c, ex, redactor, false, report)
	})
	if err != nil || !opts.Apply {
		return err
	}

	err = c.inTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ex executor) error {
		if c.pg() {
			if _, err := ex.ExecContext(ctx, "SET LOCAL lock_timeout = '"+targetedLockTimeout+"'"); err != nil {
				return fmt.Errorf("set lock_timeout: %w", err)
			}
		}
		return sel.redact(ctx, c, ex, redactor, true, report)
	})
	if err != nil {
		return err
	}
	return c.inTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ex executor) error {
		return sel.check(ctx, ex, redactor)
	})
}

// scanLinked fills LinkedNotRewritten from the links resolve found.
func (s *Selection) scanLinked(ctx context.Context, ex executor, redactor *redact.Redactor, unredactable *[]UnredactableRow) error {
	for _, t := range targets {
		if t.linked == nil {
			continue
		}
		where := t.linked(idList(s.EventIDs), idList(s.ObservationIDs))
		tr, _, _, err := scanTable(ctx, ex, redactor, t, scope{tail: " WHERE " + where, unredactable: unredactable})
		if err != nil {
			return fmt.Errorf("scan linked %s: %w", t.table, err)
		}
		s.LinkedNotRewritten[t.table] = tr
	}
	return nil
}

// check looks at the selection again after an apply: it fills StillReadable
// and brings LinkedNotRewritten up to date. Rows that cannot be redacted are
// already in UnredactableRows, unless they came during the run: an event or an
// observation then counts as still readable, a linked row is added to the list.
func (s *Selection) check(ctx context.Context, ex executor, redactor *redact.Redactor) error {
	if err := s.resolve(ctx, ex); err != nil {
		return err
	}
	var refused []UnredactableRow
	for _, t := range targets {
		if t.linked != nil {
			continue
		}
		ids := s.EventIDs
		if t.table == "observations" {
			ids = s.ObservationIDs
		}
		seen := len(refused)
		tr, _, _, err := scanTable(ctx, ex, redactor, t, scope{tail: " WHERE id IN (" + idList(ids) + ")", unredactable: &refused})
		if err != nil {
			return fmt.Errorf("check %s: %w", t.table, err)
		}
		left := tr.RowsChanged
		for _, row := range refused[seen:] {
			if !slices.Contains(s.UnredactableRows, row) {
				left++
			}
		}
		if left > 0 {
			if s.StillReadable == nil {
				s.StillReadable = map[string]int{}
			}
			s.StillReadable[t.table] = left
		}
	}
	seen := len(refused)
	if err := s.scanLinked(ctx, ex, redactor, &refused); err != nil {
		return err
	}
	for _, row := range refused[seen:] {
		if !slices.Contains(s.UnredactableRows, row) {
			s.UnredactableRows = append(s.UnredactableRows, row)
		}
	}
	return nil
}

// redact covers the selected events, then the observations linked to them.
// On a Postgres apply every row is locked by the read that feeds its update.
func (s *Selection) redact(ctx context.Context, c *store, ex executor, redactor *redact.Redactor, apply bool, report *Report) error {
	tail := func(ids []int64) string {
		q := " WHERE id IN (" + idList(ids) + ") ORDER BY id"
		if apply && c.pg() {
			q += " FOR NO KEY UPDATE"
		}
		return q
	}
	for _, t := range targets {
		if t.linked != nil {
			continue
		}
		ids := s.EventIDs
		if t.table == "observations" {
			// Resolved again once the events are locked: the first look may
			// be older than this transaction.
			if err := s.resolve(ctx, ex); err != nil {
				return err
			}
			ids = s.ObservationIDs
		}
		if err := redactTable(ctx, c, ex, redactor, t, scope{tail: tail(ids), unredactable: &s.UnredactableRows}, apply, report); err != nil {
			return err
		}
		if apply {
			afterTargetedScan(t.table)
		}
	}
	return nil
}

// inTx runs fn in one transaction: opts on Postgres; on SQLite, BEGIN
// IMMEDIATE for a write and no transaction for a read, as in the full mode.
func (s *store) inTx(ctx context.Context, opts *sql.TxOptions, fn func(executor) error) error {
	if s.pg() {
		tx, err := s.BeginTx(ctx, opts)
		if err != nil {
			return fmt.Errorf("begin transaction: %w", err)
		}
		defer tx.Rollback() // no-op after COMMIT
		if err := fn(tx); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
		return nil
	}
	if opts.ReadOnly {
		return fn(s)
	}
	if _, err := s.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}
	if err := fn(s); err != nil {
		_, rerr := s.ExecContext(ctx, "ROLLBACK")
		return errors.Join(err, rerr)
	}
	if _, err := s.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
