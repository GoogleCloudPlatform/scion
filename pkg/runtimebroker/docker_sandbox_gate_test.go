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

package runtimebroker

import (
	"context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// TestDockerSandboxExperimentRefusal: a dispatch to the docker-sandbox
// runtime is refused unless the hub forwarded
// broker.docker_sandbox_runtime (in ctx on start and restart, in the create
// config on create); other runtimes are never refused.
func TestDockerSandboxExperimentRefusal(t *testing.T) {
	gate := &api.HubAgentDefaults{Experiments: []string{experiments.DockerSandboxRuntime}}
	gateCtx := api.ContextWithHubAgentDefaults(context.Background(), gate)
	bg := context.Background()
	sandbox := scionrt.NewDockerSandboxRuntimeForTest("sbx", t.TempDir())
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		in      startContextInputs
		rtType  string
		rt      scionrt.Runtime
		refused bool
	}{
		{name: "docker, gate off", ctx: bg, rtType: "docker", rt: &scionrt.DockerRuntime{}},
		{name: "docker-sandbox type, gate off", ctx: bg, rtType: "docker-sandbox", refused: true},
		{name: "docker-sandbox runtime, gate off", ctx: bg, rtType: "", rt: sandbox, refused: true},
		{name: "docker-sandbox, other experiment only", ctx: api.ContextWithHubAgentDefaults(bg, &api.HubAgentDefaults{Experiments: []string{experiments.BrokerLayoutRepair}}),
			rtType: "docker-sandbox", refused: true},
		{name: "docker-sandbox start, gate in ctx", ctx: gateCtx, rtType: "docker-sandbox", rt: sandbox},
		{name: "docker-sandbox create, gate in config", ctx: bg, in: startContextInputs{Config: &CreateAgentConfig{HubAgentDefaults: gate}}, rtType: "docker-sandbox", rt: sandbox},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Name = "a"
			sce := dockerSandboxExperimentRefusal(tc.ctx, tc.in, tc.rtType, tc.rt)
			if !tc.refused {
				if sce != nil {
					t.Fatalf("refused: %v", sce)
				}
				return
			}
			if sce == nil || sce.Status != http.StatusPreconditionFailed || sce.Code != "experiment_disabled" {
				t.Fatalf("refusal = %+v, want 412 experiment_disabled", sce)
			}
			if sce.Details["experiment"] != experiments.DockerSandboxRuntime {
				t.Errorf("details = %v", sce.Details)
			}
		})
	}
}

func TestDockerSandboxHubEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"http://localhost:8080":                "http://host.docker.internal:8080",
		"http://127.0.0.1:9810/api":            "http://host.docker.internal:9810/api",
		"http://[::1]:8080":                    "http://host.docker.internal:8080",
		"http://host.containers.internal:8080": "http://host.docker.internal:8080",
		"http://host.docker.internal:8080":     "http://host.docker.internal:8080",
		"https://hub.example.com":              "https://hub.example.com",
		"":                                     "",
	} {
		if got := dockerSandboxHubEndpoint(in); got != want {
			t.Errorf("dockerSandboxHubEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveEffectiveHubEndpoint_DockerSandboxUsesTheHostAlias(t *testing.T) {
	got, _, err := resolveEffectiveHubEndpoint(context.Background(), hubEndpointInputs{
		Op:                   opCreate,
		BrokerHubEndpoint:    "http://localhost:8080",
		ContainerHubEndpoint: "http://host.containers.internal:8080",
		RuntimeName:          "docker-sandbox",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://host.docker.internal:8080" {
		t.Errorf("endpoint = %q, want the sandbox host alias", got)
	}
}

// A stopped sandbox is never exec'd: sbx exec would start it again.
func TestTmuxHasSession_StoppedSandboxIsNotExecd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the sbx CLI")
	}
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	log := filepath.Join(bin, "calls")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\n" +
		"case \"$*\" in *'ls --json') echo '[{\"name\":\"sb1\",\"status\":\"stopped\"}]' ;; esac\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "sbx"), []byte(script), 0o755))
	dir := filepath.Join(home, ".scion", "runtime-state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker-sandbox.json"), []byte(`{"sb1":{"labels":{}}}`), 0o600))

	got := tmuxHasSession(context.Background(), "docker-sandbox", "sb1", "", "scion", nil, nil)
	assert.Equal(t, probeAbsent, got)
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.NotContains(t, string(calls), "exec")
}
