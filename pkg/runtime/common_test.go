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

package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
)

func TestResolveContainerID(t *testing.T) {
	agents := []api.AgentInfo{
		{
			ContainerID: "abc123def456789",
			Name:        "my-agent",
		},
		{
			ContainerID: "def456abc789012",
			Name:        "myproject--other-agent",
		},
		{
			ContainerID: "fed987cba654321",
			Name:        "/slash-agent", // Docker sometimes returns names with leading /
		},
	}

	tests := []struct {
		name string
		id   string
		want string
	}{
		{
			name: "exact container ID",
			id:   "abc123def456789",
			want: "abc123def456789",
		},
		{
			name: "exact name match",
			id:   "my-agent",
			want: "abc123def456789",
		},
		{
			name: "agent name has leading slash, input does not",
			id:   "slash-agent",
			want: "fed987cba654321",
		},
		{
			name: "short container ID prefix (12 chars)",
			id:   "abc123def456",
			want: "abc123def456789",
		},
		{
			name: "project-prefixed container name",
			id:   "myproject--other-agent",
			want: "def456abc789012",
		},
		{
			name: "slug not matching container name (broker scenario)",
			id:   "other-agent",
			want: "other-agent", // no match — fallback to raw id
		},
		{
			name: "no match returns raw id",
			id:   "nonexistent",
			want: "nonexistent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveContainerID(agents, tt.id)
			if err != nil {
				t.Fatalf("resolveContainerID(%q) unexpected error: %v", tt.id, err)
			}
			if got != tt.want {
				t.Errorf("resolveContainerID(%q) = %q, want %q", tt.id, got, tt.want)
			}
		})
	}
}

func TestResolveContainerID_SlugMatchesAgentName(t *testing.T) {
	// Simulates the actual bug: container is named "project--foo" but the
	// scion.name label (populated into AgentInfo.Name) is "foo".  The broker
	// passes the slug "foo" to Exec; the runtime must resolve it.
	agents := []api.AgentInfo{
		{
			ContainerID: "a1b2c3d4e5f60000",
			Name:        "foo", // scion.name label (slugified)
		},
	}

	got, err := resolveContainerID(agents, "foo")
	if err != nil {
		t.Fatalf("resolveContainerID(\"foo\") unexpected error: %v", err)
	}
	if got != "a1b2c3d4e5f60000" {
		t.Errorf("resolveContainerID(\"foo\") = %q, want %q", got, "a1b2c3d4e5f60000")
	}
}

func TestFindContainerAgent_SharedPrefix(t *testing.T) {
	// Two containers sharing a >=12-char prefix (common with Apple Container
	// IDs such as "<project>--<agent>", and possible with hex container IDs).
	longerFirst := []api.AgentInfo{
		{ContainerID: "myproject--agent-10", Name: "agent-10"},
		{ContainerID: "myproject--agent-1", Name: "agent-1"},
		{ContainerID: "unique1234567890", Name: "unique"},
	}
	shorterFirst := []api.AgentInfo{
		{ContainerID: "myproject--agent-1", Name: "agent-1"},
		{ContainerID: "myproject--agent-10", Name: "agent-10"},
		{ContainerID: "unique1234567890", Name: "unique"},
	}

	t.Run("exact shorter ID wins when longer appears first", func(t *testing.T) {
		got, err := findContainerAgent(longerFirst, "myproject--agent-1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got == nil || got.ContainerID != "myproject--agent-1" {
			t.Errorf("got %+v, want myproject--agent-1", got)
		}
	})

	t.Run("exact longer ID wins when shorter appears first", func(t *testing.T) {
		got, err := findContainerAgent(shorterFirst, "myproject--agent-10")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got == nil || got.ContainerID != "myproject--agent-10" {
			t.Errorf("got %+v, want myproject--agent-10", got)
		}
	})

	t.Run("unique forward prefix resolves", func(t *testing.T) {
		got, err := findContainerAgent(longerFirst, "unique123456")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got == nil || got.ContainerID != "unique1234567890" {
			t.Errorf("got %+v, want unique1234567890", got)
		}
	})

	t.Run("ambiguous prefix returns ErrAmbiguousContainerID", func(t *testing.T) {
		got, err := findContainerAgent(longerFirst, "myproject--agent-")
		if !errors.Is(err, ErrAmbiguousContainerID) {
			t.Fatalf("err = %v, want ErrAmbiguousContainerID", err)
		}
		if got != nil {
			t.Errorf("got %+v, want nil", got)
		}
		resolved, resErr := resolveContainerID(longerFirst, "myproject--agent-")
		if !errors.Is(resErr, ErrAmbiguousContainerID) || resolved != "" {
			t.Errorf("resolveContainerID = (%q, %v), want (\"\", ErrAmbiguousContainerID)", resolved, resErr)
		}
	})

	t.Run("reverse prefix is not accepted", func(t *testing.T) {
		got, err := findContainerAgent(longerFirst, "myproject--agent-100")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			t.Errorf("reverse prefix matched %+v, want nil", got)
		}
		// resolveContainerID falls back to raw id when unmatched.
		resolved, resErr := resolveContainerID(longerFirst, "myproject--agent-100")
		if resErr != nil || resolved != "myproject--agent-100" {
			t.Errorf("resolveContainerID = (%q, %v), want (\"myproject--agent-100\", nil)", resolved, resErr)
		}
	})

	t.Run("prefix shorter than 12 chars is not accepted", func(t *testing.T) {
		got, err := findContainerAgent(longerFirst, "unique12345")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			t.Errorf("short prefix matched %+v, want nil", got)
		}
	})

	t.Run("exact ID beats exact name match", func(t *testing.T) {
		// Container A's Name equals Container B's full ContainerID and appears
		// first; querying that ID must select Container B by exact ID.
		agents := []api.AgentInfo{
			{ContainerID: "aaaa111122223333", Name: "bbbb444455556666"},
			{ContainerID: "bbbb444455556666", Name: "other-agent"},
		}
		got, err := findContainerAgent(agents, "bbbb444455556666")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got == nil || got.ContainerID != "bbbb444455556666" {
			t.Errorf("got %+v, want bbbb444455556666", got)
		}
	})

	t.Run("exact name beats prefix ID match", func(t *testing.T) {
		agents := []api.AgentInfo{
			{ContainerID: "my-long-agent-name-extra", Name: "other"},
			{ContainerID: "ffff000011112222", Name: "my-long-agent-name"},
		}
		got, err := findContainerAgent(agents, "my-long-agent-name")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got == nil || got.ContainerID != "ffff000011112222" {
			t.Errorf("got %+v, want ffff000011112222", got)
		}
	})

	t.Run("empty id returns nil without error", func(t *testing.T) {
		got, err := findContainerAgent(longerFirst, "")
		if err != nil || got != nil {
			t.Errorf("got (%+v, %v), want (nil, nil)", got, err)
		}
	})
}

