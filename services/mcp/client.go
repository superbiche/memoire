// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type apiClient struct {
	base string
	*tokenSource
	// hub is where a call goes when nothing listens on the default local
	// address (hub.go). Nil when the environment names an address.
	hub *hubFallback

	http *http.Client
}

func newAPIClient(base, tokenFile string, tokenFromEnv bool, tokenPathErr string) *apiClient {
	return &apiClient{
		base:        base,
		tokenSource: &tokenSource{tokenFile: tokenFile, tokenFromEnv: tokenFromEnv, tokenEnv: "MEMOIRE_TOKEN_FILE", tokenPathErr: tokenPathErr},
		http:        &http.Client{Timeout: 5 * time.Second},
	}
}

// tokenSource is the bearer token of ONE server: the file it comes from and
// the value once read. A token never leaves for another server than its own.
type tokenSource struct {
	tokenFile    string
	tokenFromEnv bool
	tokenEnv     string // the variable that names another file
	// tokenPathErr is a startup-time path-resolution failure (no home dir);
	// carried here so it surfaces per-call instead of killing startup.
	tokenPathErr string

	mu     sync.Mutex
	token  string
	warned bool
}

// bearer returns the API token, reading tokenFile on first use and retrying
// on every call until a read succeeds — so a token rendered after launch
// (TPM unlock, secret mount) heals without a restart. No caller may touch
// the token file before the JSON-RPC handshake: the first read happens here,
// inside a tool call. Failures name the path tried and how it was chosen, so
// the error a harness shows is the diagnosis; the first failure is also
// logged to stderr so launcher logs carry it.
func (c *tokenSource) bearer() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" {
		return c.token, nil
	}
	err := c.loadTokenLocked()
	if err != nil && !c.warned {
		c.warned = true
		log.Printf("memoire-mcp: %v — tools stay served; calls fail until the token is readable", err)
	}
	if err != nil {
		return "", err
	}
	return c.token, nil
}

func (c *tokenSource) loadTokenLocked() error {
	if c.tokenPathErr != "" {
		return errors.New(c.tokenPathErr)
	}
	source := fmt.Sprintf("default; set %s to override", c.tokenEnv)
	if c.tokenFromEnv {
		source = "from " + c.tokenEnv
	}
	raw, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return fmt.Errorf("cannot read token file %s (%s): %v", c.tokenFile, source, err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return fmt.Errorf("empty token in %s (%s)", c.tokenFile, source)
	}
	c.token = token
	return nil
}

// searchHit mirrors the API's search/timeline hit shape (db.SearchHit).
type searchHit struct {
	ID          int64  `json:"id"`
	SessionID   string `json:"session_id,omitempty"`
	Project     string `json:"project"`
	Kind        string `json:"kind"`
	ReviewState string `json:"review_state"`
	Text        string `json:"text,omitempty"`
	Snippet     string `json:"snippet"`
	// CapturedAtEpoch is the legacy alias the server has always served for
	// the observation's occurred_at; OccurredAtEpoch is the honest name it
	// serves alongside it. An older server sends only the alias, so the
	// renderer falls back to it rather than dating every line 1970.
	CapturedAtEpoch int64  `json:"captured_at_epoch"`
	OccurredAtEpoch int64  `json:"occurred_at_epoch"`
	Provenance      string `json:"provenance,omitempty"`
	CanInstruct     int    `json:"can_instruct"`
	// Siblings are the hit's co-derived observations (same derivation run)
	// that the API attached. The MCP server renders them and never fetches
	// them: it stays a thin adapter over the HTTP surface.
	Siblings []observationSibling `json:"siblings,omitempty"`
	// CWD is the directory the capture was made in. An older server does not
	// send it.
	CWD string `json:"cwd,omitempty"`
}

// observationSibling mirrors the API's textless sibling pointer
// (db.ObservationSibling).
type observationSibling struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	ReviewState string `json:"review_state"`
	CanInstruct int    `json:"can_instruct"`
}

type hitsResponse struct {
	Hits []searchHit `json:"hits"`
	// Context is the prompt-ready block, /v1/context only.
	Context string `json:"context,omitempty"`
	// IdentityAlerts are liaison:D239 identity-conflict lines the server attaches to
	// project-filtered reads, newest first; tools surface the newest after their
	// results.
	IdentityAlerts []string `json:"identity_alerts,omitempty"`
}

func (c *apiClient) get(path string, params url.Values, out any) error {
	base, token := c.target()
	u := base + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	return c.do(req, token, out)
}

func (c *apiClient) post(path string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	base, token := c.target()
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req, token, out)
}

// httpStatusError carries the API status code so handlers can classify a
// rejected-bearer response (401/403) apart from ordinary per-item failures.
type httpStatusError struct {
	status int
	msg    string
}

func (e *httpStatusError) Error() string { return e.msg }

// isAuthRejection reports whether err is the API refusing the bearer token —
// an auth failure that dooms every request, never a per-item condition.
func isAuthRejection(err error) bool {
	var he *httpStatusError
	return errors.As(err, &he) &&
		(he.status == http.StatusUnauthorized || he.status == http.StatusForbidden)
}

