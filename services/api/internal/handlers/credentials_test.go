// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package handlers

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"memoire/services/api/internal/config"
	"memoire/services/api/internal/db"
	"memoire/services/api/internal/pgtest"
)

// A revoked credential is out of the default list, and include_revoked shows
// it with the epoch of its revocation (Fibery #3178).
func TestListCredentialsRevoked(t *testing.T) {
	for _, eng := range []struct {
		name string
		dsn  func(t *testing.T) string
	}{
		{"sqlite", func(t *testing.T) string { return filepath.Join(t.TempDir(), "memoire.db") }},
		{"postgres", pgtest.Database},
	} {
		t.Run(eng.name, func(t *testing.T) {
			store, err := db.Open(eng.dsn(t), "../../../../schema")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			h := New(config.Config{}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))

			live, err := store.EnsureTokenCredential(t.Context(), "live-token", "live", []string{"read"})
			if err != nil {
				t.Fatal(err)
			}
			gone, err := store.EnsureTokenCredential(t.Context(), "gone-token", "gone", []string{"read"})
			if err != nil {
				t.Fatal(err)
			}
			before := time.Now().Unix()
			req := httptest.NewRequest(http.MethodPost, "/v1/credentials/"+gone.ID+"/revoke", nil)
			req.SetPathValue("id", gone.ID)
			rec := httptest.NewRecorder()
			h.RevokeCredential(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("revoke: status %d: %s", rec.Code, rec.Body)
			}

			// list returns the raw rows by id: a field that is absent is told
			// from one that is zero.
			list := func(query string) (map[string]map[string]any, int, int) {
				t.Helper()
				rec := httptest.NewRecorder()
				h.ListCredentials(rec, httptest.NewRequest(http.MethodGet, "/v1/credentials"+query, nil))
				var body struct {
					Credentials []map[string]any `json:"credentials"`
					Total       int              `json:"total"`
					Hidden      int              `json:"revoked_hidden"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
					t.Fatalf("list %q: status %d, err %v: %s", query, rec.Code, err, rec.Body)
				}
				rows := map[string]map[string]any{}
				for _, c := range body.Credentials {
					rows[c["id"].(string)] = c
				}
				return rows, body.Total, body.Hidden
			}

			for _, query := range []string{"", "?include_revoked=0", "?include_revoked=false"} {
				rows, total, hidden := list(query)
				if rows[gone.ID] != nil || rows[live.ID] == nil || total != 1 || hidden != 1 {
					t.Fatalf("list %q: want the live credential alone and one hidden, got total=%d hidden=%d %v", query, total, hidden, rows)
				}
			}
			for _, query := range []string{"?include_revoked=1", "?include_revoked=true"} {
				rows, total, hidden := list(query)
				if rows[gone.ID] == nil || rows[live.ID] == nil || total != 2 || hidden != 0 {
					t.Fatalf("list %q: want both credentials, got total=%d hidden=%d %v", query, total, hidden, rows)
				}
				if at, _ := rows[gone.ID]["revoked_at_epoch"].(float64); int64(at) < before {
					t.Fatalf("list %q: the revoked row must say when: %v", query, rows[gone.ID])
				}
				if _, ok := rows[live.ID]["revoked_at_epoch"]; ok {
					t.Fatalf("list %q: a live row must have no revoked_at_epoch: %v", query, rows[live.ID])
				}
				for id, row := range rows {
					if at, _ := row["created_at_epoch"].(float64); at <= 0 {
						t.Fatalf("list %q: %s has no created_at_epoch: %v", query, id, row)
					}
				}
			}
		})
	}
}
