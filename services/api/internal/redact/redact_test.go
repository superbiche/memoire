// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Michel Tomas

package redact

import "testing"

// The rules identity Memoire stamps on every envelope. A core upgrade that
// changes it is a deliberate edit here and in the docs that name the version.
func TestRulesVersionPin(t *testing.T) {
	if RulesVersion != "redact-v8" {
		t.Fatalf("RulesVersion = %q, want redact-v8", RulesVersion)
	}
}
