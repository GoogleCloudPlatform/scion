//go:build linux

// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package trajectory

import (
	"context"
	"syscall"
	"testing"
)

func TestSandboxExecutor_BuildCommand_PdeathsigLinux(t *testing.T) {
	e, err := newSandboxExecutorWithEUID(SandboxExecutorConfig{
		HomeDir:     "/home/scion",
		WorkloadUID: 1001,
		WorkloadGID: 1002,
	}, func() int { return 0 })
	if err != nil {
		t.Fatalf("newSandboxExecutorWithEUID: %v", err)
	}
	cmd, err := e.buildCommand(context.Background(), NormalizeExecRequest{
		Command: []string{"/bin/true"},
	})
	if err != nil {
		t.Fatalf("buildCommand: %v", err)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Errorf("SysProcAttr.Pdeathsig = %v, want SIGKILL", cmd.SysProcAttr)
	}
}
