// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Michel Tomas

// Package redacttest builds synthetic credential shapes for tests. Every value
// is assembled at run time from a prefix and an obvious filler, so no source
// line holds anything a secret scanner would take for a credential.
package redacttest

import "strings"

// Shape is one synthetic value and the rule expected to mask it.
type Shape struct {
	Rule  string
	Value string
}

func filler(n int) string {
	return strings.Repeat("SyntheticFiller", n/15+1)[:n]
}

// V8Shapes returns one value for each rule redact-v8 added. redact-v7 leaves
// all of them readable in neutral prose.
func V8Shapes() []Shape {
	return []Shape{
		{"github-stateless-token", "ghs" + "_1234567_" + filler(36) + "." + filler(60) + "." + filler(43)},
		{"gitlab-job-token", "glcbt" + "-" + filler(24)},
		{"cloudflare-token", "cfut" + "_" + filler(48)},
		{"gemini-auth-key", "AQ" + "." + filler(52)},
		{"antiphon-capability-token", "antiphon" + "_cap_" + filler(43)},
	}
}