func TestAppendContainerResourceArgs(t *testing.T) {
	tests := []struct {
		name      string
		resources *api.ResourceSpec
		want      []string
		wantError string
	}{
		{
			name: "nil resources",
			want: []string{"run", "-t"},
		},
		{
			name: "all supported resources",
			resources: &api.ResourceSpec{
				Limits:   api.ResourceList{Memory: "1Gi", CPU: "1500m"},
				Requests: api.ResourceList{Memory: "512Mi", CPU: "250m"},
			},
			want: []string{"run", "-t", "--memory", "1g", "--memory-reservation", "512m", "--cpus", "1.5"},
		},
		{
			// The built-in default spec (limits.cpu only) must produce only
			// --cpus: the Kubernetes request defaults never reach Docker/Podman.
			name:      "builtin default cpu limit only",
			resources: &api.ResourceSpec{Limits: api.ResourceList{CPU: "2"}},
			want:      []string{"run", "-t", "--cpus", "2"},
		},
		{
			name:      "disk only is not mapped",
			resources: &api.ResourceSpec{Disk: "20Gi"},
			want:      []string{"run", "-t"},
		},
		{
			name:      "invalid memory limit",
			resources: &api.ResourceSpec{Limits: api.ResourceList{Memory: "bad"}},
			wantError: `invalid memory limit "bad"`,
		},
		{
			name:      "invalid memory request",
			resources: &api.ResourceSpec{Requests: api.ResourceList{Memory: "bad"}},
			wantError: `invalid memory request "bad"`,
		},
		{
			name:      "overflowing memory limit",
			resources: &api.ResourceSpec{Limits: api.ResourceList{Memory: "8192Pi"}},
			wantError: `invalid memory limit "8192Pi"`,
		},
		{
			name:      "non-finite memory request",
			resources: &api.ResourceSpec{Requests: api.ResourceList{Memory: "NaNGi"}},
			wantError: `invalid memory request "NaNGi"`,
		},
		{
			name:      "invalid cpu limit",
			resources: &api.ResourceSpec{Limits: api.ResourceList{CPU: "bad"}},
			wantError: `invalid cpu limit "bad"`,
		},
		{
			name:      "NaN cpu limit",
			resources: &api.ResourceSpec{Limits: api.ResourceList{CPU: "NaN"}},
			wantError: `invalid cpu limit "NaN"`,
		},
		{
			name:      "infinite millicore cpu limit",
			resources: &api.ResourceSpec{Limits: api.ResourceList{CPU: "+Infm"}},
			wantError: `invalid cpu limit "+Infm"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := appendContainerResourceArgs([]string{"run", "-t"}, test.resources)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("appendContainerResourceArgs() error = %v, want %q; args = %v", err, test.wantError, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("appendContainerResourceArgs() error = %v", err)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("appendContainerResourceArgs() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestBuildCommonRunArgs(t *testing.T) {
	tmpHome := t.TempDir()
	tmpWorkspace := t.TempDir()

	// Set up test environment variable for volume expansion test
	t.Setenv("TEST_SCION_VOL_PATH", "/test/go")

	// Setup some dummy auth files
	tmpDir := t.TempDir()
	oauthFile := filepath.Join(tmpDir, "oauth.json")
	_ = os.WriteFile(oauthFile, []byte("{}"), 0644)
	adcFile := filepath.Join(tmpDir, "adc.json")
	_ = os.WriteFile(adcFile, []byte("{}"), 0644)

	// A real, existing repo root for the RepoRoot-resolution cases below:
	// buildCommonRunArgs resolves RepoRoot through filepath.EvalSymlinks, so
	// the path must actually exist.
	repoRoot := t.TempDir()
	repoWorktreeWorkspace := filepath.Join(repoRoot, ".scion", "agents", "test-agent", "workspace")
	if err := os.MkdirAll(repoWorktreeWorkspace, 0755); err != nil {
		t.Fatal(err)
	}
	setupWorktreeAdmin(t, repoRoot, "test-agent", repoWorktreeWorkspace)

	tests := []struct {
		name    string
		config  RunConfig
		wantIn  []string
		wantOut []string
	}{
		{
			name: "basic config",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Task:         "hello",
			},
			wantIn: []string{"run", "-d", "-i", "--name", "test-agent", "scion-agent:latest", "sh", "-c", `tmux "$@" new-session -d -s scion -n agent`},
		},
		{
			name: "workspace and home",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				HomeDir:      tmpHome,
				Workspace:    tmpWorkspace,
				Task:         "hello",
			},
			wantIn: []string{
				"-v", fmt.Sprintf("%s:/home/scion", tmpHome),
				"-v", fmt.Sprintf("%s:/workspace", tmpWorkspace),
				"--workdir", "/workspace",
			},
		},
		{
			name: "gemini api key",
			config: RunConfig{
				Harness: &harness.Generic{},
				Name:    "test-agent",
				ResolvedAuth: &api.ResolvedAuth{
					Method: "api-key",
					EnvVars: map[string]string{
						"GEMINI_API_KEY":           "sk-123",
						"GEMINI_DEFAULT_AUTH_TYPE": "gemini-api-key",
					},
				},
				Image: "scion-agent:latest",
			},
			wantIn:  []string{"-e", "GEMINI_API_KEY=sk-123", "-e", "GEMINI_DEFAULT_AUTH_TYPE=gemini-api-key"},
			wantOut: []string{"--prompt-interactive"},
		},
		{
			name: "labels",
			config: RunConfig{
				Harness: &harness.Generic{},
				Name:    "test-agent",
				Labels: map[string]string{
					"foo": "bar",
				},
				Image: "scion-agent:latest",
				Task:  "hello",
			},
			wantIn: []string{
				"--label", "foo=bar",
				`tmux "$@" new-session -d -s scion -n agent`,
			},
		},
		{
			name: "oauth propagation with home",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				HomeDir:      tmpHome,
				ResolvedAuth: &api.ResolvedAuth{
					Method: "oauth-personal",
					EnvVars: map[string]string{
						"GEMINI_DEFAULT_AUTH_TYPE": "oauth-personal",
					},
					Files: []api.FileMapping{
						{SourcePath: oauthFile, ContainerPath: "~/.gemini/oauth_creds.json"},
					},
				},
				Image: "scion-agent:latest",
			},
			wantIn: []string{"-e", "GEMINI_DEFAULT_AUTH_TYPE=oauth-personal"},
		},
		{
			name: "adc propagation without home",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				ResolvedAuth: &api.ResolvedAuth{
					Method: "compute-default-credentials",
					EnvVars: map[string]string{
						"GEMINI_DEFAULT_AUTH_TYPE": "compute-default-credentials",
					},
					Files: []api.FileMapping{
						{SourcePath: adcFile, ContainerPath: "~/.config/gcp/application_default_credentials.json"},
					},
				},
				Image: "scion-agent:latest",
			},
			wantIn: []string{
				"-v", fmt.Sprintf("%s:/home/scion/.config/gcp/application_default_credentials.json:ro", adcFile),
				"-e", "GEMINI_DEFAULT_AUTH_TYPE=compute-default-credentials",
			},
		},
		{
			name: "other auth and model",
			config: RunConfig{
				Harness: &harness.Generic{},
				Name:    "test-agent",
				ResolvedAuth: &api.ResolvedAuth{
					Method: "api-key",
					EnvVars: map[string]string{
						"GOOGLE_API_KEY":           "google-123",
						"GOOGLE_CLOUD_PROJECT":     "my-project",
						"GEMINI_DEFAULT_AUTH_TYPE": "gemini-api-key",
					},
				},
				Env:   []string{"GEMINI_MODEL=gemini-1.5-pro"},
				Image: "scion-agent:latest",
			},
			wantIn: []string{
				"-e GOOGLE_API_KEY=google-123",
				"-e GOOGLE_CLOUD_PROJECT=my-project",
				"-e GEMINI_MODEL=gemini-1.5-pro",
			},
		},
		{
			name: "resume and env",
			config: RunConfig{
				Harness: &harness.Generic{},
				Name:    "test-agent",
				Image:   "scion-agent:latest",
				Env:     []string{"FOO=BAR"},
				Task:    "hello",
				Resume:  true,
			},
			wantIn: []string{
				"-e FOO=BAR",
				`tmux "$@" new-session -d -s scion -n agent sh -c `,
				`'\''hello'\''`,
				"; scion_hrc=$?; (umask 077; tmux capture-pane -p -J -S -40 -t \"$TMUX_PANE\" > /tmp/scion-harness-tail) 2>/dev/null; echo $scion_hrc > /tmp/scion-harness-exit-code",
			},
		},
		{
			name: "resume with tmux",
			config: RunConfig{
				Harness: &harness.Generic{},
				Name:    "test-agent",
				Image:   "scion-agent:latest",
				Task:    "hello",
				Resume:  true,
			},
			wantIn: []string{
				`tmux "$@" new-session -d -s scion -n agent sh -c `,
				`'\''hello'\''`,
				"; scion_hrc=$?; (umask 077; tmux capture-pane -p -J -S -40 -t \"$TMUX_PANE\" > /tmp/scion-harness-tail) 2>/dev/null; echo $scion_hrc > /tmp/scion-harness-exit-code",
			},
		},
		{
			name: "template label",
			config: RunConfig{
				Harness:  &harness.Generic{},
				Name:     "test-agent",
				Image:    "scion-agent:latest",
				Template: "my-template",
			},
			wantIn: []string{
				"--label scion.template=my-template",
			},
		},
		{
			name: "oauth without home",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				ResolvedAuth: &api.ResolvedAuth{
					Method: "oauth-personal",
					EnvVars: map[string]string{
						"GEMINI_DEFAULT_AUTH_TYPE": "oauth-personal",
					},
					Files: []api.FileMapping{
						{SourcePath: oauthFile, ContainerPath: "~/.gemini/oauth_creds.json"},
					},
				},
				Image: "scion-agent:latest",
			},
			wantIn: []string{
				"-v " + oauthFile + ":/home/scion/.gemini/oauth_creds.json:ro",
				"-e GEMINI_DEFAULT_AUTH_TYPE=oauth-personal",
			},
		},
		{
			name: "git relative workspace",
			config: RunConfig{
				Harness:                &harness.Generic{},
				Name:                   "test-agent",
				UnixUsername:           "scion",
				RuntimeName:            "docker",
				RepoRoot:               repoRoot,
				Workspace:              repoWorktreeWorkspace,
				Image:                  "scion-agent:latest",
				PrivateGitConfigSource: seedTestPrivateGitConfig(t),
			},
			wantIn: []string{
				"-v " + filepath.Join(repoRoot, ".git") + ":/repo-root/.git",
				"-v " + repoWorktreeWorkspace + ":/repo-root/.scion/agents/test-agent/workspace",
				"--workdir /repo-root/.scion/agents/test-agent/workspace",
			},
		},
		{
			// Note: repoRoot/.git already exists (from setupWorktreeAdmin in the
			// fixture), so this shared workspace is git-backed and gets the shared-plain
			// narrowing + private config. The key assertion is still that /repo-root is
			// never mounted.
			name: "shared workspace (workspace equals repo root)",
			config: RunConfig{
				Harness:                &harness.Generic{},
				Name:                   "test-agent",
				UnixUsername:           "scion",
				RuntimeName:            "docker",
				RepoRoot:               repoRoot,
				Workspace:              repoRoot,
				Image:                  "scion-agent:latest",
				PrivateGitConfigSource: seedTestPrivateGitConfig(t),
			},
			wantIn: []string{
				"-v " + repoRoot + ":/workspace",
				"--workdir /workspace",
			},
			wantOut: []string{
				":/repo-root",
			},
		},
		{
			name: "generic volumes",
			config: RunConfig{
				Harness: &harness.Generic{},
				Volumes: []api.VolumeMount{
					{Source: "/host/path", Target: "/container/path", ReadOnly: true},
					{Source: "/host/data", Target: "/container/data", ReadOnly: false},
				},
				Image: "scion-agent:latest",
			},
			wantIn: []string{
				"-v /host/path:/container/path:ro",
				"-v /host/data:/container/data",
			},
		},
		{
			name: "volume expansion",
			config: RunConfig{
				Harness:      &harness.Generic{},
				UnixUsername: "scion",
				Volumes: []api.VolumeMount{
					{Source: "~/.config/gcloud", Target: "~/.config/gcloud", ReadOnly: true},
				},
				Image: "scion-agent:latest",
			},
			wantIn: []string{
				fmt.Sprintf("-v %s/.config/gcloud:/home/scion/.config/gcloud:ro", func() string {
					h, _ := os.UserHomeDir()
					return h
				}()),
			},
		},
		{
			name: "volume env var expansion",
			config: RunConfig{
				Harness:      &harness.Generic{},
				UnixUsername: "scion",
				Volumes: []api.VolumeMount{
					{Source: "${TEST_SCION_VOL_PATH}/pkg", Target: "/container/go/pkg", ReadOnly: false},
				},
				Image: "scion-agent:latest",
			},
			wantIn: []string{
				"-v /test/go/pkg:/container/go/pkg",
			},
		},
		{
			name: "attach without task",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Task:         "",
			},
			wantIn:  []string{`tmux "$@" new-session -d -s scion -n agent`},
			wantOut: []string{"--prompt-interactive"},
		},
		{
			name: "workspace from volumes",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Volumes: []api.VolumeMount{
					{Source: "/host/project", Target: "/workspace", ReadOnly: false},
				},
			},
			wantIn: []string{
				"-v /host/project:/workspace",
				"--workdir /workspace",
			},
		},
		{
			name: "workspace precedence over volumes",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Workspace:    "/dedicated/workspace",
				Volumes: []api.VolumeMount{
					{Source: "/host/project", Target: "/workspace", ReadOnly: false},
				},
			},
			wantIn: []string{
				"-v /dedicated/workspace:/workspace",
				"--workdir /workspace",
			},
			wantOut: []string{
				"-v /host/project:/workspace",
			},
		},
		{
			name: "host uid and gid",
			config: RunConfig{
				Harness: &harness.Generic{},
				Image:   "scion-agent:latest",
			},
			wantIn: []string{
				"-e SCION_HOST_UID=",
				"-e SCION_HOST_GID=",
			},
		},
		{
			name: "git clone mode skips workspace mount",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				GitClone: &api.GitCloneConfig{
					URL:    "https://github.com/example/repo.git",
					Branch: "main",
					Depth:  intPtr(1),
				},
			},
			wantIn: []string{
				"--workdir /workspace",
			},
			wantOut: []string{
				":/workspace",
			},
		},
		{
			name: "telemetry enabled with generic harness has no telemetry env",
			config: RunConfig{
				Harness:          &harness.Generic{},
				Name:             "test-agent",
				UnixUsername:     "scion",
				Image:            "scion-agent:latest",
				TelemetryEnabled: true,
			},
			wantOut: []string{
				"GEMINI_TELEMETRY_ENABLED",
				"GEMINI_TELEMETRY_TARGET",
				"GEMINI_TELEMETRY_OTLP_ENDPOINT",
			},
		},
		{
			name: "telemetry disabled omits harness telemetry env",
			config: RunConfig{
				Harness:          &harness.Generic{},
				Name:             "test-agent",
				UnixUsername:     "scion",
				Image:            "scion-agent:latest",
				TelemetryEnabled: false,
			},
			wantOut: []string{
				"GEMINI_TELEMETRY_ENABLED",
				"GEMINI_TELEMETRY_TARGET",
				"GEMINI_TELEMETRY_OTLP_ENDPOINT",
			},
		},
		{
			name: "git clone mode with home dir still mounts home",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				HomeDir:      tmpHome,
				GitClone: &api.GitCloneConfig{
					URL:    "https://github.com/example/repo.git",
					Branch: "dev",
				},
			},
			wantIn: []string{
				"--workdir /workspace",
				fmt.Sprintf("-v %s:/home/scion", tmpHome),
			},
			wantOut: []string{
				":/workspace:",
			},
		},
		{
			name: "gcs volume triggers fuse mount path",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Task:         "hello",
				Volumes: []api.VolumeMount{
					{Type: "gcs", Bucket: "my-bucket", Target: "/data"},
				},
			},
			wantIn: []string{
				"--cap-add SYS_ADMIN",
				"--device /dev/fuse",
				"-e SCION_START_CMD=/home/scion/.scion/start-cmd",
				`exec sh "$SCION_START_CMD"`,
				"gcsfuse",
			},
		},
		{
			name: "gcs volume with prefix and mode",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Task:         "do stuff",
				Volumes: []api.VolumeMount{
					{Type: "gcs", Bucket: "b", Prefix: "subdir", Mode: "ro", Target: "/mnt"},
				},
			},
			wantIn: []string{
				"--only-dir",
				"-o",
				"--implicit-dirs",
				"-e SCION_START_CMD=",
			},
		},
		{
			name: "project identity",
			config: RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Task:         "hello",
				Project:      "p",
				ProjectID:    "pid",
			},
			wantIn: []string{
				"-e SCION_PROJECT=p",
				"-e SCION_PROJECT_ID=pid",
			},
			wantOut: []string{
				"SCION_GROVE=",
				"SCION_GROVE_ID=",
			},
		},
	}

	for _, tt := range tests {

		t.Run(tt.name, func(t *testing.T) {

			args, err := buildCommonRunArgs(tt.config)

			if err != nil {

				t.Fatalf("buildCommonRunArgs failed: %v", err)

			}

			argStr := strings.Join(args, " ")

			for _, want := range tt.wantIn {

				if !strings.Contains(argStr, want) {

					t.Errorf("expected arg %q not found in %v", want, args)

				}

			}

			for _, notWant := range tt.wantOut {

				if strings.Contains(argStr, notWant) {

					t.Errorf("unexpected arg %q found in %v", notWant, args)

				}

			}

		})

	}

}

// TestBuildCommonRunArgs_HubNativeWorktreeWorkspace covers the hub-native
// worktree-per-agent shared-base layout end to end through buildCommonRunArgs:
// RepoRoot is the project's own ~/.scion/projects/<slug> directory (the
// shared git checkout itself, not a "workspace" subdirectory of it), and
// Workspace is a direct child of its "worktrees" subdirectory. Both must be
// accepted by the workspace-source validation this function runs before any
// mount is built, restoring the shape's pre-existing support.
func TestBuildCommonRunArgs_HubNativeWorktreeWorkspace(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	repoRoot := filepath.Join(tmpHome, ".scion", "projects", "my-project")
	workspace := filepath.Join(repoRoot, "worktrees", "agent-1")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	setupWorktreeAdmin(t, repoRoot, "agent-1", workspace)

	_, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	})
	if err != nil {
		t.Fatalf("expected the hub-native worktree-per-agent workspace to be accepted, got: %v", err)
	}
}

func TestRunSimpleCommand(t *testing.T) {

	out, err := runSimpleCommand(context.Background(), "echo", "hello")

	if err != nil {

		t.Fatalf("runSimpleCommand failed: %v", err)

	}

	if out != "hello" {

		t.Errorf("expected \"hello\", got %q", out)

	}

	_, err = runSimpleCommand(context.Background(), "false")

	if err == nil {

		t.Error("expected error from running 'false', got nil")

	}

}

func TestVolumeDeduplication(t *testing.T) {

	// Setup

	config := RunConfig{

		Harness: &harness.Generic{},

		Name: "test-agent",

		UnixUsername: "scion",

		Image: "scion-agent:latest",

		// Simulate duplicate volumes

		Volumes: []api.VolumeMount{

			{Source: "/host/path1", Target: "/container/target", ReadOnly: true},

			{Source: "/host/path2", Target: "/container/target", ReadOnly: false}, // Should override

			{Source: "/host/path3", Target: "/container/other", ReadOnly: false},
		},
	}

	args, err := buildCommonRunArgs(config)

	if err != nil {

		t.Fatalf("buildCommonRunArgs failed: %v", err)

	}

	argStr := strings.Join(args, " ")

	// Check that /container/target appears only once (ideally)

	count := strings.Count(argStr, ":/container/target")

	if count != 1 {

		t.Errorf("expected 1 mount for /container/target, got %d. Args: %v", count, args)

	}

	// Check that the last one won

	if !strings.Contains(argStr, "/host/path2:/container/target") {

		t.Errorf("expected /host/path2:/container/target to be present, got: %s", argStr)

	}

	if strings.Contains(argStr, "/host/path1:/container/target") {

		t.Errorf("expected /host/path1:/container/target to be ABSENT, got: %s", argStr)

	}

}

func TestDevBinariesMount(t *testing.T) {
	// When SCION_DEV_BINARIES is set to a valid directory, it should
	// be bind-mounted to /opt/scion/bin in the container.
	tmpDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmpDir, "sciontool"), []byte("fake"), 0755)

	t.Setenv("SCION_DEV_BINARIES", tmpDir)

	args, err := buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	argStr := strings.Join(args, " ")
	expected := fmt.Sprintf("-v %s:/opt/scion/bin:ro", tmpDir)
	if !strings.Contains(argStr, expected) {
		t.Errorf("expected dev binaries mount %q in args, got: %s", expected, argStr)
	}
}

func TestDevBinariesMountNotSetOrInvalid(t *testing.T) {
	// When SCION_DEV_BINARIES is not set, no mount should appear.
	t.Setenv("SCION_DEV_BINARIES", "")

	args, err := buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	argStr := strings.Join(args, " ")
	if strings.Contains(argStr, "/opt/scion/bin") {
		t.Errorf("expected no dev binaries mount when env is empty, got: %s", argStr)
	}

	// When set to a non-existent path, no mount should appear.
	t.Setenv("SCION_DEV_BINARIES", "/nonexistent/path")

	args, err = buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	argStr = strings.Join(args, " ")
	if strings.Contains(argStr, "/opt/scion/bin") {
		t.Errorf("expected no dev binaries mount for missing path, got: %s", argStr)
	}

	// When set to a file (not a directory), no mount should appear.
	tmpFile := filepath.Join(t.TempDir(), "not-a-dir")
	_ = os.WriteFile(tmpFile, []byte("x"), 0644)
	t.Setenv("SCION_DEV_BINARIES", tmpFile)

	args, err = buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	argStr = strings.Join(args, " ")
	if strings.Contains(argStr, "/opt/scion/bin") {
		t.Errorf("expected no dev binaries mount for file path, got: %s", argStr)
	}
}

func TestGcloudMountPreCreatesDirectory(t *testing.T) {
	// The gcloud auto-mount in buildCommonRunArgs should pre-create the
	// mount-point directory inside the agent home so Docker does not create
	// it as root (which makes the agent dir undeletable by non-root users).
	home, _ := os.UserHomeDir()
	gcloudDir := filepath.Join(home, ".config", "gcloud")
	if _, err := os.Stat(gcloudDir); err != nil {
		t.Skip("host does not have ~/.config/gcloud; skipping")
	}

	agentHome := t.TempDir()

	args, err := buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		HomeDir:      agentHome,
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	mountPoint := filepath.Join(agentHome, ".config", "gcloud")
	info, err := os.Stat(mountPoint)
	if err != nil {
		t.Fatalf("expected %s to exist after buildCommonRunArgs, got: %v", mountPoint, err)
	}
	if !info.IsDir() {
		t.Fatalf("expected %s to be a directory", mountPoint)
	}

	// Verify the gcloud mount is present in the args
	argStr := strings.Join(args, " ")
	if !strings.Contains(argStr, ".config/gcloud") {
		t.Errorf("expected gcloud mount in args, got: %s", argStr)
	}
}

func TestWriteRuntimeDebugFile(t *testing.T) {
	t.Run("writes redacted file when debug is true", func(t *testing.T) {
		agentDir := t.TempDir()
		homeDir := filepath.Join(agentDir, "home")
		_ = os.MkdirAll(homeDir, 0755)

		config := RunConfig{
			Debug:   true,
			HomeDir: homeDir,
		}

		args := []string{
			"run", "-t", "--name", "my-agent",
			"--env", "FOO=bar",
			"-v", "/host:/container",
			"my-image:latest",
			"tmux", "new-session", "-s", "scion",
		}
		WriteRuntimeDebugFile(config, "docker", args)

		debugPath := filepath.Join(agentDir, "runtime-exec-debug")
		content, err := os.ReadFile(debugPath)
		if err != nil {
			t.Fatalf("expected debug file to exist: %v", err)
		}

		text := string(content)

		// Should start with the command name.
		if !strings.HasPrefix(text, "docker") {
			t.Errorf("expected file to start with 'docker', got: %s", text)
		}

		// Should contain the arg count.
		if !strings.Contains(text, fmt.Sprintf("%d args", len(args))) {
			t.Errorf("expected file to mention arg count %d, got: %s", len(args), text)
		}

		// Must NOT contain actual argument values — they may carry secrets.
		if strings.Contains(text, "--name") {
			t.Errorf("file contains arg values that should be redacted: %s", text)
		}
		if strings.Contains(text, "my-image:latest") {
			t.Errorf("file contains arg values that should be redacted: %s", text)
		}
		if strings.Contains(text, "FOO=bar") {
			t.Errorf("file contains env value that should be redacted: %s", text)
		}
	})

	t.Run("no-op when debug is false", func(t *testing.T) {
		agentDir := t.TempDir()
		homeDir := filepath.Join(agentDir, "home")
		_ = os.MkdirAll(homeDir, 0755)

		config := RunConfig{
			Debug:   false,
			HomeDir: homeDir,
		}

		WriteRuntimeDebugFile(config, "docker", []string{"run", "test"})

		debugPath := filepath.Join(agentDir, "runtime-exec-debug")
		if _, err := os.Stat(debugPath); err == nil {
			t.Error("expected no debug file when debug is false")
		}
	})

	t.Run("no-op when HomeDir is empty", func(t *testing.T) {
		config := RunConfig{
			Debug:   true,
			HomeDir: "",
		}

		// Should not panic
		WriteRuntimeDebugFile(config, "docker", []string{"run", "test"})
	})
}

// TestRunSimpleCommand_NoSecretsInDebugLog is the mutation test for Site 1
// of #127/P5. It verifies that secret values carried in command arguments do
// NOT appear in debug log output.
//
// Mutation proof: reverting the fix in runSimpleCommand (logging the full
// cmdStr instead of command+argc) causes this test to fail, because the
// sentinel value then appears in the captured log output.
func TestRunSimpleCommand_NoSecretsInDebugLog(t *testing.T) {
	const sentinel = "FAKE-KEY-SENTINEL-not-a-real-credential"

	// runtimeLog() resolves slog.Default() at each call (#1339), so install a
	// debug-level handler that writes to a buffer.
	var buf bytes.Buffer
	setRuntimeLogHandler(t, slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// --- Success path ---
	// "echo" succeeds; its args include the sentinel via --env.
	buf.Reset()
	_, _ = runSimpleCommand(context.Background(), "echo", "--env", "SECRET_KEY="+sentinel)

	logOutput := buf.String()
	if strings.Contains(logOutput, sentinel) {
		t.Errorf("SECURITY: debug log (success path) contains secret sentinel %q\nLog: %s",
			sentinel, logOutput)
	}
	// The command name must still be logged — we redacted args, not everything.
	if !strings.Contains(logOutput, "echo") {
		t.Errorf("debug log should contain the command name 'echo'\nLog: %s", logOutput)
	}

	// --- Failure path ---
	// Use "false" so the command fails with no output (the sentinel can only
	// appear if it leaks from the argument list, not from command stdout).
	buf.Reset()
	_, err := runSimpleCommand(context.Background(), "false", "--env", "SECRET_KEY="+sentinel)
	if err == nil {
		t.Fatal("expected error from 'false', got nil")
	}

	logOutput = buf.String()
	if strings.Contains(logOutput, sentinel) {
		t.Errorf("SECURITY: debug log (failure path) contains secret sentinel %q\nLog: %s",
			sentinel, logOutput)
	}

	// The error message returned to callers must also not contain the sentinel,
	// because callers may log it at non-debug levels.
	if strings.Contains(err.Error(), sentinel) {
		t.Errorf("SECURITY: error message contains secret sentinel %q\nError: %s",
			sentinel, err.Error())
	}
}

// TestWriteRuntimeDebugFile_NoSecretsInFile is the mutation test for Site 2
// of #127/P5. It verifies that secret values carried in command arguments do
// NOT appear in the debug file written by WriteRuntimeDebugFile.
//
// Mutation proof: reverting the fix in WriteRuntimeDebugFile (writing the full
// args instead of the redacted summary) causes this test to fail, because the
// sentinel value then appears in the file contents.
func TestWriteRuntimeDebugFile_NoSecretsInFile(t *testing.T) {
	const sentinel = "FAKE-AUTH-SENTINEL-not-a-real-credential"

	agentDir := t.TempDir()
	homeDir := filepath.Join(agentDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatalf("failed to create home dir: %v", err)
	}

	config := RunConfig{
		Debug:   true,
		HomeDir: homeDir,
	}

	// Build an arg list that mimics a sandbox start command with secrets in
	// --env flags — the exact shape that leaks on this tier.
	args := []string{
		"run", "--detach", "--rootfs", "/",
		"--env", "SAFE_VAR=safe-value",
		"--env", "GEMINI_API_KEY=" + sentinel,
		"--env", "SCION_AUTH_TOKEN=" + sentinel,
		"--", "/usr/bin/sciontool", "init",
	}
	WriteRuntimeDebugFile(config, "/usr/local/gcp/bin/sandbox", args)

	debugPath := filepath.Join(agentDir, "runtime-exec-debug")
	content, err := os.ReadFile(debugPath)
	if err != nil {
		t.Fatalf("expected debug file to exist: %v", err)
	}

	text := string(content)

	// The sentinel must NOT appear in the file.
	if strings.Contains(text, sentinel) {
		t.Errorf("SECURITY: debug file contains secret sentinel %q\nFile contents:\n%s",
			sentinel, text)
	}

	// The command name must still appear — we redacted args, not the command.
	if !strings.Contains(text, "sandbox") {
		t.Errorf("debug file should contain the command name\nFile contents:\n%s", text)
	}

	// The arg count must appear for diagnostic value.
	if !strings.Contains(text, fmt.Sprintf("%d args", len(args))) {
		t.Errorf("debug file should mention arg count %d\nFile contents:\n%s",
			len(args), text)
	}

	// Env values must not appear even for "safe" values — we redact all args,
	// because classification is exactly what #127 showed we get wrong.
	if strings.Contains(text, "safe-value") {
		t.Errorf("debug file contains non-secret arg value — all args should be redacted\nFile contents:\n%s", text)
	}
}

func TestOutsideRepoRootFallbackRefusedWhenNotRegisteredWorktree(t *testing.T) {
	// A workspace outside the repo root that is not a registered
	// worktree of it is refused — the whole repo root is never mounted read-write
	// any more (which previously required a /repo-root/.scion tmpfs shadow).
	repoRoot := t.TempDir()
	_, err := buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		RuntimeName:  "docker",
		RepoRoot:     repoRoot,
		Workspace:    "/some/external/workspace", // outside repo root, unregistered
	})
	if err == nil {
		t.Fatal("expected buildCommonRunArgs to refuse an unregistered outside-repo-root workspace, got nil")
	}
	if !strings.Contains(err.Error(), "refusing to mount the whole repository") {
		t.Errorf("expected an outside-repo-root refusal error, got: %v", err)
	}
}

func TestScionDirNotShadowedWhenWorkspaceInsideRepo(t *testing.T) {
	// When the workspace is inside the repo root, .git and workspace are
	// mounted separately (no full repo mount), so no tmpfs shadow is needed.
	repoRoot := t.TempDir()
	workspace := filepath.Join(repoRoot, ".scion", "agents", "test", "workspace")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	setupWorktreeAdmin(t, repoRoot, "test", workspace)
	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	argStr := strings.Join(args, " ")

	// Should NOT have the full repo root mount
	if strings.Contains(argStr, "-v "+repoRoot+":/repo-root ") {
		t.Errorf("expected no full repo root mount, got: %s", argStr)
	}

	// Should NOT have the tmpfs shadow
	if strings.Contains(argStr, "tmpfs") {
		t.Errorf("expected no tmpfs shadow mount, got: %s", argStr)
	}
}

// setupHubManagedBaseRepo creates a fake shared base repo under
// <home>/.scion/projects/<slug> (the hub-native worktree-per-agent
// convention) with a .git admin dir (config, hooks/, info/) and an
// agent worktree directory, and points $HOME at home so
// isHubManagedWorktreeBase resolves it as hub-managed. Returns the repo
// root and the worktree path.
func setupHubManagedBaseRepo(t *testing.T, agentName string) (repoRoot, workspace string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)

	repoRoot = filepath.Join(home, config.GlobalDir, config.ProjectsDir, "myproject")
	gitDir := filepath.Join(repoRoot, ".git")
	for _, d := range []string{filepath.Join(gitDir, "hooks"), filepath.Join(gitDir, "info")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("failed to create %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n"), 0644); err != nil {
		t.Fatalf("failed to write .git/config: %v", err)
	}

	workspace = filepath.Join(repoRoot, "worktrees", agentName)
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatalf("failed to create workspace: %v", err)
	}
	// The broker-trusted worktree-admin resolver reads the common dir's
	// worktrees/<name>/gitdir back-link (not the agent-writable gitfile), so set
	// up a matching admin dir pointing back at this workspace's .git.
	setupWorktreeAdmin(t, repoRoot, agentName, workspace)
	return repoRoot, workspace
}

// setupWorktreeAdmin creates .git/worktrees/<adminName>/gitdir (pointing at
// <workspace>/.git) and the workspace's own .git gitfile, so util.TrustedWorktreeAdminName
// resolves <adminName> for <workspace>.
func setupWorktreeAdmin(t *testing.T, repoRoot, adminName, workspace string) {
	t.Helper()
	admin := filepath.Join(repoRoot, ".git", "worktrees", adminName)
	if err := os.MkdirAll(admin, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.Join(workspace, ".git")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".git"), []byte("gitdir: "+admin+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
}

// seedTestPrivateGitConfig writes a broker-owned, regular private-config file in
// a temp dir and returns its path, for use as RunConfig.PrivateGitConfigSource in
// worktree/shared-plain/fallback tests. Without it buildCommonRunArgs
// refuses those layouts on docker/podman.
func seedTestPrivateGitConfig(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "private-config")
	if err := os.WriteFile(p, []byte("[core]\n"), 0600); err != nil {
		t.Fatalf("seed private config: %v", err)
	}
	return p
}

func TestNarrowGitAdminMounts_HubNativeDocker(t *testing.T) {
	// Part A: for a hub-native worktree-per-agent base repo, Docker runs must
	// layer read-only mounts over the shared base's .git admin surface
	// (config, hooks/, info/) on top of the rw .git mount, so the container
	// can no longer write a hook/filter/config key the broker will later
	// honor host-side.
	repoRoot, workspace := setupHubManagedBaseRepo(t, "agent-1")

	priv := seedTestPrivateGitConfig(t)
	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: priv,
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")

	// The .git root is bound READ-ONLY (so hooks/info and every other root entry
	// are read-only by inheritance; no new root-level file can be created).
	wantRO := fmt.Sprintf("-v %s:/repo-root/.git:ro", filepath.Join(repoRoot, ".git"))
	if !strings.Contains(argStr, wantRO) {
		t.Errorf("expected read-only base .git mount %q, got: %s", wantRO, argStr)
	}

	// The writable overlays an in-container git needs.
	for _, sub := range []string{"objects", "refs", "logs"} {
		want := fmt.Sprintf("-v %s:/repo-root/.git/%s ", filepath.Join(repoRoot, ".git", sub), sub)
		if !strings.Contains(argStr, want) {
			t.Errorf("expected read-write overlay %q, got: %s", want, argStr)
		}
	}
	wantObjInfo := fmt.Sprintf("-v %s:/repo-root/.git/objects/info:ro", filepath.Join(repoRoot, ".git", "objects", "info"))
	if !strings.Contains(argStr, wantObjInfo) {
		t.Errorf("expected read-only objects/info mount %q, got: %s", wantObjInfo, argStr)
	}

	// .git/config is the per-agent private copy, bound READ-ONLY.
	wantPriv := fmt.Sprintf("-v %s:/repo-root/.git/config:ro", priv)
	if !strings.Contains(argStr, wantPriv) {
		t.Errorf("expected the private config bound read-only over .git/config %q, got: %s", wantPriv, argStr)
	}

	// The own worktree admin dir's config.worktree stays read-only.
	if !strings.Contains(argStr, ":/repo-root/.git/worktrees/agent-1/config.worktree:ro") {
		t.Errorf("expected the own worktree config.worktree bound read-only, got: %s", argStr)
	}
}

func TestWorktreeGitMounts_AppliesToLinkedProject(t *testing.T) {
	// The narrowing now applies to linked projects too (previously it
	// was hub-native-only). The container must not be able to write the linked
	// checkout's hooks/info, and its config is served from the private copy.
	home := t.TempDir()
	t.Setenv("HOME", home)

	repoRoot := t.TempDir() // an unrelated path outside ~/.scion/projects (linked)
	gitDir := filepath.Join(repoRoot, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "hooks"), 0755); err != nil {
		t.Fatalf("failed to create hooks dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n"), 0644); err != nil {
		t.Fatalf("failed to write .git/config: %v", err)
	}
	workspace := filepath.Join(repoRoot, "worktrees", "agent-1")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatalf("failed to create workspace: %v", err)
	}
	setupWorktreeAdmin(t, repoRoot, "agent-1", workspace)

	priv := seedTestPrivateGitConfig(t)
	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: priv,
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")

	// The linked checkout's .git root is read-only (hooks/info read-only by
	// inheritance); the config is served from the private copy.
	if want := fmt.Sprintf("-v %s:/repo-root/.git:ro", gitDir); !strings.Contains(argStr, want) {
		t.Errorf("linked project must get a read-only .git root %q, got: %s", want, argStr)
	}
	if want := fmt.Sprintf("-v %s:/repo-root/.git/config:ro", priv); !strings.Contains(argStr, want) {
		t.Errorf("expected private config bound read-only %q, got: %s", want, argStr)
	}
}

func TestWorktreeGitMounts_AppliesToPodman(t *testing.T) {
	// Podman gets the same read-only-root layout as docker (read-only .git root +
	// private config over .git/config; the rw objects/refs/logs overlays are
	// asserted in TestReadOnlyGitRoot_WorktreeLayout_BoundedRwOverlays).
	repoRoot, workspace := setupHubManagedBaseRepo(t, "agent-1")
	priv := seedTestPrivateGitConfig(t)
	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "podman",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: priv,
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")
	if want := fmt.Sprintf("-v %s:/repo-root/.git:ro", filepath.Join(repoRoot, ".git")); !strings.Contains(argStr, want) {
		t.Errorf("podman must get a read-only .git root %q, got: %s", want, argStr)
	}
	if want := fmt.Sprintf("-v %s:/repo-root/.git/config:ro", priv); !strings.Contains(argStr, want) {
		t.Errorf("podman must get the private config bound read-only %q, got: %s", want, argStr)
	}
}

func TestAppleWorktreeGitMounts_ReadOnlyGitWithRwOverlays(t *testing.T) {
	// On the Apple runtime (which cannot bind single files) the
	// whole .git is bound read-only and the read-write overlays (objects, refs, logs,
	// lfs, the agent's own worktree admin dir, and rr-cache only when it already
	// exists) are layered on top; .git/config is read-only by
	// inheritance, so there is no private-config bind (and none is required).
	repoRoot, workspace := setupHubManagedBaseRepo(t, "agent-1")
	gitDir := filepath.Join(repoRoot, ".git")
	args, err := buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		RuntimeName:  appleContainerRuntimeName,
		RepoRoot:     repoRoot,
		Workspace:    workspace,
		// No PrivateGitConfigSource: Apple does not use one.
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")

	if want := fmt.Sprintf("-v %s:/repo-root/.git:ro", gitDir); !strings.Contains(argStr, want) {
		t.Errorf("expected read-only base .git mount %q, got: %s", want, argStr)
	}
	for _, sub := range []string{"objects", "refs", "logs"} {
		want := fmt.Sprintf("-v %s:/repo-root/.git/%s ", filepath.Join(gitDir, sub), sub)
		if !strings.Contains(argStr, want) {
			t.Errorf("expected read-write overlay %q, got: %s", want, argStr)
		}
	}
	// objects/info stays read-only on top of the rw objects/.
	if want := fmt.Sprintf("-v %s:/repo-root/.git/objects/info:ro", filepath.Join(gitDir, "objects", "info")); !strings.Contains(argStr, want) {
		t.Errorf("expected read-only objects/info %q, got: %s", want, argStr)
	}
	// No private-config bind on Apple: no -v argument targets /repo-root/.git/config.
	for _, a := range args {
		if strings.HasSuffix(a, ":/repo-root/.git/config") || strings.HasSuffix(a, ":/repo-root/.git/config:ro") {
			t.Errorf("Apple must not bind a private .git/config, got arg: %s", a)
		}
	}
}

func TestNarrowGitAdminMounts_CreatesMissingHooksAndInfoDirs(t *testing.T) {
	// The shared-plain layout keeps a read-write .git root (the main worktree's
	// HEAD/index live there), so its admin surface is narrowed on top. An
	// empty/custom init.templateDir can produce a base without .git/hooks or
	// .git/info; skipping the read-only mount would fail open (the container could
	// create its own writable hooks/info in the rw root), so narrowGitAdminMounts
	// creates both on the host before mounting them read-only.
	home := t.TempDir()
	t.Setenv("HOME", home)
	repoRoot := filepath.Join(home, config.GlobalDir, config.ProjectsDir, "myproject")
	gitDir := filepath.Join(repoRoot, ".git")
	if err := os.MkdirAll(gitDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Deliberately do NOT create hooks/ or info/.
	if _, err := os.Stat(filepath.Join(gitDir, "hooks")); err == nil {
		t.Fatal("test setup invariant broken: hooks/ should not exist yet")
	}

	// Shared-plain: the workspace IS the repo root.
	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              repoRoot,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")

	for _, sub := range []string{"hooks", "info"} {
		if _, statErr := os.Stat(filepath.Join(gitDir, sub)); statErr != nil {
			t.Errorf("expected narrowGitAdminMounts to create %s on the host, got: %v", sub, statErr)
		}
		want := fmt.Sprintf("-v %s:/workspace/.git/%s:ro", filepath.Join(gitDir, sub), sub)
		if !strings.Contains(argStr, want) {
			t.Errorf("expected read-only mount %q even though %s was initially missing, got: %s", want, sub, argStr)
		}
	}
}

func TestNarrowSharerRegistryMounts_HubNativeDocker(t *testing.T) {
	// For a hub-native worktree-per-agent base, the sharer registry directory is
	// read-only by inheritance from the read-only .git root (no separate overlay),
	// and this worktree's admin back-link file is bound read-only.
	repoRoot, workspace := setupHubManagedBaseRepo(t, "agent-1")
	gitDir := filepath.Join(repoRoot, ".git")
	backLinkDir := filepath.Join(gitDir, "worktrees", "agent-1")
	if err := os.MkdirAll(backLinkDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backLinkDir, "gitdir"), []byte(filepath.Join(workspace, ".git")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")

	// The .git root is read-only, so the sharer-registry dir, hooks/ and info/ are
	// read-only by inheritance (no separate read-write overlay for scion-sharers).
	if !strings.Contains(argStr, "-v "+gitDir+":/repo-root/.git:ro") {
		t.Errorf("expected a read-only .git root, got: %s", argStr)
	}
	if strings.Contains(argStr, ":/repo-root/.git/scion-sharers ") {
		t.Errorf("the sharer-registry dir must not be read-write, got: %s", argStr)
	}
	// The agent's own admin back-link stays read-only, and config is the private copy.
	wantBackLink := fmt.Sprintf("-v %s:/repo-root/.git/worktrees/agent-1/gitdir:ro", filepath.Join(backLinkDir, "gitdir"))
	if !strings.Contains(argStr, wantBackLink) {
		t.Errorf("expected read-only admin back-link mount %q, got: %s", wantBackLink, argStr)
	}
	if !strings.Contains(argStr, ":/repo-root/.git/config:ro") {
		t.Errorf("config must be bound read-only (private copy), got: %s", argStr)
	}
}

func TestNarrowSharerRegistryMounts_LocalDocker(t *testing.T) {
	// The worktree-admin back-link read-only mount, and the sharer registry's
	// read-only-by-inheritance under the read-only .git root, also apply to LOCAL
	// (non-hub-managed / linked) bases, not only hub-native ones.
	home := t.TempDir()
	t.Setenv("HOME", home)

	repoRoot := t.TempDir() // outside ~/.scion/projects — a linked/local base
	gitDir := filepath.Join(repoRoot, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "hooks"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(repoRoot, "worktrees", "agent-1")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	backLinkDir := filepath.Join(gitDir, "worktrees", "agent-1")
	if err := os.MkdirAll(backLinkDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backLinkDir, "gitdir"), []byte(filepath.Join(workspace, ".git")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// A real worktree has a regular .git gitfile; the resolver requires it.
	if err := os.WriteFile(filepath.Join(workspace, ".git"), []byte("gitdir: "+backLinkDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if isHubManagedWorktreeBase(repoRoot) {
		t.Fatal("test setup invariant broken: repoRoot must be a local (non-hub-managed) base")
	}

	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")

	// The local base gets the read-only .git root too (hooks/info and the sharer
	// registry read-only by inheritance), with the private config over .git/config.
	if !strings.Contains(argStr, "-v "+gitDir+":/repo-root/.git:ro") {
		t.Errorf("local base must get a read-only .git root, got: %s", argStr)
	}
	if !strings.Contains(argStr, ":/repo-root/.git/config:ro") {
		t.Errorf("config must be bound read-only (private copy), got: %s", argStr)
	}
	if strings.Contains(argStr, ":/repo-root/.git/scion-sharers ") {
		t.Errorf("the sharer-registry dir must not be read-write on a local base, got: %s", argStr)
	}
	wantBackLink := fmt.Sprintf("-v %s:/repo-root/.git/worktrees/agent-1/gitdir:ro", filepath.Join(backLinkDir, "gitdir"))
	if !strings.Contains(argStr, wantBackLink) {
		t.Errorf("expected read-only admin back-link mount %q on a local base, got: %s", wantBackLink, argStr)
	}
}

// TestNarrowSharerRegistryMounts_LocalRealAgentLayout pins the headline local
// behavior against the REAL local worktree-mode layout, not just a
// convenient stand-in: pkg/agent.ProvisionAgent's local path puts an agent's
// worktree at <projectDir>/agents/<agentName>/workspace, and git's own admin
// directory name for that worktree (the last path element of the gitdir
// pointer in <workspace>/.git) does not have to match agentName — `git
// worktree add` appends a numeric suffix on a name collision, so
// util.TrustedWorktreeAdminName finds the real name by matching each
// worktrees/<name>/gitdir back-link against <workspace>/.git (never from the
// agent-writable gitfile) rather than assuming filepath.Base(workspace). This test builds exactly that gitfile
// (naming admin dir "workspace1", distinct from the agent name "agent-1")
// and confirms the back-link mount follows the resolved name, not the agent
// name, while the sharer-registry mount is unaffected by any of this.
func TestNarrowSharerRegistryMounts_LocalRealAgentLayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	repoRoot := t.TempDir() // a local base, outside ~/.scion/projects
	gitDir := filepath.Join(repoRoot, ".git")
	if err := os.MkdirAll(gitDir, 0755); err != nil {
		t.Fatal(err)
	}

	// The real local layout: <projectDir>/agents/<agentName>/workspace, where
	// projectDir is <repoRoot>/.scion (config.SelectAgentsRoot's shape).
	workspace := filepath.Join(repoRoot, ".scion", "agents", "agent-1", "workspace")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}

	// The admin dir's resolved name ("workspace1") intentionally differs from
	// the agent name ("agent-1") — this is what forces util.TrustedWorktreeAdminName
	// to resolve the name from the worktrees/<name>/gitdir back-link rather than
	// assume the agent name.
	adminDir := filepath.Join(gitDir, "worktrees", "workspace1")
	if err := os.MkdirAll(adminDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adminDir, "gitdir"), []byte(filepath.Join(workspace, ".git")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".git"), []byte("gitdir: "+adminDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if isHubManagedWorktreeBase(repoRoot) {
		t.Fatal("test setup invariant broken: repoRoot must be a local (non-hub-managed) base")
	}

	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")

	wantBackLink := fmt.Sprintf("-v %s:/repo-root/.git/worktrees/workspace1/gitdir:ro", filepath.Join(adminDir, "gitdir"))
	if !strings.Contains(argStr, wantBackLink) {
		t.Errorf("expected the back-link mount to use the resolved admin name %q, got: %s", wantBackLink, argStr)
	}
	if strings.Contains(argStr, "worktrees/agent-1/gitdir") {
		t.Errorf("back-link mount must not use the agent name when the gitfile resolves to a different admin name, got: %s", argStr)
	}

	// The sharer-registry dir is read-only by inheritance from the read-only .git
	// root (not a separate read-write overlay), independent of admin-name resolution.
	if !strings.Contains(argStr, "-v "+gitDir+":/repo-root/.git:ro") {
		t.Errorf("expected a read-only .git root, got: %s", argStr)
	}
	if strings.Contains(argStr, ":/repo-root/.git/scion-sharers ") {
		t.Errorf("the sharer-registry dir must not be read-write, got: %s", argStr)
	}
}

func TestNarrowSharerRegistryMounts_AppliesToPodman(t *testing.T) {
	// On podman (as on docker) the sharer-registry dir is read-only by inheritance
	// from the read-only .git root, not a separate read-write overlay.
	repoRoot, workspace := setupHubManagedBaseRepo(t, "agent-1")
	args, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "podman",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}
	argStr := strings.Join(args, " ")
	if !strings.Contains(argStr, "-v "+filepath.Join(repoRoot, ".git")+":/repo-root/.git:ro") {
		t.Errorf("podman must get a read-only .git root, got: %s", argStr)
	}
	if strings.Contains(argStr, ":/repo-root/.git/scion-sharers ") {
		t.Errorf("the sharer-registry dir must not be read-write on podman, got: %s", argStr)
	}
}

func TestWorktreeGitMounts_RefusedWhenBackLinkMissing(t *testing.T) {
	// The broker-trusted admin name is resolved from the common dir's
	// worktrees/<name>/gitdir back-link. Without it, the admin dir for this
	// workspace cannot be identified, so the start is refused (fail closed).
	repoRoot, workspace := setupHubManagedBaseRepo(t, "agent-1")
	// Remove the back-link the helper created.
	if err := os.RemoveAll(filepath.Join(repoRoot, ".git", "worktrees", "agent-1")); err != nil {
		t.Fatal(err)
	}

	_, err := buildCommonRunArgs(RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRoot,
		Workspace:              workspace,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	})
	if err == nil {
		t.Fatal("expected a refusal when the worktree admin back-link is missing, got nil")
	}
}

