// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

package cmd

import (
	"bytes"
	"sync"
)

// syncBuffer collects the output of a running program while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
