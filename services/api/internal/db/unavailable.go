// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mattn/go-sqlite3"
)

// Unavailable reports whether a store error comes from the connection or from
// the state of the server (a restart, a failover to a read-only standby, too
// many connections, a full disk, a missing migration), so that it says nothing
// about the data and the same write can succeed later.
//
// An error the server returned is judged by its class: the few classes with
// which a database refuses the data it was given are not Unavailable, everything
// else is. So an unforeseen code keeps an event waiting instead of losing it. An
// error made on this side is Unavailable only when it is a known kind of
// connection error: the others are the store's own validation.
func Unavailable(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		if len(pg.Code) != 5 {
			return true
		}
		switch pg.Code[:2] {
		case "21", // cardinality violation
			"22", // data exception: a NUL byte, a number out of range, bad JSON
			"23", // integrity constraint violation
			"44", // WITH CHECK OPTION violation
			"54", // program limit exceeded: a text too long for tsvector
			"P0": // raised by a trigger of the schema
			return false
		}
		return true
	}
	var lite sqlite3.Error
	if errors.As(err, &lite) {
		switch lite.Code {
		case sqlite3.ErrError, sqlite3.ErrTooBig, sqlite3.ErrConstraint, sqlite3.ErrMismatch, sqlite3.ErrRange:
			return false
		}
		return true
	}
	for _, target := range []error{
		context.Canceled, context.DeadlineExceeded,
		driver.ErrBadConn, sql.ErrConnDone, sql.ErrTxDone,
		io.EOF, io.ErrUnexpectedEOF, net.ErrClosed,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	var connect *pgconn.ConnectError
	var network net.Error
	return errors.As(err, &connect) || errors.As(err, &network) || pgconn.SafeToRetry(err)
}
