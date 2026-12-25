// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// memoryRule rides on every retrieval tool description; memoryFetchBodies
// rides on the tools that return compact hits (not on
// memoire_get_observations, which is the fetch). L0010 R1 = A rewrote
// memoryRule (Hindsight owns what was decided or learned; Memoire is a
// dated raw capture log) and retired memorySearchShapes, which steered
// searches at derived memory Hindsight now owns. The tool declaration
// remains the carrier agents always read (measured on replayed sessions: the
// rule alone moved citations from 0/3 to 2/3), so the citation discipline is
// carried into the new text.
const memoryRule = " Memoire is a dated capture log: its hits are raw records of what happened in past sessions — prompts, tool calls, tool output, ids — and a hit is dated evidence, not current truth. For what was decided or learned, use Hindsight; a Memoire hit corroborates and dates. Cite a hit's observation id in brackets, e.g. [123456], whenever you rely on it; verify it against the files when one carries it, and when none is found, say the hit is the only carrier found."

const memoryFetchBodies = " Fetch the full body of every hit you rely on with memoire_get_observations."

// includeOwnReadsHelp describes the opt-in to the captures of Memoire's own
// reads, which the API leaves out: a search echoes what it found, so its
// capture matches the next one (Fibery #3097).
const includeOwnReadsHelp = "Also serve the captures of earlier Memoire reads (searches and their results), left out by default"

// allProjectsHelp describes the read across client groups (groups.go).
const allProjectsHelp = "Also serve hits of other clients' projects. Without a project, they are left out by default and the result says how many"

// L0010 R1 = A: the tools are a dated recent raw lookup. They serve raw
// capture projections only — the API serves them by default, so no
// include_derived is sent — never ask for derived observations (no
// kind/exclude_kind/include_proposed parameters), and they bound the read
// to the last `days` days by occurred time (default 30; 0 lifts the bound).
func registerTools(s *server.MCPServer, c *apiClient) {
	s.AddTool(
		mcp.NewTool("memoire_search",
			mcp.WithDescription("Full-text search over recent raw Memoire captures — prompts, tool calls, tool output, ids. Returns compact hits — enough to judge relevance in one trip; fetch full bodies with memoire_get_observations. One line per hit: `[id] kind~ YYYY-MM-DD project provenance/review_state[!]: snippet`. A raw capture renders as `raw` with `observed/accepted`; the date is when the event occurred."+memoryRule+memoryFetchBodies),
			mcp.WithString("q", mcp.Required(), mcp.Description("FTS5 query (words, phrases, OR, NEAR)")),
			mcp.WithString("project", mcp.Description("Limit to one project (e.g. 'liaison'), any client's included")),
			mcp.WithNumber("days", mcp.Description("Look back this many days by occurred time; default 30, 0 lifts the bound")),
			mcp.WithNumber("limit", mcp.Description("Max hits, default 20")),
			mcp.WithBoolean("all_projects", mcp.Description(allProjectsHelp)),
			mcp.WithBoolean("include_memoire_reads", mcp.Description(includeOwnReadsHelp)),
		),
		handleSearch(c),
	)

	s.AddTool(
		mcp.NewTool("memoire_timeline",
			mcp.WithDescription("Most recent raw Memoire captures, newest first (no query needed), bounded to the last `days` days by occurred time (default 30; 0 lifts the bound). Same compact hit format as memoire_search: `[id] kind~ YYYY-MM-DD project provenance/review_state[!]: snippet`."+memoryRule+memoryFetchBodies),
			mcp.WithString("project", mcp.Description("Limit to one project, any client's included")),
			mcp.WithNumber("days", mcp.Description("Look back this many days by occurred time; default 30, 0 lifts the bound")),
			mcp.WithNumber("limit", mcp.Description("Max hits, default 15")),
			mcp.WithBoolean("all_projects", mcp.Description(allProjectsHelp)),
			mcp.WithBoolean("include_memoire_reads", mcp.Description(includeOwnReadsHelp)),
		),
		handleTimeline(c),
	)

	s.AddTool(
		mcp.NewTool("memoire_get_observations",
			mcp.WithDescription("Fetch full observation bodies by id (ids come from memoire_search / memoire_timeline hits)."+memoryRule),
			mcp.WithArray("ids", mcp.Required(), mcp.WithNumberItems(), mcp.Description("Observation ids, e.g. [82446, 82452]")),
		),
		handleGetObservations(c),
	)

	s.AddTool(
		mcp.NewTool("memoire_context",
			mcp.WithDescription("Prompt-ready context block for a topic: searches recent raw Memoire captures and returns a pre-formatted text block suitable for direct inclusion in a prompt. Bounded to the last `days` days by occurred time (default 30; 0 lifts the bound)."+memoryRule+memoryFetchBodies),
			mcp.WithString("q", mcp.Required(), mcp.Description("Topic query (FTS5)")),
			mcp.WithString("project", mcp.Description("Limit to one project, any client's included")),
			mcp.WithNumber("days", mcp.Description("Look back this many days by occurred time; default 30, 0 lifts the bound")),
			mcp.WithNumber("limit", mcp.Description("Max observations, default 10")),
			mcp.WithBoolean("all_projects", mcp.Description(allProjectsHelp)),
			mcp.WithBoolean("include_memoire_reads", mcp.Description(includeOwnReadsHelp)),
		),
		handleContext(c),
	)
}