// TestSharerRegistryDirName_MatchesProvisionRegistryLayout is a drift
// tripwire, not a behavior test: sharerRegistryDirName is a literal
// duplicating pkg/provision's own (unexported) registry directory name,
// because that name isn't part of provision's public API. Duplicated
// literals can silently drift — if provision ever renamed its registry
// directory, this mount would fail open (silently narrowing nothing) rather
// than failing loudly. Exercising the real registry write path and asserting
// the marker lands under sharerRegistryDirName catches that drift here,
// without changing provision's API.
func TestSharerRegistryDirName_MatchesProvisionRegistryLayout(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	branch := "shared-branch"
	worktreePath := provision.WorktreePath(base, "agent-1")

	if err := provision.RegisterSharer(base, "", branch, worktreePath, "agent-1"); err != nil {
		t.Fatalf("RegisterSharer: %v", err)
	}

	markerDir := filepath.Join(base, ".git", sharerRegistryDirName)
	entries, err := os.ReadDir(markerDir)
	if err != nil {
		t.Fatalf("expected the sharer registry to write its marker under .git/%s (the exact directory "+
			"narrowSharerRegistryMounts narrows) — if this fails, pkg/provision's registry directory name "+
			"and sharerRegistryDirName in this package have drifted apart: %v", sharerRegistryDirName, err)
	}
	if len(entries) == 0 {
		t.Errorf("expected at least one marker file under %s, found none", markerDir)
	}
}

