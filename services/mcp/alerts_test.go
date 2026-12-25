// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A key with many identity conflicts must not cost the caller its answer:
// the answer comes first, then a bounded block that counts the conflicts,
// shows the newest and says where to read the rest (Fibery #4258).
func TestIdentityAlertsFollowTheAnswerAndStayBounded(t *testing.T) {
	alerts := make([]string, 120) // newest first, the API's order
	for i := range alerts {
		alerts[i] = fmt.Sprintf("conflict-%03d %s", i, strings.Repeat("é", 2000))
	}
	reply := func(hits []map[string]any, context string) string {
		b, err := json.Marshal(map[string]any{"hits": hits, "context": context, "identity_alerts": alerts})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	hit := []map[string]any{{"id": 7, "kind": "raw", "project": "my app", "snippet": "the-answer"}}

	for _, tc := range []struct {
		name  string
		tool  func(*apiClient) toolHandler
		reply string
		first string
	}{
		{"search", handleSearch, reply(hit, ""), "[7] raw"},
		{"search without a hit", handleSearch, reply(nil, ""), "no observations matched"},
		{"timeline", handleTimeline, reply(hit, ""), "[7] raw"},
		{"context", handleContext, reply(hit, "written-context"), "written-context"},
	} {
		c, _ := recordingServer(t, tc.reply)
		got := resultText(t, callTool(t, tc.tool(c), map[string]any{"q": "needle", "project": "my app"}))
		if !strings.HasPrefix(got, tc.first) {
			t.Errorf("%s: the answer does not come first: %.120q", tc.name, got)
		}
		if len(got) > 4000 {
			t.Errorf("%s: %d bytes for 120 alerts", tc.name, len(got))
		}
		for _, want := range []string{
			"IDENTITY ALERT — surface this to the operator (120 active",
			"conflict-000", "conflict-001", "conflict-002",
			"identity_alerts of GET /v1/timeline?project=my+app&limit=1",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: missing %q", tc.name, want)
			}
		}
		if strings.Contains(got, "conflict-003") {
			t.Errorf("%s: more than the newest three conflicts are shown", tc.name)
		}
		if strings.ContainsRune(got, '\uFFFD') {
			t.Errorf("%s: a cut line leaves a broken character", tc.name)
		}
	}

	// A short list is shown whole, with nothing to read elsewhere.
	alerts = []string{"conflict-000", "conflict-001"}
	c, _ := recordingServer(t, reply(hit, ""))
	got := resultText(t, callTool(t, handleSearch(c), map[string]any{"q": "needle", "project": "my app"}))
	if !strings.HasSuffix(got, "IDENTITY ALERT — surface this to the operator (2 active):\n! conflict-000\n! conflict-001") {
		t.Errorf("short list: %q", got)
	}
}
