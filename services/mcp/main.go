// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// memoire-mcp — thin stdio MCP adapter over Memoire's HTTP read surface.
//
// Per docs/ARCHITECTURE.md, MCP arrives as "a thin adapter over HTTP, not a
// second implementation": every tool delegates to the local API at
// MEMOIRE_ADDR with the bearer token from MEMOIRE_TOKEN_FILE. Read-only —
// no tool writes to the store.
package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/server"
)

const serverName = "memoire"

// defaultAddr is where a client finds the API when the environment names no
// address.
const defaultAddr = "127.0.0.1:37778"

// serverVersion is stamped at build time via
// -ldflags "-X main.serverVersion=<version>" from the repo's VERSION file
// (same MISSING #7 honesty rule as the API's /v1/health). Unstamped builds
// report "dev".
var serverVersion = "dev"

func main() {
	client := clientFromEnv()
	s := server.NewMCPServer(serverName, serverVersion,
		server.WithToolCapabilities(false),
	)
	registerTools(s, client)

	if err := server.ServeStdio(s); err != nil {
		log.Fatalf("memoire-mcp: %v", err)
	}
}

// clientFromEnv builds the API client from the MEMOIRE_* variables. It opens
// no connection and reads no file.
func clientFromEnv() *apiClient {
	// MEMOIRE_BASE_URL is the ratified single knob for every API consumer
	// (memoire:D165, R-10 §3.2); MEMOIRE_ADDR stays as the host:port fallback.
	// With neither, the client is on the loopback default, and only then may
	// it go to the hub when that address refuses the connection (hub.go).
	baseURL := os.Getenv("MEMOIRE_BASE_URL")
	onDefault := false
	if baseURL == "" {
		addr := os.Getenv("MEMOIRE_ADDR")
		if addr == "" {
			addr = defaultAddr
			onDefault = true
		}
		baseURL = fmt.Sprintf("http://%s", addr)
	}
	baseURL = strings.TrimRight(baseURL, "/")

	// An auth/config problem must NOT abort startup or touch the token file
	// before the JSON-RPC handshake: a harness reads a server that dies (or
	// hangs on a FIFO/stalled mount) pre-handshake as "no tools", hiding the
	// problem as a missing capability (inbox 2026-07-30). NO token I/O
	// happens here — not even a warm-up read; the token loads lazily inside
	// bearer() on the first tool call, and every failed call answers with
	// the path tried and the MEMOIRE_TOKEN_FILE override.
	tokenFile := os.Getenv("MEMOIRE_TOKEN_FILE")
	tokenFromEnv := tokenFile != ""
	tokenPathErr := ""
	home := os.Getenv("MEMOIRE_HOME")
	if home == "" {
		if userHome, err := os.UserHomeDir(); err == nil {
			home = filepath.Join(userHome, ".memoire")
		} else if tokenFile == "" {
			tokenPathErr = fmt.Sprintf("cannot resolve home dir for the default token path: %v (set MEMOIRE_TOKEN_FILE or MEMOIRE_HOME)", err)
		}
	}
	if tokenFile == "" && home != "" {
		tokenFile = filepath.Join(home, "token")
	}

	c := newAPIClient(baseURL, tokenFile, tokenFromEnv, tokenPathErr)
	if onDefault && home != "" {
		c.hub = newHubFallback(defaultAddr, home, os.Getenv("MEMOIRE_FORWARD_TOKEN_FILE"))
	}
	return c
}