func TestIsHubManagedWorktreeBase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	hubNative := filepath.Join(home, config.GlobalDir, config.ProjectsDir, "myproject")
	linked := filepath.Join(home, "dev", "myproject")

	if !isHubManagedWorktreeBase(hubNative) {
		t.Errorf("expected %q (under GlobalDir/ProjectsDir) to be hub-managed", hubNative)
	}
	if isHubManagedWorktreeBase(linked) {
		t.Errorf("expected %q (outside GlobalDir) to NOT be hub-managed", linked)
	}
	if isHubManagedWorktreeBase("") {
		t.Errorf("expected empty repoRoot to NOT be hub-managed")
	}
}

func TestGcloudMountSkippedInBrokerMode(t *testing.T) {
	// In broker mode, the gcloud auto-mount should be skipped to avoid
	// leaking the broker operator's GCP credentials into agent containers.
	home, _ := os.UserHomeDir()
	gcloudDir := filepath.Join(home, ".config", "gcloud")
	if _, err := os.Stat(gcloudDir); err != nil {
		t.Skip("host does not have ~/.config/gcloud; skipping")
	}

	agentHome := t.TempDir()

	args, err := buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		HomeDir:      agentHome,
		BrokerMode:   true,
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	// The mount-point directory should NOT be pre-created in broker mode
	mountPoint := filepath.Join(agentHome, ".config", "gcloud")
	if _, err := os.Stat(mountPoint); err == nil {
		t.Errorf("expected %s to NOT exist in broker mode, but it does", mountPoint)
	}

	// Verify the gcloud mount is absent from the args
	argStr := strings.Join(args, " ")
	if strings.Contains(argStr, ".config/gcloud") {
		t.Errorf("expected no gcloud mount in broker mode args, got: %s", argStr)
	}
}

