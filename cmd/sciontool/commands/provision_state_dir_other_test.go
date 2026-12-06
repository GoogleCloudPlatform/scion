//go:build !unix

/*
Copyright 2026 The Scion Authors.
*/
package commands

import "testing"

func dirMode(t *testing.T, _ string) uint32 {
	t.Helper()
	t.Skip("POSIX mode-bit check requires Unix syscall.Stat_t")
	return 0
}
