// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// closedAddr is a loopback address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// apiStub answers every read and records the bearer token of each call.
func apiStub(t *testing.T, status int) (*httptest.Server, *[]string) {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path+" "+r.Header.Get("Authorization"))
		w.WriteHeader(status)
		fmt.Fprint(w, `{"hits":[]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// hubClientHome is the home of a machine that forwards to forwardURL: the
// forwarder's status and token beside the local token. "" leaves a part out.
func hubClientHome(t *testing.T, forwardURL, forwardToken string) string {
	t.Helper()
	home := t.TempDir()
	files := map[string]string{"token": "local-token\n"}
	if forwardURL != "" {
		files["forward-status.json"] = fmt.Sprintf(`{"forward_url":%q,"last_success_epoch":1}`, forwardURL)
	}
	if forwardToken != "" {
		files["forward-token"] = forwardToken + "\n"
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func defaultClient(localAddr, home string) *apiClient {
	c := newAPIClient("http://"+localAddr, filepath.Join(home, "token"), false, "")
	c.hub = newHubFallback(localAddr, home, "")
	return c
}

func read(c *apiClient) error {
	var out hitsResponse
	return c.get("/v1/search", nil, &out)
}

func TestHubFallbackWhenLocalRefuses(t *testing.T) {
	for _, suffix := range []string{"/v1", "/v1/", ""} {
		hub, calls := apiStub(t, http.StatusOK)
		c := defaultClient(closedAddr(t), hubClientHome(t, hub.URL+suffix, "hub-token"))
		if err := read(c); err != nil {
			t.Fatalf("forward_url ending in %q: the read must reach the hub: %v", suffix, err)
		}
		var out hitsResponse
		if err := c.post("/v1/context", map[string]string{}, &out); err != nil {
			t.Fatalf("forward_url ending in %q: the POST read must reach the hub: %v", suffix, err)
		}
		want := "[/v1/search Bearer hub-token /v1/context Bearer hub-token]"
		if got := fmt.Sprint(*calls); got != want {
			t.Errorf("forward_url ending in %q: the hub got %s, want %s", suffix, got, want)
		}
	}
}

// Whatever a local server answers, it keeps the call: the hub is asked nothing.
func TestHubFallbackNeverAfterAnAnswer(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusInternalServerError} {
		hub, hubCalls := apiStub(t, http.StatusOK)
		local, localCalls := apiStub(t, status)
		c := defaultClient(strings.TrimPrefix(local.URL, "http://"), hubClientHome(t, hub.URL+"/v1", "hub-token"))
		if err := read(c); (err == nil) != (status == http.StatusOK) {
			t.Errorf("local status %d: got error %v", status, err)
		}
		if len(*hubCalls) != 0 {
			t.Errorf("local status %d: the hub was called: %v", status, *hubCalls)
		}
		if got := fmt.Sprint(*localCalls); got != "[/v1/search Bearer local-token]" {
			t.Errorf("local status %d: the local server got %s", status, got)
		}
	}
}

// A local server that accepts the connection and never answers is not a refusal.
func TestHubFallbackNeverOnATimeout(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	hub, hubCalls := apiStub(t, http.StatusOK)
	c := defaultClient(silent.Addr().String(), hubClientHome(t, hub.URL+"/v1", "hub-token"))
	c.http.Timeout = 200 * time.Millisecond
	if err := read(c); err == nil {
		t.Error("a silent local server must fail the call")
	}
	if len(*hubCalls) != 0 {
		t.Errorf("the hub was called: %v", *hubCalls)
	}
}

// The local token never leaves for the hub, even when the hub's own is absent.
func TestHubFallbackNeverSendsTheLocalToken(t *testing.T) {
	hub, hubCalls := apiStub(t, http.StatusOK)
	home := hubClientHome(t, hub.URL+"/v1", "")
	err := read(defaultClient(closedAddr(t), home))
	if err == nil {
		t.Fatal("a call without the hub's token must fail")
	}
	for _, want := range []string{filepath.Join(home, "forward-token"), "MEMOIRE_FORWARD_TOKEN_FILE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if len(*hubCalls) != 0 {
		t.Errorf("the hub was called: %v", *hubCalls)
	}
}

func TestHubFallbackNeedsAUsableAddress(t *testing.T) {
	for _, forwardURL := range []string{"", "hub:37778/v1", "file:///v1", "/v1"} {
		addr := closedAddr(t)
		err := read(defaultClient(addr, hubClientHome(t, forwardURL, "hub-token")))
		if err == nil || !strings.Contains(err.Error(), addr) {
			t.Errorf("forward_url %q: want the refusal of the local address, got %v", forwardURL, err)
		}
	}
}

// The choice is made per call: a local server that starts later is used.
func TestHubFallbackReturnsToLocal(t *testing.T) {
	hub, hubCalls := apiStub(t, http.StatusOK)
	addr := closedAddr(t)
	c := defaultClient(addr, hubClientHome(t, hub.URL+"/v1", "hub-token"))
	if err := read(c); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("the port was taken meanwhile: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"hits":[]}`) })}
	go srv.Serve(l)
	defer srv.Close()
	if err := read(c); err != nil {
		t.Fatal(err)
	}
	if len(*hubCalls) != 1 {
		t.Errorf("the hub got %d calls, want the first one only", len(*hubCalls))
	}
}

// Only a client whose environment names no address gets the fallback, and it
// reads the forwarder's files under MEMOIRE_HOME.
func TestClientFromEnvFallbackOnTheDefaultOnly(t *testing.T) {
	home := t.TempDir()
	for _, tc := range []struct {
		name, baseURL, addr, forwardToken string
		wantBase, wantHubToken            string // no wantHubToken: no fallback
	}{
		{name: "nothing set", wantBase: "http://127.0.0.1:37778", wantHubToken: filepath.Join(home, "forward-token")},
		{name: "its own token file", forwardToken: "/run/hub-token", wantBase: "http://127.0.0.1:37778", wantHubToken: "/run/hub-token"},
		{name: "MEMOIRE_BASE_URL", baseURL: "http://127.0.0.1:37778/", wantBase: "http://127.0.0.1:37778"},
		{name: "MEMOIRE_ADDR", addr: "127.0.0.1:37778", wantBase: "http://127.0.0.1:37778"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MEMOIRE_HOME", home)
			t.Setenv("MEMOIRE_TOKEN_FILE", "")
			t.Setenv("MEMOIRE_BASE_URL", tc.baseURL)
			t.Setenv("MEMOIRE_ADDR", tc.addr)
			t.Setenv("MEMOIRE_FORWARD_TOKEN_FILE", tc.forwardToken)
			c := clientFromEnv()
			if c.base != tc.wantBase || c.tokenFile != filepath.Join(home, "token") {
				t.Errorf("base %q, token file %q", c.base, c.tokenFile)
			}
			if tc.wantHubToken == "" {
				if c.hub != nil {
					t.Error("an address set by the operator must not fall back")
				}
				return
			}
			if c.hub == nil {
				t.Fatal("no fallback on the default address")
			}
			if c.hub.localAddr != "127.0.0.1:37778" || c.hub.statusFile != filepath.Join(home, "forward-status.json") || c.hub.token.tokenFile != tc.wantHubToken {
				t.Errorf("fallback: %q, %q, %q", c.hub.localAddr, c.hub.statusFile, c.hub.token.tokenFile)
			}
		})
	}
}