func TestEmptySourcePathSkippedInApplyResolvedAuth(t *testing.T) {
	// Regression test: in broker mode, SourcePath is intentionally empty.
	// applyResolvedAuth must skip these entries — attempting to copy an empty
	// path would fail at util.CopyFile("").
	agentHome := t.TempDir()

	var mountedFiles []string
	config := RunConfig{
		UnixUsername: "scion",
		HomeDir:      agentHome,
		ResolvedAuth: &api.ResolvedAuth{
			Files: []api.FileMapping{
				{SourcePath: "", ContainerPath: "~/.config/gcloud/application_default_credentials.json"},
				{SourcePath: "", ContainerPath: "~/.config/gcloud/credentials.db"},
			},
		},
	}

	err := applyResolvedAuth(config,
		func(k, v string) {},       // addEnv
		func(v api.VolumeMount) {}, // addVolume
		func(src, dst string, ro, bind bool) { mountedFiles = append(mountedFiles, src) }, // registerMount
	)
	if err != nil {
		t.Fatalf("applyResolvedAuth should succeed with empty SourcePaths, got: %v", err)
	}
	if len(mountedFiles) > 0 {
		t.Errorf("expected no mounts for empty SourcePath files, got %d: %v", len(mountedFiles), mountedFiles)
	}

	// Verify no files were copied into HomeDir
	entries, _ := os.ReadDir(agentHome)
	if len(entries) > 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("expected empty HomeDir, found: %v", names)
	}
}

func TestResolveContainerWorkspace(t *testing.T) {
	tests := []struct {
		name      string
		repoRoot  string
		workspace string
		gitClone  *api.GitCloneConfig
		want      string
	}{
		{
			name: "empty workspace",
			want: "/workspace",
		},
		{
			name:      "git clone mode",
			workspace: "/some/path",
			gitClone:  &api.GitCloneConfig{URL: "https://example.com/repo.git"},
			want:      "/workspace",
		},
		{
			name:      "workspace under repo root (git worktree)",
			repoRoot:  "/home/user/myproject",
			workspace: "/home/user/myproject/.scion/agents/my-agent/workspace",
			want:      "/repo-root/.scion/agents/my-agent/workspace",
		},
		{
			name:      "workspace outside repo root",
			repoRoot:  "/home/user/myproject",
			workspace: "/tmp/worktrees/my-agent",
			want:      "/workspace",
		},
		{
			name:      "workspace without repo root",
			workspace: "/some/workspace",
			want:      "/workspace",
		},
		{
			name:      "workspace equals repo root (shared workspace)",
			repoRoot:  "/home/user/myproject",
			workspace: "/home/user/myproject",
			want:      "/workspace",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveContainerWorkspace(tt.repoRoot, tt.workspace, tt.gitClone)
			if got != tt.want {
				t.Errorf("ResolveContainerWorkspace(%q, %q, %v) = %q, want %q",
					tt.repoRoot, tt.workspace, tt.gitClone, got, tt.want)
			}
		})
	}
}

