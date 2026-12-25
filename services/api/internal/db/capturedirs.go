// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package db

import "context"

// AttachCaptureDirs fills CWD on the hits that project a captured event. A
// project key from before the current identity rules is the bare name of some
// folder or worktree, in no registry: the directory is then the only thing that
// says whose the capture is (Fibery #4309). One statement serves the whole slice,
// by primary keys. A derived observation projects no event and keeps none.
func (s *Store) AttachCaptureDirs(ctx context.Context, hits []SearchHit) error {
	if len(hits) == 0 {
		return nil
	}
	args := make([]any, len(hits))
	for i, h := range hits {
		args[i] = h.ID
	}
	rows, err := s.rdb.QueryContext(ctx, `SELECT o.id, e.cwd FROM observations o
		JOIN events e ON e.id = o.event_id
		WHERE e.cwd IS NOT NULL AND o.id IN (`+placeholders(len(hits))+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	dirs := make(map[int64]string, len(hits))
	for rows.Next() {
		var id int64
		var cwd string
		if err := rows.Scan(&id, &cwd); err != nil {
			return err
		}
		dirs[id] = cwd
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range hits {
		hits[i].CWD = dirs[hits[i].ID]
	}
	return nil
}