func (c *apiClient) do(req *http.Request, source *tokenSource, out any) error {
	token, err := source.bearer()
	if err != nil {
		return fmt.Errorf("memoire auth: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// The status is known before the body: classify non-200 responses even
	// when reading their body fails (truncated 401s must stay typed auth
	// rejections, not degrade to an untyped read error — review round 3).
	data, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		body := truncate(string(data), 200)
		if readErr != nil {
			body = fmt.Sprintf("%s (body read: %v)", body, readErr)
		}
		return &httpStatusError{
			status: resp.StatusCode,
			msg:    fmt.Sprintf("memoire API %s: HTTP %d: %s", req.URL.Path, resp.StatusCode, body),
		}
	}
	if readErr != nil {
		return readErr
	}
	return json.Unmarshal(data, out)
}

// compactLine renders one hit as:
//
//	[id] kind~ YYYY-MM-DD project provenance/review_state[!]: snippet
//
// `~` after kind marks unreviewed (proposed or lapsed — memoire:D146 R-6);
// `!` after review_state marks can_instruct=1 (an elevated operating note).
// Provenance renders as `-` when the server sends none, so the field count
// is stable and a consumer can split on it.
//
// This shape deliberately DIVERGES from the injection block's line, which is
// unchanged: an MCP caller reads results without a per-id fetch round and
// needs the governance value inline, where the injection block spends its
// budget on body text.
func compactLine(h searchHit) string {
	marker := ""
	if h.ReviewState == "proposed" || h.ReviewState == "lapsed" {
		marker = "~"
	}
	elevated := ""
	if h.CanInstruct == 1 {
		elevated = "!"
	}
	provenance := h.Provenance
	if provenance == "" {
		provenance = "-"
	}
	body := h.Snippet
	if body == "" {
		body = h.Text
	}
	body = strings.Join(strings.Fields(body), " ")
	body = truncate(body, 240)
	// occurred_at_epoch is the honest field; captured_at_epoch is its legacy
	// alias and the only one an older server sends.
	when := h.OccurredAtEpoch
	if when == 0 {
		when = h.CapturedAtEpoch
	}
	day := time.Unix(when, 0).UTC().Format("2006-01-02")
	return fmt.Sprintf("[%d] %s%s %s %s %s/%s%s: %s",
		h.ID, h.Kind, marker, day, h.Project, provenance, h.ReviewState, elevated, body)
}

// A key can hold one identity conflict per copy of a repository, hundreds of
// them: an answer carries the newest few, each cut at a length no ordinary
// line reaches.
const (
	identityAlertsShown = 3
	identityAlertBytes  = 800
)

// withIdentityAlerts appends the identity-conflict lines (operator-facing) the
// server attached to a project-filtered read. The tool's answer comes first and
// the block is bounded, so no number of conflicts pushes the answer out of the
// caller's size limit; the block counts them and says where to read the rest.
func withIdentityAlerts(project string, alerts []string, body string) string {
	if len(alerts) == 0 {
		return body
	}
	shown := alerts[:min(len(alerts), identityAlertsShown)]
	var b strings.Builder
	b.WriteString(body)
	fmt.Fprintf(&b, "\n\nIDENTITY ALERT — surface this to the operator (%d active", len(alerts))
	if len(shown) < len(alerts) {
		fmt.Fprintf(&b, ", the newest %d here; all of them: identity_alerts of GET /v1/timeline?project=%s&limit=1 on the Memoire API",
			len(shown), url.QueryEscape(project))
	}
	b.WriteString("):")
	for _, a := range shown {
		b.WriteString("\n! ")
		b.WriteString(strings.ToValidUTF8(truncate(a, identityAlertBytes), ""))
	}
	return b.String()
}

func compactLines(hits []searchHit) string {
	if len(hits) == 0 {
		return "no observations matched"
	}
	lines := make([]string, 0, len(hits))
	for _, h := range hits {
		lines = append(lines, compactLine(h))
		if line := siblingContinuationLine(h.Siblings); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// siblingContinuationLine renders a hit's run-siblings as one indented
// continuation line under the compact line, indented by two spaces:
//
//	↳ same run: [204165] task~, [204164] task~!
//
// `~` marks unreviewed (proposed or lapsed), `!` marks can_instruct=1 — the
// same two markers the compact line uses. The compact line itself does not
// change: memoire:D0238 pinned its field count, so the siblings ride their
// own line. No text travels, so a caller spends memoire_get_observations
// only on the ids it wants.
//
// Returns "" when the hit has no siblings, so a hit without any renders
// exactly as before. The shape is written twice — once here, once in the
// API's context renderer, which is a separate Go module — and
// docs/INJECTION-AND-SEARCH.md is its single source.
func siblingContinuationLine(siblings []observationSibling) string {
	if len(siblings) == 0 {
		return ""
	}
	parts := make([]string, 0, len(siblings))
	for _, sib := range siblings {
		marker := ""
		if sib.ReviewState == "proposed" || sib.ReviewState == "lapsed" {
			marker = "~"
		}
		if sib.CanInstruct == 1 {
			marker += "!"
		}
		parts = append(parts, fmt.Sprintf("[%d] %s%s", sib.ID, sib.Kind, marker))
	}
	return "  ↳ same run: " + strings.Join(parts, ", ")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func intParam(params url.Values, key string, value int) {
	if value > 0 {
		params.Set(key, strconv.Itoa(value))
	}
}