func TestBridgeExtraHosts(t *testing.T) {
	tests := []struct {
		name        string
		runtimeName string
		env         []string
		want        []string
	}{
		{
			name:        "docker with host.docker.internal in env",
			runtimeName: "docker",
			env:         []string{"SCION_HUB_ENDPOINT=http://host.docker.internal:8080"},
			want:        []string{"host.docker.internal:host-gateway"},
		},
		{
			name:        "docker without bridge hostname",
			runtimeName: "docker",
			env:         []string{"SCION_HUB_ENDPOINT=http://example.com:8080"},
			want:        nil,
		},
		{
			name:        "docker with empty env",
			runtimeName: "docker",
			env:         nil,
			want:        nil,
		},
		{
			name:        "podman with host.containers.internal",
			runtimeName: "podman",
			env:         []string{"SCION_HUB_ENDPOINT=http://host.containers.internal:8080"},
			want:        nil,
		},
		{
			name:        "kubernetes runtime",
			runtimeName: "kubernetes",
			env:         []string{"SCION_HUB_ENDPOINT=http://host.docker.internal:8080"},
			want:        nil,
		},
		{
			name:        "docker with bridge hostname in SCION_HUB_URL",
			runtimeName: "docker",
			env:         []string{"FOO=bar", "SCION_HUB_URL=http://host.docker.internal:9090"},
			want:        []string{"host.docker.internal:host-gateway"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BridgeExtraHosts(tt.runtimeName, tt.env)
			if len(got) != len(tt.want) {
				t.Fatalf("BridgeExtraHosts(%q, %v) = %v, want %v", tt.runtimeName, tt.env, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("BridgeExtraHosts(%q, %v)[%d] = %q, want %q", tt.runtimeName, tt.env, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestResolveHostNetworking(t *testing.T) {
	tests := []struct {
		name        string
		runtimeName string
		env         map[string]string
		forceHost   bool // set SCION_FORCE_HOST_NETWORK for this case
		wantMode    string
		wantEP      string // expected SCION_HUB_ENDPOINT after call (empty = unchanged/absent)
	}{
		{
			name:        "docker with bridge hostname rewrites to localhost",
			runtimeName: "docker",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "http://host.docker.internal:8080",
				"SCION_HUB_URL":      "http://host.docker.internal:8080",
			},
			wantMode: "host",
			wantEP:   "http://localhost:8080",
		},
		{
			name:        "docker with localhost endpoint",
			runtimeName: "docker",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "http://localhost:8080",
			},
			wantMode: "host",
			wantEP:   "http://localhost:8080",
		},
		{
			name:        "docker with 127.0.0.1 endpoint",
			runtimeName: "docker",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "http://127.0.0.1:9090",
			},
			wantMode: "host",
			wantEP:   "http://127.0.0.1:9090",
		},
		{
			name:        "docker with external endpoint",
			runtimeName: "docker",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "https://hub.example.com:443",
			},
			wantMode: "",
			wantEP:   "https://hub.example.com:443",
		},
		{
			name:        "docker with no hub endpoint",
			runtimeName: "docker",
			env:         map[string]string{},
			wantMode:    "",
		},
		{
			name:        "podman is not affected",
			runtimeName: "podman",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "http://localhost:8080",
			},
			wantMode: "",
			wantEP:   "http://localhost:8080",
		},
		{
			name:        "kubernetes is not affected",
			runtimeName: "kubernetes",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "http://localhost:8080",
			},
			wantMode: "",
			wantEP:   "http://localhost:8080",
		},
		{
			name:        "docker with bridge hostname in HUB_URL only",
			runtimeName: "docker",
			env: map[string]string{
				"SCION_HUB_URL": "http://host.docker.internal:9090",
			},
			wantMode: "host",
			wantEP:   "", // SCION_HUB_ENDPOINT not set
		},
		{
			name:        "force-host overrides domain endpoint",
			runtimeName: "docker",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "https://hub.example.com",
			},
			forceHost: true,
			wantMode:  "host",
			wantEP:    "https://hub.example.com",
		},
		{
			name:        "force-host with localhost endpoint",
			runtimeName: "docker",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "http://localhost:8080",
			},
			forceHost: true,
			wantMode:  "host",
			wantEP:    "http://localhost:8080",
		},
		{
			name:        "force-host applies to non-docker",
			runtimeName: "podman",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "http://localhost:8080",
			},
			forceHost: true,
			wantMode:  "host",
			wantEP:    "http://localhost:8080",
		},
		{
			name:        "force-host with podman bridge hostname rewrites to localhost",
			runtimeName: "podman",
			env: map[string]string{
				"SCION_HUB_ENDPOINT": "http://host.containers.internal:8080",
				"SCION_HUB_URL":      "http://host.containers.internal:8080",
			},
			forceHost: true,
			wantMode:  "host",
			wantEP:    "http://localhost:8080",
		},
		{
			name:        "force-host with no endpoint yields no override",
			runtimeName: "docker",
			env:         map[string]string{},
			forceHost:   true,
			wantMode:    "",
		},
		{
			name:        "force-host with no endpoint yields no override (non-docker)",
			runtimeName: "podman",
			env:         map[string]string{},
			forceHost:   true,
			wantMode:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.forceHost {
				t.Setenv(ForceHostNetworkEnvVar, "1")
			}
			// Copy env to avoid mutation across subtests
			env := make(map[string]string)
			for k, v := range tt.env {
				env[k] = v
			}

			got := ResolveHostNetworking(tt.runtimeName, env)
			if got != tt.wantMode {
				t.Errorf("ResolveHostNetworking(%q) = %q, want %q", tt.runtimeName, got, tt.wantMode)
			}
			if tt.wantEP != "" {
				if ep := env["SCION_HUB_ENDPOINT"]; ep != tt.wantEP {
					t.Errorf("SCION_HUB_ENDPOINT = %q, want %q", ep, tt.wantEP)
				}
			}
			// Verify HUB_URL is also rewritten when bridge hostname was present
			if tt.runtimeName == "docker" && tt.wantMode == "host" {
				if hubURL, ok := env["SCION_HUB_URL"]; ok && strings.Contains(hubURL, "host.docker.internal") {
					t.Errorf("SCION_HUB_URL still contains bridge hostname: %q", hubURL)
				}
			}
		})
	}
}

func TestForceHostNetworking(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		t.Setenv(ForceHostNetworkEnvVar, "")
		if ForceHostNetworking() {
			t.Error("ForceHostNetworking() = true for empty value, want false")
		}
	})

	tests := []struct {
		val  string
		want bool
	}{
		{"true", true},
		{"TRUE", true},
		{"True", true},
		{"1", true},
		{"yes", true},
		{"YES", true},
		{"y", true},
		{"on", true},
		{" true ", true},
		{"false", false},
		{"FALSE", false},
		{"False", false},
		{"0", false},
		{"no", false},
		{"NO", false},
		{"n", false},
		{"off", false},
		{"", false},
		{"   ", false},
		{"invalid", false},
	}

	for _, tt := range tests {
		t.Run("val="+tt.val, func(t *testing.T) {
			t.Setenv(ForceHostNetworkEnvVar, tt.val)
			if got := ForceHostNetworking(); got != tt.want {
				t.Errorf("ForceHostNetworking() with %s=%q = %v, want %v", ForceHostNetworkEnvVar, tt.val, got, tt.want)
			}
		})
	}
}

func TestResolveHostNetworking_ForceHostNetworkEnvValues(t *testing.T) {
	tests := []struct {
		val      string
		wantMode string
	}{
		{"true", "host"},
		{"TRUE", "host"},
		{"1", "host"},
		{"yes", "host"},
		{"false", ""},
		{"FALSE", ""},
		{"0", ""},
		{"no", ""},
		{"off", ""},
		{"", ""},
		{"invalid", ""},
	}

	for _, tt := range tests {
		t.Run("val="+tt.val, func(t *testing.T) {
			t.Setenv(ForceHostNetworkEnvVar, tt.val)
			env := map[string]string{
				"SCION_HUB_ENDPOINT": "https://hub.example.com",
			}
			if got := ResolveHostNetworking("docker", env); got != tt.wantMode {
				t.Errorf("ResolveHostNetworking(docker) with %s=%q = %q, want %q", ForceHostNetworkEnvVar, tt.val, got, tt.wantMode)
			}
		})
	}
}

func TestBuildCommonRunArgs_NetworkMode(t *testing.T) {
	config := RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		NetworkMode:  "host",
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	found := false
	for i, arg := range args {
		if arg == "--network" && i+1 < len(args) && args[i+1] == "host" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected --network host in args, got: %v", args)
	}
}

// TestBuildCommonRunArgs_RejectsUnsafeWorkspaceSource is the fail-closed
// regression test for the check at this second gate: a workspace source
// that is not an allowed workspace path must still be refused here even
// when the caller is not pkg/agent's Start() (which already validates), and
// — critically — no mount args may be produced at all.
func TestBuildCommonRunArgs_RejectsUnsafeWorkspaceSource(t *testing.T) {
	config := RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		Workspace:    "/",
	}

	args, err := buildCommonRunArgs(config)
	if err == nil {
		t.Fatal("expected buildCommonRunArgs to fail for a workspace source of '/'")
	}
	if len(args) != 0 {
		t.Errorf("expected no args on rejection (fail closed), got: %v", args)
	}
}

// TestBuildCommonRunArgs_UsesResolvedWorkspaceSource proves the actual mount
// is set up from the validator's resolved, symlink-free path, not the
// nominal (symlinked) config.Workspace value.
func TestBuildCommonRunArgs_UsesResolvedWorkspaceSource(t *testing.T) {
	tmpDir := t.TempDir()

	realWorkspace := filepath.Join(tmpDir, "real-workspace")
	if err := os.MkdirAll(realWorkspace, 0755); err != nil {
		t.Fatal(err)
	}
	workspaceLink := filepath.Join(tmpDir, "workspace-link")
	if err := os.Symlink(realWorkspace, workspaceLink); err != nil {
		t.Fatal(err)
	}

	config := RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		Workspace:    workspaceLink,
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	realResolved, err := filepath.EvalSymlinks(realWorkspace)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", realWorkspace, err)
	}

	argStr := strings.Join(args, " ")
	if !strings.Contains(argStr, realResolved) {
		t.Errorf("expected mount args to reference the resolved path %q, got: %v", realResolved, args)
	}
	if strings.Contains(argStr, workspaceLink) {
		t.Errorf("expected mount args to NOT reference the nominal symlinked path %q, got: %v", workspaceLink, args)
	}
}

// TestBuildCommonRunArgs_ResolvesSymlinkedRepoRoot_WorktreeSubdir covers a
// gap in symlink resolution: buildCommonRunArgs resolved config.Workspace
// but not config.RepoRoot, so a symlinked repo path changed the mount
// layout depending on which of the two still carried the symlink by the
// time filepath.Rel compared them. Both must be resolved the same way
// before that comparison, so the worktree-subdirectory branch fires
// correctly (mounting .git and the workspace at their real, relative paths)
// instead of falling into the "outside repo root" fallback.
func TestBuildCommonRunArgs_ResolvesSymlinkedRepoRoot_WorktreeSubdir(t *testing.T) {
	realRepoRoot := t.TempDir()
	workspace := filepath.Join(realRepoRoot, ".scion", "agents", "test-agent", "workspace")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	setupWorktreeAdmin(t, realRepoRoot, "test-agent", workspace)

	repoRootLink := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(realRepoRoot, repoRootLink); err != nil {
		t.Fatal(err)
	}

	config := RunConfig{
		Harness:                &harness.Generic{},
		Name:                   "test-agent",
		UnixUsername:           "scion",
		Image:                  "scion-agent:latest",
		RuntimeName:            "docker",
		RepoRoot:               repoRootLink,
		Workspace:              workspace,
		PrivateGitConfigSource: seedTestPrivateGitConfig(t),
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	realResolvedRoot, err := filepath.EvalSymlinks(realRepoRoot)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", realRepoRoot, err)
	}

	argStr := strings.Join(args, " ")
	if !strings.Contains(argStr, "-v "+filepath.Join(realResolvedRoot, ".git")+":/repo-root/.git") {
		t.Errorf("expected the worktree-subdir .git mount at the resolved repo root, got: %v", args)
	}
	if !strings.Contains(argStr, "--workdir /repo-root/.scion/agents/test-agent/workspace") {
		t.Errorf("expected the worktree-subdir workdir layout, got: %v", args)
	}
	if strings.Contains(argStr, "/repo-root:/repo-root") || strings.Contains(argStr, repoRootLink) {
		t.Errorf("expected no fallback full-repo-root mount and no reference to the nominal symlinked repo root, got: %v", args)
	}
}