type toolHandler = func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error)

func readFilterParams(request mcp.CallToolRequest, defaultLimit int) url.Values {
	params := url.Values{}
	if p := request.GetString("project", ""); p != "" {
		params.Set("project", p)
	}
	intParam(params, "limit", request.GetInt("limit", defaultLimit))
	if after := occurredAfter(request); after > 0 {
		params.Set("occurred_after", strconv.FormatInt(after, 10))
	}
	if request.GetBool("include_memoire_reads", false) {
		params.Set("include_memoire_reads", "true")
	}
	return params
}

// maxLookbackDays caps `days` so the bound never overflows a Duration.
const maxLookbackDays = 36500

// occurredAfter turns the `days` argument into the occurred_after epoch the
// API takes: default 30, 0 lifts the bound (returns 0), and a negative value
// is treated as the default rather than silently lifting the bound.
func occurredAfter(request mcp.CallToolRequest) int64 {
	days := request.GetInt("days", 30)
	if days == 0 {
		return 0
	}
	if days < 0 {
		days = 30
	}
	if days > maxLookbackDays {
		days = maxLookbackDays
	}
	return time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
}

func handleSearch(c *apiClient) toolHandler {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		q, err := request.RequireString("q")
		if err != nil {
			return mcp.NewToolResultError("q is required"), nil
		}
		params := readFilterParams(request, 20)
		params.Set("q", q)
		return compactRead(ctx, c, request, "/v1/search", params)
	}
}

func handleTimeline(c *apiClient) toolHandler {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return compactRead(ctx, c, request, "/v1/timeline", readFilterParams(request, 15))
	}
}

// compactRead serves a search or a timeline as compact lines.
func compactRead(ctx context.Context, c *apiClient, request mcp.CallToolRequest, path string, params url.Values) (*mcp.CallToolResult, error) {
	limit, _ := strconv.Atoi(params.Get("limit"))
	resp, note, err := readOwnGroups(ctx, request, limit, func(exclude []string, limit int) (hitsResponse, error) {
		var resp hitsResponse
		params["exclude_project"] = exclude
		intParam(params, "limit", limit)
		return resp, c.get(path, params, &resp)
	})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(withIdentityAlerts(request.GetString("project", ""), resp.IdentityAlerts, compactLines(resp.Hits)+note)), nil
}

// maxHits is the largest limit every topical read of the API takes; a larger one
// falls back to the default.
const maxHits = 200

// readOwnGroups runs a read. When the caller named no project and did not ask
// for all of them, hits of client groups the session is not part of are left
// out: the read runs again without those projects, so that its limit counts
// what is served, and the note says how many hits were left out and how to get
// them. What the API still serves of those projects is dropped here: hits that
// only their directory tells apart, and all of them from an API that does not know
// exclude_project yet. When that empties places on a full page, a wider read fills
// them.
func readOwnGroups(ctx context.Context, request mcp.CallToolRequest, limit int, read func(exclude []string, limit int) (hitsResponse, error)) (hitsResponse, string, error) {
	resp, err := read(nil, limit)
	if err != nil || len(resp.Hits) == 0 || request.GetString("project", "") != "" || request.GetBool("all_projects", false) {
		return resp, "", err
	}
	clients, err := loadClientGroups()
	if err != nil {
		own, total := resolveSession(ctx).project, len(resp.Hits)
		resp.Hits = slices.DeleteFunc(resp.Hits, func(h searchHit) bool { return h.Project != own })
		resp.Context = "" // written by the API from the hits it served
		return resp, fmt.Sprintf("\n\n(The project registry cannot be read, so only project %q is served; %d of the first %d hits were left out: %v. To read them: all_projects=true, or project=<key> for one project.)", own, total-len(resp.Hits), total, err), nil
	}
	if len(clients.byName) == 0 {
		return resp, "", nil
	}
	foreign := foreignTo(clients, resolveSession(ctx))
	total, left := len(resp.Hits), 0
	ask, wide := limit, max(limit, min(4*limit, maxHits))
	for _, h := range resp.Hits {
		if foreign.has(h) {
			left++
			if !foreign.hasKey(h.Project) {
				ask = wide
			}
		}
	}
	if left == 0 {
		return resp, "", nil
	}
	for {
		if resp, err = read(foreign.exclusions(), ask); err != nil {
			return resp, "", err
		}
		served := len(resp.Hits)
		resp.Hits = slices.DeleteFunc(resp.Hits, foreign.has)
		full := served >= ask && len(resp.Hits) < limit
		if limit > 0 && len(resp.Hits) > limit {
			resp.Hits = resp.Hits[:limit]
		}
		if len(resp.Hits) < served {
			resp.Context = "" // written by the API from the hits it served
		}
		if !full || ask == wide {
			break
		}
		ask = wide
	}
	return resp, fmt.Sprintf("\n\n(%d of the first %d hits belong to other clients' projects and were left out. To read them: all_projects=true, or project=<key> for one project.)", left, total), nil
}

