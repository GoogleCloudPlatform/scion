//go:build !unix

/*
Copyright 2025 The Scion Authors.
*/

package hooks

import (
	"errors"
	"os"
	"os/exec"
)

// buildEnforcedCmd is unsupported on this platform; see lifecycle_enforced_unix.go.
func (m *LifecycleManager) buildEnforcedCmd(scriptFile *os.File, path, eventName string, asRoot bool) (*exec.Cmd, error) {
	return nil, errors.ErrUnsupported
}

// buildDroppedProvisionCmd is unsupported on this platform; see lifecycle_enforced_unix.go.
func (m *LifecycleManager) buildDroppedProvisionCmd(cmd *exec.Cmd, path string) (*exec.Cmd, error) {
	return nil, errors.ErrUnsupported
}

// applyNonEnforcedProvisionDrop is a no-op on non-Unix platforms where
// SysProcAttr.Credential is unavailable; cmdRunsAsRoot conservatively
// returns true.
func (m *LifecycleManager) applyNonEnforcedProvisionDrop(cmd *exec.Cmd, path, eventName string, euid int) {
}

// cmdRunsAsRoot conservatively returns true on non-Unix platforms where
// SysProcAttr.Credential is unavailable.
func cmdRunsAsRoot(*exec.Cmd) bool {
	return true
}