// TestBuildCommonRunArgs_ResolvesSymlinkedRepoRoot_SharedWorkspace is the
// shared-workspace sibling of the worktree-subdir case above: when Workspace
// equals RepoRoot, resolving both through the same symlink must still land
// on the single-/workspace-mount branch, not the outside-repo-root fallback.
func TestBuildCommonRunArgs_ResolvesSymlinkedRepoRoot_SharedWorkspace(t *testing.T) {
	realRepoRoot := t.TempDir()
	repoRootLink := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(realRepoRoot, repoRootLink); err != nil {
		t.Fatal(err)
	}

	config := RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		RepoRoot:     repoRootLink,
		Workspace:    repoRootLink,
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	realResolvedRoot, err := filepath.EvalSymlinks(realRepoRoot)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", realRepoRoot, err)
	}

	argStr := strings.Join(args, " ")
	if !strings.Contains(argStr, "-v "+realResolvedRoot+":/workspace") {
		t.Errorf("expected the single shared /workspace mount at the resolved repo root, got: %v", args)
	}
	if strings.Contains(argStr, "/repo-root") {
		t.Errorf("expected no /repo-root mount for the shared-workspace case, got: %v", args)
	}
}

// TestBuildCommonRunArgs_AcceptsLegitimateScionHomeWorkspaces is the positive
// acceptance-set counterpart to TestBuildCommonRunArgs_RejectsUnsafeWorkspaceSource:
// buildCommonRunArgs has no per-project root to pass to the shared validator
// (see the no-root comment at its call site), so it depends entirely on the
// validator's named ~/.scion allow list to still admit real workspaces. Both
// the global project's own workspace and a hub-managed project's workspace
// must go through, not just fail to be rejected outright.
func TestBuildCommonRunArgs_AcceptsLegitimateScionHomeWorkspaces(t *testing.T) {
	tests := []struct {
		name    string
		relPath []string
	}{
		{name: "global project workspace", relPath: []string{".scion", "workspace"}},
		{name: "hub-managed project workspace", relPath: []string{".scion", "projects", "my-project", "workspace"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)

			parts := append([]string{tmpHome}, tt.relPath...)
			workspace := filepath.Join(parts...)
			if err := os.MkdirAll(workspace, 0755); err != nil {
				t.Fatal(err)
			}

			config := RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Workspace:    workspace,
			}

			args, err := buildCommonRunArgs(config)
			if err != nil {
				t.Fatalf("expected %q to be accepted, got error: %v", workspace, err)
			}
			if !strings.Contains(strings.Join(args, " "), workspace) {
				t.Errorf("expected mount args to reference %q, got: %v", workspace, args)
			}
		})
	}
}

// TestBuildCommonRunArgs_RejectsUnsafeHomeDir is
// TestBuildCommonRunArgs_RejectsUnsafeWorkspaceSource's counterpart for
// config.HomeDir: a home directory that is not an allowed agent-home path
// must be refused before it becomes a bind mount.
func TestBuildCommonRunArgs_RejectsUnsafeHomeDir(t *testing.T) {
	config := RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		HomeDir:      "/",
	}

	args, err := buildCommonRunArgs(config)
	if err == nil {
		t.Fatal("expected buildCommonRunArgs to fail for a home directory of '/'")
	}
	if len(args) != 0 {
		t.Errorf("expected no args on rejection (fail closed), got: %v", args)
	}
}

// TestBuildCommonRunArgs_AcceptsRealAgentHomes covers the positive
// acceptance set for config.HomeDir: the three real shapes
// config.GetAgentHomePath produces under ~/.scion, plus a plain in-repo
// project's own agent home (outside ~/.scion entirely, admitted through the
// fixed floors alone, the same as any other source with no per-project
// root to check against).
func TestBuildCommonRunArgs_AcceptsRealAgentHomes(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	tests := []struct {
		name    string
		relPath []string
	}{
		{name: "global project agent home", relPath: []string{".scion", "agents", "a", "home"}},
		{name: "hub-managed project agent home", relPath: []string{".scion", "projects", "p", ".scion", "agents", "a", "home"}},
		{name: "externalized git project agent home", relPath: []string{".scion", "project-configs", "d__1", ".scion", "agents", "a", "home"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := append([]string{tmpHome}, tt.relPath...)
			homeDir := filepath.Join(parts...)
			if err := os.MkdirAll(homeDir, 0755); err != nil {
				t.Fatal(err)
			}

			config := RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				HomeDir:      homeDir,
			}

			args, err := buildCommonRunArgs(config)
			if err != nil {
				t.Fatalf("expected %q to be accepted, got error: %v", homeDir, err)
			}
			if !strings.Contains(strings.Join(args, " "), homeDir) {
				t.Errorf("expected mount args to reference %q, got: %v", homeDir, args)
			}
		})
	}

	t.Run("in-repo project agent home", func(t *testing.T) {
		tmpDir := t.TempDir()
		homeDir := filepath.Join(tmpDir, "repo", ".scion", "agents", "a", "home")
		if err := os.MkdirAll(homeDir, 0755); err != nil {
			t.Fatal(err)
		}

		config := RunConfig{
			Harness:      &harness.Generic{},
			Name:         "test-agent",
			UnixUsername: "scion",
			Image:        "scion-agent:latest",
			HomeDir:      homeDir,
		}

		args, err := buildCommonRunArgs(config)
		if err != nil {
			t.Fatalf("expected %q to be accepted, got error: %v", homeDir, err)
		}
		if !strings.Contains(strings.Join(args, " "), homeDir) {
			t.Errorf("expected mount args to reference %q, got: %v", homeDir, args)
		}
	})
}

func TestBuildCommonRunArgs_ExtraHosts(t *testing.T) {
	config := RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		ExtraHosts:   []string{"host.docker.internal:host-gateway"},
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	found := false
	for i, arg := range args {
		if arg == "--add-host" && i+1 < len(args) && args[i+1] == "host.docker.internal:host-gateway" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected --add-host host.docker.internal:host-gateway in args, got: %v", args)
	}
}

// TestBuildCommonRunArgs_ProjectLabels_ExactSet asserts that a config with
// Project and ProjectID set emits exactly the canonical scion.* labels and
// nothing else — in particular, no extra legacy label sneaks in alongside
// them.
func TestBuildCommonRunArgs_ProjectLabels_ExactSet(t *testing.T) {
	config := RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		Project:      "p",
		ProjectID:    "id",
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	var scionLabels []string
	for i, arg := range args {
		if arg == "--label" && i+1 < len(args) {
			// The bind-source record is not a project label
			// (LabelBindSources); it is on every container.
			if v := args[i+1]; strings.HasPrefix(v, "scion.") && !strings.HasPrefix(v, LabelBindSources+"=") {
				scionLabels = append(scionLabels, v)
			}
		}
	}
	slices.Sort(scionLabels)

	want := []string{"scion.project=p", "scion.project_id=id"}
	if !slices.Equal(scionLabels, want) {
		t.Fatalf("scion.* --label values = %v, want %v", scionLabels, want)
	}
}

func TestSerializeSecrets_DeduplicatesByTarget(t *testing.T) {
	containerHome := "/home/scion"

	secrets := []api.ResolvedSecret{
		{Name: "user-cert", Type: "file", Target: "/tmp/my-secret.json", Value: "user-data", Source: "user"},
		{Name: "project-cert", Type: "file", Target: "/tmp/my-secret.json", Value: "project-data", Source: "project"},
		{Name: "other-file", Type: "file", Target: "/tmp/other.json", Value: "other-data", Source: "user"},
		{Name: "env-secret", Type: "environment", Target: "FOO", Value: "bar", Source: "user"},
	}

	encoded, err := serializeSecrets(containerHome, secrets)
	if err != nil {
		t.Fatalf("serializeSecrets failed: %v", err)
	}

	staged, err := stagedsecrets.Decode(encoded)
	if err != nil {
		t.Fatalf("stagedsecrets.Decode failed: %v", err)
	}

	// Duplicate targets are deduplicated (last entry wins), so we should have
	// 2 entries: one for /tmp/my-secret.json (project-cert) and one for /tmp/other.json.
	if len(staged.FileSecrets) != 2 {
		t.Fatalf("expected 2 file secrets after dedup, got %d", len(staged.FileSecrets))
	}
	if staged.FileSecrets[0].Name != "project-cert" {
		t.Errorf("expected project-cert to win for duplicate target, got %s", staged.FileSecrets[0].Name)
	}
	if staged.FileSecrets[1].Name != "other-file" {
		t.Errorf("expected other-file as second entry, got %s", staged.FileSecrets[1].Name)
	}
}

// TestSharedWorkspace_NoAgentStateInMounts asserts the structural invariant
// from .design/hub-shared-workspace-isolation.md: when an agent is launched
// in a shared-workspace project (workspace == repo root), the assembled run
// args must not bind-mount any host path under <project>/.scion/agents/ into
// the container. Per-agent state lives at the external project-configs path
// instead, so siblings cannot read it via /workspace.
func TestSharedWorkspace_NoAgentStateInMounts(t *testing.T) {
	tmpDir := t.TempDir()
	projectDir := filepath.Join(tmpDir, "project")
	if err := os.MkdirAll(filepath.Join(projectDir, ".scion", "agents", "agent-a"), 0755); err != nil {
		t.Fatalf("mkdir in-project agent dir: %v", err)
	}
	// External per-agent state for the agent under test (where prompt.md and
	// scion-agent.json are relocated to in shared-workspace mode).
	extAgentDir := filepath.Join(tmpDir, "external", "agents", "agent-a")
	homeDir := filepath.Join(extAgentDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatalf("mkdir homeDir: %v", err)
	}

	args, err := buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "agent-a",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		// Shared-workspace shape: workspace == repo root. buildCommonRunArgs
		// hits the relWorkspace == "." branch and mounts project → /workspace.
		RepoRoot:  projectDir,
		Workspace: projectDir,
		HomeDir:   homeDir,
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	forbidden := filepath.Join(projectDir, ".scion", "agents")
	for i, a := range args {
		if strings.Contains(a, forbidden) {
			t.Errorf("arg[%d] = %q references forbidden host path %s; per-agent state must live external (.design/hub-shared-workspace-isolation.md)", i, a, forbidden)
		}
	}
	// Sanity: the project directory itself should still be mounted at /workspace.
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, fmt.Sprintf("%s:/workspace", projectDir)) {
		t.Errorf("expected project dir %s to be mounted at /workspace, args: %s", projectDir, joined)
	}
}

