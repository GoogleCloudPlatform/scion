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

package agent

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// TestStart_ThreadsGitSSHToRunConfig pins the slice-B -> slice-C runtime
// boundary: StartOptions.GitSSH is threaded unchanged onto runtime.RunConfig.GitSSH
// without staging or leaking into container env.
func TestStart_ThreadsGitSSHToRunConfig(t *testing.T) {
	project := templateEnvStart{}.fixture(t)
	want := &api.ProvisionGitSSH{
		Key:        "-----BEGIN OPENSSH PRIVATE KEY-----\nTEST-KEY-NOT-STAGED\n-----END OPENSSH PRIVATE KEY-----\n",
		KnownHosts: "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n",
		Version:    3,
	}
	runCfg, _ := startTemplateEnvRunConfig(t, context.Background(), project, "git-ssh-handoff", func(o *api.StartOptions) {
		o.GitSSH = want
	})
	if runCfg.GitSSH == nil {
		t.Fatal("expected RunConfig.GitSSH to be populated from StartOptions.GitSSH")
	}
	if runCfg.GitSSH.Key != want.Key || runCfg.GitSSH.KnownHosts != want.KnownHosts || runCfg.GitSSH.Version != want.Version {
		t.Errorf("RunConfig.GitSSH = %v, want version %d", runCfg.GitSSH, want.Version)
	}
}
