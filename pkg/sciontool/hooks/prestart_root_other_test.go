//go:build !unix

/*
Copyright 2026 The Scion Authors.
*/

package hooks

import (
	"os/exec"
	"testing"
)

func TestNonUnixStubs_ConservativeRootAndNoOpDrop(t *testing.T) {
	m := &LifecycleManager{
		AgentHome:        t.TempDir(),
		WorkloadUID:      1000,
		WorkloadGID:      1000,
		WorkloadUsername: "scion",
	}
	cmd := exec.Command("true")
	m.applyNonEnforcedProvisionDrop(cmd, "/home/scion/.scion/hooks/pre-start.d/"+HarnessProvisionHookFilename, EventPreStart, 0)
	if cmd.SysProcAttr != nil {
		t.Fatalf("cmd.SysProcAttr = %+v, want nil on !unix", cmd.SysProcAttr)
	}
	if !cmdRunsAsRoot(cmd) {
		t.Fatal("cmdRunsAsRoot(cmd) = false, want conservative true on !unix")
	}
}