func TestBuildCommonRunArgs_FuseMountArgOrdering(t *testing.T) {
	config := RunConfig{
		Harness:      &harness.Generic{},
		Name:         "test-agent",
		UnixUsername: "scion",
		Image:        "scion-agent:latest",
		Task:         "hello world",
		Volumes: []api.VolumeMount{
			{Type: "gcs", Bucket: "my-bucket", Target: "/data"},
		},
	}
	args, err := buildCommonRunArgs(config)
	if err != nil {
		t.Fatalf("buildCommonRunArgs failed: %v", err)
	}

	imageIdx := -1
	envIdx := -1
	for i, a := range args {
		if a == config.Image {
			imageIdx = i
		}
		if a == "-e" && i+1 < len(args) && strings.HasPrefix(args[i+1], "SCION_START_CMD=") {
			envIdx = i
		}
	}
	if envIdx == -1 {
		t.Fatalf("SCION_START_CMD env var not found in args: %v", args)
	}
	if imageIdx == -1 {
		t.Fatalf("image %q not found in args: %v", config.Image, args)
	}
	if envIdx >= imageIdx {
		t.Errorf("-e SCION_START_CMD at index %d must come before image %q at index %d; args: %v",
			envIdx, config.Image, imageIdx, args)
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"simple", "hello", "'hello'"},
		{"empty", "", "''"},
		{"spaces", "hello world", "'hello world'"},
		{"backticks", "use `command` here", "'use `command` here'"},
		{"dollar sign", "value is $HOME", "'value is $HOME'"},
		{"command substitution", "$(rm -rf /)", "'$(rm -rf /)'"},
		{"double quotes", `say "hello"`, `'say "hello"'`},
		{"single quotes", "it's", "'it'\\''s'"},
		{"mixed metacharacters", "run `cmd` with $VAR and 'quotes'", "'run `cmd` with $VAR and '\\''quotes'\\'''"},
		{"newlines", "line1\nline2", "'line1\nline2'"},
		{"backslashes", `path\to\file`, `'path\to\file'`},
		{"semicolons", "cmd1; cmd2", "'cmd1; cmd2'"},
		{"pipes", "cmd1 | cmd2", "'cmd1 | cmd2'"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shellQuote(tt.input)
			if got != tt.want {
				t.Errorf("shellQuote(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestBuildCommonRunArgs_ShellMetacharsInPrompt(t *testing.T) {
	prompts := []struct {
		name string
		task string
	}{
		{"backticks", "Fix the bug in `main.go` using ```go\nfmt.Println()\n```"},
		{"dollar signs", "Set $HOME and $(whoami) correctly"},
		{"single quotes", "Don't use 'unsafe' code"},
		{"mixed", "Run `cmd` with $VAR and 'quotes' in $(subshell)"},
	}

	for _, tt := range prompts {
		t.Run(tt.name, func(t *testing.T) {
			config := RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Task:         tt.task,
			}
			args, err := buildCommonRunArgs(config)
			if err != nil {
				t.Fatalf("buildCommonRunArgs failed: %v", err)
			}

			// The last arg is the tmux command passed to "sh -c".
			// Verify the prompt is single-quoted (not double-quoted). The harness
			// arg is single-quoted once (shellQuote), and the whole agent-window
			// script is single-quoted again for the `sh -c` exit-code wrapper, so
			// the inner single quotes are re-escaped as '\''.
			shCmd := args[len(args)-1]
			quoted := shellQuote(tt.task)
			reEscaped := strings.ReplaceAll(quoted, "'", `'\''`)
			if !strings.Contains(shCmd, reEscaped) {
				t.Errorf("expected re-escaped single-quoted prompt %q in sh -c arg, got: %s", reEscaped, shCmd)
			}
			// Ensure the prompt is never double-quoted (which would let the shell
			// interpret metacharacters like $ and backticks).
			if strings.Contains(shCmd, `"`+tt.task+`"`) {
				t.Errorf("prompt was double-quoted in sh -c arg, got: %s", shCmd)
			}
		})
	}
}

func TestExitCodeFromContainerStatus(t *testing.T) {
	tests := []struct {
		status   string
		wantCode int
		wantOK   bool
	}{
		{"Exited (0) 3 hours ago", 0, true},
		{"Exited (137) 2 minutes ago", 137, true},
		{"exited (1)", 1, true},
		{"Up 5 minutes", 0, false},
		{"running", 0, false},
		{"stopped", 0, false},
		{"Created", 0, false},
		{"", 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.status, func(t *testing.T) {
			code, ok := ExitCodeFromContainerStatus(tc.status)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if code != tc.wantCode {
				t.Errorf("code = %d, want %d", code, tc.wantCode)
			}
		})
	}
}

func TestParseDockerServerVersion(t *testing.T) {
	tests := []struct {
		in        string
		wantMajor int
		wantMinor int
		wantOK    bool
	}{
		{"24.0.7", 24, 0, true},
		{"v24.0.7", 24, 0, true},
		{"V24.0.7", 24, 0, true},
		{"20.10.21", 20, 10, true},
		{"19.03.15", 19, 3, true},
		{"27.5", 27, 5, true},
		{"  24.0.7  ", 24, 0, true},
		{"WARNING: something\n24.0.7", 24, 0, true},
		{"", 0, 0, false},
		{"garbage", 0, 0, false},
		{"x.y.z", 0, 0, false},
		{"20", 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			major, minor, ok := parseDockerServerVersion(tt.in)
			if ok != tt.wantOK || major != tt.wantMajor || minor != tt.wantMinor {
				t.Errorf("parseDockerServerVersion(%q) = (%d, %d, %v), want (%d, %d, %v)",
					tt.in, major, minor, ok, tt.wantMajor, tt.wantMinor, tt.wantOK)
			}
		})
	}
}

// taskArgHarness passes the task as the last argument of its command.
type taskArgHarness struct{ MockHarness }

func (h *taskArgHarness) GetCommand(task string, _ bool, args []string) []string {
	return append(append([]string{"harness"}, args...), task)
}

// TestQuotedTaskBytes checks that QuotedTaskBytes is the growth of the
// tmux start command when the task is added, for plain and quote-heavy
// tasks.
func TestQuotedTaskBytes(t *testing.T) {
	startCmd := func(task string) string {
		line, ok := harnessCmdLine(RunConfig{Harness: &taskArgHarness{}, Task: task}, harnessCmdLineOptions{})
		if !ok {
			t.Fatal("harnessCmdLine: no command line")
		}
		return buildTmuxStartCmd(tmuxAgentWindowCmd("sh", line), tmuxAttachSession)
	}
	base := len(startCmd(""))
	for _, task := range []string{
		"x",
		strings.Repeat("plain text ", 100),
		"it's",
		strings.Repeat("'", 500),
		strings.Repeat("don't \"quote\" $me\\n ", 50),
	} {
		want := len(startCmd(task)) - base
		if got := QuotedTaskBytes(task); got != want {
			t.Errorf("QuotedTaskBytes(%.30q) = %d, want %d", task, got, want)
		}
	}
	if got := QuotedTaskBytes("'"); got != 13 {
		t.Errorf("QuotedTaskBytes(\"'\") = %d, want 13", got)
	}
}

func TestBuildCommonRunArgs_GCSFuseQuoting(t *testing.T) {
	tests := []struct {
		name   string
		bucket string
		prefix string
		mode   string
		target string
	}{
		{
			name:   "spaces",
			bucket: "my bucket",
			prefix: "dir with spaces/sub",
			mode:   "ro,file-mode=0644,dir mode",
			target: "/mnt/my gcs dir",
		},
		{
			name:   "single and double quotes",
			bucket: `b'u"c`,
			prefix: `p'r"e/f'i"x`,
			mode:   `ro,'m'"o"`,
			target: `/mnt/t'g"t`,
		},
		{
			name:   "dollar and command substitution",
			bucket: "$TEST_SENTINEL/$(echo bucket-injected)",
			prefix: "$TEST_SENTINEL/$(echo prefix-injected)",
			mode:   "$TEST_SENTINEL,$(echo mode-injected)",
			target: "/mnt/$(echo target-injected)",
		},
		{
			name:   "backticks",
			bucket: "b`echo bucket-injected`",
			prefix: "p`echo prefix-injected`",
			mode:   "m`echo mode-injected`",
			target: "/mnt/t`echo target-injected`",
		},
		{
			name:   "newlines",
			bucket: "bucket\ninjected",
			prefix: "prefix\ninjected",
			mode:   "ro\ninjected",
			target: "/mnt/target\ninjected",
		},
		{
			name:   "combined metacharacters",
			bucket: "b'u\"c $(echo x) `echo y` $TEST_SENTINEL\nline2",
			prefix: "p'r\"e $(echo x) `echo y` $TEST_SENTINEL\nline2",
			mode:   "m'o\"d $(echo x) `echo y` $TEST_SENTINEL\nline2",
			target: "/mnt/t'g\"t $(echo x) `echo y`\nline2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := RunConfig{
				Harness:      &harness.Generic{},
				Name:         "test-agent",
				UnixUsername: "scion",
				Image:        "scion-agent:latest",
				Task:         "hello",
				Volumes: []api.VolumeMount{
					{
						Type:   "gcs",
						Bucket: tt.bucket,
						Prefix: tt.prefix,
						Mode:   tt.mode,
						Target: tt.target,
					},
				},
			}
			args, err := buildCommonRunArgs(cfg)
			if err != nil {
				t.Fatalf("buildCommonRunArgs failed: %v", err)
			}
			if len(args) < 3 || args[len(args)-3] != "sh" || args[len(args)-2] != "-c" {
				t.Fatalf("expected trailing sh -c <cmd>, got %v", args[max(0, len(args)-3):])
			}
			shCmd := args[len(args)-1]

			wantPrefix := fmt.Sprintf(
				"mkdir -p %s && gcsfuse --only-dir %s -o %s --implicit-dirs %s %s && exec sh \"$SCION_START_CMD\"",
				shellQuote(tt.target),
				shellQuote(tt.prefix),
				shellQuote(tt.mode),
				shellQuote(tt.bucket),
				shellQuote(tt.target),
			)
			if shCmd != wantPrefix {
				t.Errorf("sh -c script mismatch:\ngot:  %q\nwant: %q", shCmd, wantPrefix)
			}

			if goruntime.GOOS == "windows" {
				return
			}

			// Execute the generated sh -c command with stub mkdir and gcsfuse
			// binaries that record their exact argv, verifying POSIX sh passes
			// every value literally without expansion or command substitution.
			binDir := t.TempDir()
			mkdirDir := filepath.Join(binDir, "mkdir-args")
			gcsfuseDir := filepath.Join(binDir, "gcsfuse-args")
			if err := os.MkdirAll(mkdirDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(gcsfuseDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeStub := func(name, outDir string) {
				script := fmt.Sprintf("#!/bin/sh\ni=0\nfor a in \"$@\"; do\n  i=$((i + 1))\n  printf '%%s' \"$a\" > %s/\"$i\"\ndone\n", shellQuote(outDir))
				if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeStub("mkdir", mkdirDir)
			writeStub("gcsfuse", gcsfuseDir)

			startCmdFile := filepath.Join(binDir, "start-cmd")
			if err := os.WriteFile(startCmdFile, []byte("true\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command("/bin/sh", "-c", shCmd)
			cmd.Env = []string{
				"PATH=" + binDir + ":/usr/bin:/bin",
				"SCION_START_CMD=" + startCmdFile,
				"TEST_SENTINEL=SHOULD_NOT_EXPAND",
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("sh -c failed: %v\noutput: %s", err, out)
			}

			readArgs := func(dir string) []string {
				var got []string
				for i := 1; ; i++ {
					b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d", i)))
					if os.IsNotExist(err) {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, string(b))
				}
				return got
			}

			wantMkdir := []string{"-p", tt.target}
			if got := readArgs(mkdirDir); !slices.Equal(got, wantMkdir) {
				t.Errorf("mkdir argv = %q, want %q", got, wantMkdir)
			}
			wantGcsfuse := []string{"--only-dir", tt.prefix, "-o", tt.mode, "--implicit-dirs", tt.bucket, tt.target}
			if got := readArgs(gcsfuseDir); !slices.Equal(got, wantGcsfuse) {
				t.Errorf("gcsfuse argv = %q, want %q", got, wantGcsfuse)
			}
		})
	}
}

// TestHarnessCmdLine_PreservesMarkdownSpecialChars verifies that a multiline
// markdown task containing backticks, variables, command substitutions, globs,
// parentheses, quotes, and backslashes survives both harnessCmdLine and
// tmuxAgentWindowCmd shell-quoting layers byte-for-byte intact.
func TestHarnessCmdLine_PreservesMarkdownSpecialChars(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX /bin/sh test")
	}

	task := "# Task Spec\n\n" +
		"Run `go test -run 'Test(Foo|Bar)' ./pkg/*.go` with $TEST_SENTINEL and $(echo INJECTED).\n" +
		"Check \"double quotes\", 'single quotes', \\backslashes\\, and globs (*.md, ??.txt).\n" +
		"```bash\necho \"$TEST_SENTINEL\" && ls -la *.go\n```\n"

	line, ok := harnessCmdLine(RunConfig{Harness: &taskArgHarness{}, Task: task}, harnessCmdLineOptions{})
	if !ok {
		t.Fatal("harnessCmdLine returned ok=false")
	}

	dir := t.TempDir()
	outFile := filepath.Join(dir, "captured-task.txt")
	exitFile := filepath.Join(dir, "exit-code")
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	harnessScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$1\" > %s\n", shellQuote(outFile))
	if err := os.WriteFile(filepath.Join(binDir, "harness"), []byte(harnessScript), 0o755); err != nil {
		t.Fatal(err)
	}
	// Put files matching *.go and *.md in the working dir to catch unquoted glob expansion.
	if err := os.WriteFile(filepath.Join(dir, "canary.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "canary.md"), []byte("# canary\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Execute through the same double-quoted wrapper layer tmuxAgentWindowCmd uses.
	windowCmd := "/bin/sh -c " + shellQuote(harnessWrapperLine(line, "", exitFile))
	cmd := exec.Command("/bin/sh", "-c", windowCmd)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + binDir + ":/usr/bin:/bin",
		"TEST_SENTINEL=SHOULD_NOT_EXPAND",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh -c failed: %v\noutput: %s", err, out)
	}

	gotBytes, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("reading captured task: %v", err)
	}
	if string(gotBytes) != task {
		t.Errorf("captured task mismatch:\ngot:  %q\nwant: %q", string(gotBytes), task)
	}
}
