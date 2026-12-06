//go:build unix

/*
Copyright 2026 The Scion Authors.
*/
package commands

import (
	"syscall"
	"testing"
)

func dirMode(t *testing.T, dir string) uint32 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		t.Fatal(err)
	}
	// Stat_t.Mode is uint32 on linux and uint16 on darwin.
	return uint32(st.Mode) & 0o7777
}
