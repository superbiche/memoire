// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// hubFallback sends the calls of a half-plumbed client toward the hub. On a
// machine that only forwards its events, no API listens on the local default
// address; when the environment does not carry MEMOIRE_BASE_URL either, every
// call would fail there. The forwarder of that machine records the hub's
// address in $MEMOIRE_HOME/forward-status.json, so the call goes there.
//
// Two limits (docs/INJECTION-AND-SEARCH.md, "Base-URL resolution"):
//   - only a refused connection opens the fallback. A local server that answers,
//     whatever it answers, and one that is slow keep the call;
//   - the hub gets the token the forwarder uses for that same address, never
//     the token of the local server.
type hubFallback struct {
	localAddr  string
	statusFile string
	token      *tokenSource
	logged     atomic.Bool
}

func newHubFallback(localAddr, home, forwardTokenFile string) *hubFallback {
	token := &tokenSource{tokenFile: forwardTokenFile, tokenFromEnv: forwardTokenFile != "", tokenEnv: "MEMOIRE_FORWARD_TOKEN_FILE"}
	if forwardTokenFile == "" {
		token.tokenFile = filepath.Join(home, "forward-token")
	}
	return &hubFallback{localAddr: localAddr, statusFile: filepath.Join(home, "forward-status.json"), token: token}
}

// target returns the server of the next call and the source of its token. The
// choice is made per call, before anything is sent: a local server that starts
// later is used from then on, and no request is ever sent twice.
func (c *apiClient) target() (string, *tokenSource) {
	if c.hub != nil && refuses(c.hub.localAddr) {
		if base := c.hub.base(); base != "" {
			if !c.hub.logged.Swap(true) {
				log.Printf("memoire-mcp: %s refuses the connection and MEMOIRE_BASE_URL is not set: calls go to %s, the hub of this machine's forwarder", c.hub.localAddr, base)
			}
			return base, c.hub.token
		}
	}
	return c.base, c.tokenSource
}

// refuses reports whether nothing listens on addr. A timeout or any other
// failure is not a refusal.
func refuses(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return errors.Is(err, syscall.ECONNREFUSED)
	}
	conn.Close()
	return false
}

// base is the API base of the forwarder's hub without its /v1 suffix, or ""
// when no forwarder recorded a usable one.
func (h *hubFallback) base() string {
	raw, err := os.ReadFile(h.statusFile)
	if err != nil {
		return ""
	}
	var status struct {
		ForwardURL string `json:"forward_url"`
	}
	if json.Unmarshal(raw, &status) != nil {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(status.ForwardURL), "/")
	base = strings.TrimRight(strings.TrimSuffix(base, "/v1"), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return base
}