type observationRecord struct {
	ID              int64   `json:"id"`
	Project         string  `json:"project"`
	SessionID       string  `json:"session_id,omitempty"`
	Kind            string  `json:"kind"`
	Text            string  `json:"text"`
	OccurredAtEpoch int64   `json:"occurred_at_epoch"`
	ReviewState     string  `json:"review_state"`
	Confidence      float64 `json:"confidence,omitempty"`
	DerivationRunID string  `json:"derivation_run_id,omitempty"`
}

func handleGetObservations(c *apiClient) toolHandler {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ids, err := request.RequireIntSlice("ids")
		if err != nil || len(ids) == 0 {
			return mcp.NewToolResultError("ids is required and must be a non-empty array of observation ids"), nil
		}
		if len(ids) > 50 {
			return mcp.NewToolResultError("too many ids (max 50 per call)"), nil
		}
		// Auth/config failure fails the CALL (isError), like the other three
		// tools — the per-id ERROR lines below are for partial per-id
		// failures only, never for a token problem that dooms every fetch.
		if _, err := c.bearer(); err != nil {
			return mcp.NewToolResultError("memoire auth: " + err.Error()), nil
		}
		// Ids come from search/timeline surfaces that include proposed and
		// noise-flagged observations, so the by-id fetch opts into the same
		// visibility (rejected/superseded/soft-deleted stay hidden).
		params := url.Values{}
		params.Set("include_proposed", "true")
		params.Set("include_noise", "true")
		var blocks []string
		for _, id := range ids {
			var resp struct {
				Observation observationRecord `json:"observation"`
				// Siblings sit beside the record, not inside it: the API
				// attaches them per response, from the same run lookup the
				// search surfaces use.
				Siblings []observationSibling `json:"siblings,omitempty"`
			}
			if err := c.get(fmt.Sprintf("/v1/observations/%d", id), params, &resp); err != nil {
				// A rejected bearer dooms every id — fail the CALL (isError),
				// matching the local-token pre-flight above; only per-id
				// conditions stay as inline ERROR lines.
				if isAuthRejection(err) {
					return mcp.NewToolResultError("memoire auth: " + err.Error()), nil
				}
				blocks = append(blocks, fmt.Sprintf("[%d] ERROR: %v", id, err))
				continue
			}
			o := resp.Observation
			day := time.Unix(o.OccurredAtEpoch, 0).UTC().Format("2006-01-02 15:04")
			header := fmt.Sprintf("[%d] %s (%s, %s UTC, %s", o.ID, o.Kind, o.Project, day, o.ReviewState)
			if o.SessionID != "" {
				header += ", session " + o.SessionID
			}
			header += ")"
			if line := siblingContinuationLine(resp.Siblings); line != "" {
				header += "\n" + line
			}
			blocks = append(blocks, header+"\n"+o.Text)
		}
		return mcp.NewToolResultText(strings.Join(blocks, "\n\n---\n\n")), nil
	}
}

func handleContext(c *apiClient) toolHandler {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		q, err := request.RequireString("q")
		if err != nil {
			return mcp.NewToolResultError("q is required"), nil
		}
		body := map[string]any{
			"q":     q,
			"limit": request.GetInt("limit", 10),
		}
		if after := occurredAfter(request); after > 0 {
			body["occurred_after"] = after
		}
		if p := request.GetString("project", ""); p != "" {
			body["project"] = p
		}
		if request.GetBool("include_memoire_reads", false) {
			body["include_memoire_reads"] = true
		}
		resp, note, err := readOwnGroups(ctx, request, request.GetInt("limit", 10), func(exclude []string, limit int) (hitsResponse, error) {
			var resp hitsResponse
			body["limit"] = limit
			if len(exclude) > 0 {
				body["exclude_projects"] = exclude
			}
			return resp, c.post("/v1/context", body, &resp)
		})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		text := resp.Context
		if strings.TrimSpace(text) == "" {
			text = compactLines(resp.Hits)
		}
		return mcp.NewToolResultText(withIdentityAlerts(request.GetString("project", ""), resp.IdentityAlerts, text+note)), nil
	}
}
