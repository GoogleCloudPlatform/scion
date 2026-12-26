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

package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestAgentInfo_JSON(t *testing.T) {
	t.Run("canonical round-trip", func(t *testing.T) {
		info := AgentInfo{
			Project:     "my-project",
			ProjectID:   "my-id",
			ProjectPath: "/my/path",
		}
		data, err := json.Marshal(info)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		var m map[string]interface{}
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("Unmarshal back failed: %v", err)
		}

		expected := map[string]string{
			"project":     "my-project",
			"projectId":   "my-id",
			"projectPath": "/my/path",
		}

		for k, v := range expected {
			if m[k] != v {
				t.Errorf("Field %q = %v, want %v", k, m[k], v)
			}
		}

		for _, legacyKey := range []string{"grove", "groveId", "grovePath"} {
			if _, ok := m[legacyKey]; ok {
				t.Errorf("legacy key %q present in marshal output, want absent: %v", legacyKey, m[legacyKey])
			}
		}

		var roundTripped AgentInfo
		if err := json.Unmarshal(data, &roundTripped); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if roundTripped.Project != info.Project || roundTripped.ProjectID != info.ProjectID || roundTripped.ProjectPath != info.ProjectPath {
			t.Errorf("round-trip = %+v, want %+v", roundTripped, info)
		}
	})

	t.Run("unmarshal ignores unknown legacy fields", func(t *testing.T) {
		jsonData := `{
			"id": "agent-1",
			"grove": "legacy-grove",
			"groveId": "legacy-id",
			"grovePath": "/legacy/path"
		}`
		var info AgentInfo
		if err := json.Unmarshal([]byte(jsonData), &info); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if info.Project != "" || info.ProjectID != "" || info.ProjectPath != "" {
			t.Errorf("legacy grove keys were honoured: %+v", info)
		}
	})
}

func TestResolvedSecret_JSON(t *testing.T) {
	t.Run("does not translate a bare legacy grove source", func(t *testing.T) {
		jsonData := `{"name": "MY_SECRET", "source": "grove"}`
		var secret ResolvedSecret
		if err := json.Unmarshal([]byte(jsonData), &secret); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if secret.Source != "grove" {
			t.Errorf("Source = %q, want %q (legacy source value is no longer translated)", secret.Source, "grove")
		}
	})

	t.Run("marshal emits only canonical fields", func(t *testing.T) {
		secret := ResolvedSecret{
			Name:   "MY_SECRET",
			Source: "project",
		}
		data, err := json.Marshal(secret)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}
		if !strings.Contains(string(data), `"source":"project"`) {
			t.Errorf("Marshal output missing source:project: %s", string(data))
		}

		var m map[string]interface{}
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("Unmarshal back failed: %v", err)
		}
		if _, ok := m["grove"]; ok {
			t.Errorf("legacy 'grove' key present in marshal output, want absent: %v", m["grove"])
		}
	})
}

func TestVolumeMountValidate(t *testing.T) {
	tests := []struct {
		name    string
		vol     VolumeMount
		wantErr string
	}{
		{
			name: "valid local volume",
			vol: VolumeMount{
				Source: "/host/path",
				Target: "/container/path",
			},
			wantErr: "",
		},
		{
			name: "valid local volume with explicit type",
			vol: VolumeMount{
				Source: "/host/path",
				Target: "/container/path",
				Type:   "local",
			},
			wantErr: "",
		},
		{
			name: "valid gcs volume",
			vol: VolumeMount{
				Target: "/container/path",
				Type:   "gcs",
				Bucket: "my-bucket",
				Prefix: "some/prefix",
			},
			wantErr: "",
		},
		{
			name: "missing target",
			vol: VolumeMount{
				Source: "/host/path",
			},
			wantErr: "missing required field: target",
		},
		{
			name: "missing source for local volume",
			vol: VolumeMount{
				Target: "/container/path",
			},
			wantErr: "missing required field: source",
		},
		{
			name: "missing source for explicit local type",
			vol: VolumeMount{
				Target: "/container/path",
				Type:   "local",
			},
			wantErr: "missing required field: source",
		},
		{
			name: "valid nfs",
			vol: VolumeMount{
				Source: "/scion-workspaces",
				Target: "/workspace",
				Type:   "nfs",
				Server: "10.0.0.2",
			},
			wantErr: "",
		},
		{
			name: "nfs missing server",
			vol: VolumeMount{
				Source: "/scion-workspaces",
				Target: "/workspace",
				Type:   "nfs",
			},
			wantErr: "missing required field: server",
		},
		{
			name: "nfs missing source",
			vol: VolumeMount{
				Target: "/workspace",
				Type:   "nfs",
				Server: "10.0.0.2",
			},
			wantErr: "missing required field: source",
		},
		{
			name: "invalid type",
			vol: VolumeMount{
				Source: "/host/path",
				Target: "/container/path",
				Type:   "bogus",
			},
			wantErr: "invalid type",
		},
		{
			name: "gcs without bucket",
			vol: VolumeMount{
				Target: "/container/path",
				Type:   "gcs",
			},
			wantErr: "missing required field: bucket",
		},
		// cloudrun-volume tests
		{
			name: "valid cloudrun-volume",
			vol: VolumeMount{
				Target:     "/workspace",
				Type:       "cloudrun-volume",
				VolumeName: "workspace-vol",
			},
			wantErr: "",
		},
		{
			name: "cloudrun-volume missing volume_name",
			vol: VolumeMount{
				Target: "/workspace",
				Type:   "cloudrun-volume",
			},
			wantErr: "missing required field: volume_name",
		},
		// gke-shared-volume tests
		{
			name: "valid gke-shared-volume",
			vol: VolumeMount{
				Target:     "/workspace",
				Type:       "gke-shared-volume",
				VolumeName: "shared-ws",
			},
			wantErr: "",
		},
		{
			name: "gke-shared-volume missing volume_name",
			vol: VolumeMount{
				Target: "/workspace",
				Type:   "gke-shared-volume",
			},
			wantErr: "missing required field: volume_name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.vol.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("Validate() unexpected error: %v", err)
				}
			} else {
				if err == nil {
					t.Errorf("Validate() expected error containing %q, got nil", tt.wantErr)
				} else if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Validate() error = %q, want containing %q", err.Error(), tt.wantErr)
				}
			}
		})
	}
}

func TestVolumeMountValidateOCIImage(t *testing.T) {
	v := VolumeMount{Type: " IMAGE ", Source: "localhost:5000/team/cli:v1", Target: "/opt/cli", ReadOnly: true}
	if !v.IsOCIImage() {
		t.Fatal("padded upper-case OCI type not recognized")
	}
	for _, policy := range []string{"", "Always", "IfNotPresent", "Never"} {
		v.PullPolicy = policy
		if err := v.Validate(); err != nil {
			t.Errorf("pull_policy %q: %v", policy, err)
		}
	}
	v.Type = "local"
	if v.IsOCIImage() || v.Validate() == nil {
		t.Error("local volume accepted an OCI policy")
	}
	v.Type, v.PullPolicy = " local ", ""
	if v.Validate() == nil {
		t.Error("padded local type accepted")
	}
	for _, ref := range []string{
		"myorg/cli:v1",
		"localhost/cli:v1",
		"localhost:5000/team/cli:v1",
		"127.0.0.1:15179/team/cli:v1",
		"MyReg.IO/team/cli:v1",
		"MyReg:5000/cli:v1",
	} {
		vm := VolumeMount{Type: "image", Source: ref, Target: "/opt/cli", ReadOnly: true}
		if err := vm.Validate(); err != nil {
			t.Errorf("VolumeMount{Source: %q}.Validate() = %v, want nil", ref, err)
		}
	}
	for _, ref := range []string{"MyOrg/cli:v1", "UPPER:v1"} {
		vm := VolumeMount{Type: "image", Source: ref, Target: "/opt/cli", ReadOnly: true}
		if err := vm.Validate(); err == nil {
			t.Errorf("VolumeMount{Source: %q}.Validate() = nil, want non-nil error", ref)
		}
	}
}

func TestImageVolumeReadOnlyRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		kind, field     string
		readOnly, valid bool
	}{
		{"image", "", true, true},
		{" IMAGE ", `,"read_only":true`, true, true},
		{"image", `,"read_only":false`, false, false},
		{"image", `,"read_only":null`, false, false},
		{"local", "", false, true},
		{"local", `,"read_only":false`, false, true},
		{"local", `,"read_only":true`, true, true},
	} {
		doc := `{"type":"` + tc.kind + `","source":"cli:v1","target":"/opt/cli"` + tc.field + `}`
		var v, again VolumeMount
		if err := json.Unmarshal([]byte(doc), &v); err != nil || v.ReadOnly != tc.readOnly || (v.Validate() == nil) != tc.valid {
			t.Fatalf("json.Unmarshal(%s) = (%+v, err=%v, validate=%v), want (ReadOnly=%v, valid=%v)", doc, v, err, v.Validate(), tc.readOnly, tc.valid)
		}
		data, err := json.Marshal(v)
		if err != nil || strings.Contains(string(data), "read_only") != (v.IsOCIImage() || v.ReadOnly) {
			t.Fatalf("json.Marshal(%+v) = (%s, err=%v), want read_only=%v", v, data, err, v.IsOCIImage() || v.ReadOnly)
		}
		if err := json.Unmarshal(data, &again); err != nil || v != again {
			t.Fatalf("json.Unmarshal(%s) = (%+v, err=%v), want %+v", data, again, err, v)
		}
		yml, err := yaml.Marshal(v)
		if err != nil || strings.Contains(string(yml), "read_only") != (v.IsOCIImage() || v.ReadOnly) {
			t.Fatalf("yaml.Marshal(%+v) = (%s, err=%v), want read_only=%v", v, yml, err, v.IsOCIImage() || v.ReadOnly)
		}
	}
	var folded VolumeMount
	if err := json.Unmarshal([]byte(`{"TYPE":"image","READ_ONLY":false,"source":"cli","target":"/opt"}`), &folded); err != nil || folded.Validate() == nil {
		t.Fatalf("case-folded false did not reach validation: %+v, %v", folded, err)
	}
	for _, bad := range []string{
		"type: image\nsource: cli:v1\ntarget: /opt/cli\npullPolicy: Always\n",
		"type: image\nsource: cli:v1\ntarget: /opt/cli\nreadOnly: false\n",
	} {
		dec := yaml.NewDecoder(strings.NewReader(bad))
		dec.KnownFields(true)
		var v VolumeMount
		if err := dec.Decode(&v); err == nil {
			t.Fatalf("yaml.Decoder.Decode(%q) with KnownFields(true) = (%+v, nil), want error", bad, v)
		}
	}
}

func TestValidateVolumes(t *testing.T) {
	t.Run("nil slice is valid", func(t *testing.T) {
		if err := ValidateVolumes(nil); err != nil {
			t.Errorf("ValidateVolumes(nil) unexpected error: %v", err)
		}
	})

	t.Run("empty slice is valid", func(t *testing.T) {
		if err := ValidateVolumes([]VolumeMount{}); err != nil {
			t.Errorf("ValidateVolumes([]) unexpected error: %v", err)
		}
	})

	t.Run("all valid volumes", func(t *testing.T) {
		vols := []VolumeMount{
			{Source: "/a", Target: "/b"},
			{Target: "/c", Type: "gcs", Bucket: "bkt"},
		}
		if err := ValidateVolumes(vols); err != nil {
			t.Errorf("ValidateVolumes() unexpected error: %v", err)
		}
	})

	t.Run("error includes index", func(t *testing.T) {
		vols := []VolumeMount{
			{Source: "/a", Target: "/b"},
			{Source: "/c"}, // missing target
		}
		err := ValidateVolumes(vols)
		if err == nil {
			t.Fatal("ValidateVolumes() expected error, got nil")
		}
		if !strings.Contains(err.Error(), "volumes[1]") {
			t.Errorf("ValidateVolumes() error = %q, want containing 'volumes[1]'", err.Error())
		}
	})
}

func TestValidateServices(t *testing.T) {
	tests := []struct {
		name     string
		services []ServiceSpec
		wantErr  string
	}{
		{
			name:     "nil slice is valid",
			services: nil,
			wantErr:  "",
		},
		{
			name:     "empty slice is valid",
			services: []ServiceSpec{},
			wantErr:  "",
		},
		{
			name: "valid service minimal",
			services: []ServiceSpec{
				{Name: "svc1", Command: []string{"sleep", "10"}},
			},
			wantErr: "",
		},
		{
			name: "valid service with all fields",
			services: []ServiceSpec{
				{
					Name:    "chrome-mcp",
					Command: []string{"npx", "@anthropic-ai/chrome-devtools-mcp@latest"},
					Restart: "on-failure",
					Env:     map[string]string{"CHROME_PATH": "/usr/bin/chromium"},
					ReadyCheck: &ReadyCheck{
						Type:    "tcp",
						Target:  "localhost:9222",
						Timeout: "30s",
					},
				},
			},
			wantErr: "",
		},
		{
			name: "valid multiple services",
			services: []ServiceSpec{
				{Name: "svc1", Command: []string{"cmd1"}, Restart: "always"},
				{Name: "svc2", Command: []string{"cmd2"}, Restart: "no"},
			},
			wantErr: "",
		},
		{
			name: "missing name",
			services: []ServiceSpec{
				{Command: []string{"cmd"}},
			},
			wantErr: "missing required field: name",
		},
		{
			name: "missing command",
			services: []ServiceSpec{
				{Name: "svc1"},
			},
			wantErr: "missing required field: command",
		},
		{
			name: "empty command slice",
			services: []ServiceSpec{
				{Name: "svc1", Command: []string{}},
			},
			wantErr: "missing required field: command",
		},
		{
			name: "invalid restart policy",
			services: []ServiceSpec{
				{Name: "svc1", Command: []string{"cmd"}, Restart: "never"},
			},
			wantErr: "invalid restart policy",
		},
		{
			name: "duplicate names",
			services: []ServiceSpec{
				{Name: "svc1", Command: []string{"cmd1"}},
				{Name: "svc1", Command: []string{"cmd2"}},
			},
			wantErr: "duplicate service name",
		},
		{
			name: "invalid ready_check type",
			services: []ServiceSpec{
				{
					Name:    "svc1",
					Command: []string{"cmd"},
					ReadyCheck: &ReadyCheck{
						Type:    "grpc",
						Target:  "localhost:50051",
						Timeout: "10s",
					},
				},
			},
			wantErr: "invalid ready_check type",
		},
		{
			name: "ready_check missing target",
			services: []ServiceSpec{
				{
					Name:    "svc1",
					Command: []string{"cmd"},
					ReadyCheck: &ReadyCheck{
						Type:    "tcp",
						Timeout: "10s",
					},
				},
			},
			wantErr: "ready_check missing required field: target",
		},
		{
			name: "ready_check missing timeout",
			services: []ServiceSpec{
				{
					Name:    "svc1",
					Command: []string{"cmd"},
					ReadyCheck: &ReadyCheck{
						Type:   "http",
						Target: "http://localhost:8080/health",
					},
				},
			},
			wantErr: "ready_check missing required field: timeout",
		},
		{
			name: "valid ready_check types",
			services: []ServiceSpec{
				{
					Name: "svc-tcp", Command: []string{"cmd"},
					ReadyCheck: &ReadyCheck{Type: "tcp", Target: "localhost:8080", Timeout: "5s"},
				},
				{
					Name: "svc-http", Command: []string{"cmd"},
					ReadyCheck: &ReadyCheck{Type: "http", Target: "http://localhost:8080/health", Timeout: "10s"},
				},
				{
					Name: "svc-delay", Command: []string{"cmd"},
					ReadyCheck: &ReadyCheck{Type: "delay", Target: "3s", Timeout: "5s"},
				},
			},
			wantErr: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateServices(tt.services)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("ValidateServices() unexpected error: %v", err)
				}
			} else {
				if err == nil {
					t.Errorf("ValidateServices() expected error containing %q, got nil", tt.wantErr)
				} else if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("ValidateServices() error = %q, want containing %q", err.Error(), tt.wantErr)
				}
			}
		})
	}
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    time.Duration
		wantErr bool
	}{
		{name: "empty unset", input: "", want: 0},
		{name: "zero bare", input: "0", want: 0},
		{name: "zero seconds", input: "0s", want: 0},
		{name: "zero composite", input: "0h0m0s", want: 0},
		{name: "hours", input: "2h", want: 2 * time.Hour},
		{name: "minutes", input: "30m", want: 30 * time.Minute},
		{name: "composite", input: "1h30m", want: 90 * time.Minute},
		{name: "milliseconds", input: "500ms", want: 500 * time.Millisecond},
		{name: "negative minutes", input: "-5m", wantErr: true},
		{name: "negative seconds", input: "-1s", wantErr: true},
		{name: "leading space", input: " 10m", wantErr: true},
		{name: "trailing space", input: "10m ", wantErr: true},
		{name: "both spaces", input: " 10m ", wantErr: true},
		{name: "trailing tab", input: "10m\t", wantErr: true},
		{name: "leading newline", input: "\n10m", wantErr: true},
		{name: "padded zero", input: " 0", wantErr: true},
		{name: "whitespace only spaces", input: "   ", wantErr: true},
		{name: "whitespace only tab", input: "\t", wantErr: true},
		{name: "invalid word", input: "invalid", wantErr: true},
		{name: "invalid alnum", input: "abc123", wantErr: true},
		{name: "missing unit", input: "10", wantErr: true},
		{name: "unsupported unit", input: "1d", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseDuration(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Errorf("ParseDuration(%q) = (%v, nil), want error", tt.input, got)
				}
				if got != 0 {
					t.Errorf("ParseDuration(%q) duration = %v on error, want 0", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseDuration(%q) unexpected error: %v", tt.input, err)
			}
			if got != tt.want {
				t.Errorf("ParseDuration(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestScionConfig_ParseMaxDuration(t *testing.T) {
	tests := []struct {
		name        string
		maxDuration string
		want        time.Duration
		wantErr     bool
	}{
		{"2 hours", "2h", 2 * time.Hour, false},
		{"30 minutes", "30m", 30 * time.Minute, false},
		{"empty", "", 0, false},
		{"zero", "0", 0, false},
		{"zero seconds", "0s", 0, false},
		{"negative", "-5m", 0, true},
		{"leading space", " 5m", 0, true},
		{"trailing space", "5m ", 0, true},
		{"whitespace only", "   ", 0, true},
		{"invalid", "not-a-duration", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &ScionConfig{MaxDuration: tt.maxDuration}
			got, err := c.ParseMaxDuration()
			if tt.wantErr {
				if err == nil {
					t.Errorf("ParseMaxDuration() = (%v, nil), want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMaxDuration() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("ParseMaxDuration() = %v, want %v", got, tt.want)
			}
		})
	}

	var nilCfg *ScionConfig
	if got, err := nilCfg.ParseMaxDuration(); err != nil || got != 0 {
		t.Errorf("(*ScionConfig)(nil).ParseMaxDuration() = (%v, %v), want (0, nil)", got, err)
	}
}

// TestReincarnateEligible covers the design §3.4 Amendment A23 eligibility
// predicate over the modes it distinguishes: clone-per-agent, an explicit
// mount (shared-workspace or hub-managed), empty-per-agent
// (miller79/scion#167), and "none of these". Worktree-per-agent
// and shared-workspace exclusion are layered on top by the Hub caller (see
// ReincarnateEligible's doc comment) and are not this function's concern —
// pkg/hub's handlers_agent_reincarnate_test.go covers those.
func TestReincarnateEligible(t *testing.T) {
	tests := []struct {
		name          string
		hasGitClone   bool
		workspace     string
		emptyPerAgent bool
		want          bool
	}{
		{"clone-per-agent: GitClone set, no Workspace", true, "", false, true},
		{"explicit mount: no GitClone, Workspace set", false, "/mnt/project", false, true},
		{"both set (defensive; GitClone still wins)", true, "/mnt/project", false, true},
		{"empty-per-agent: no GitClone, no Workspace", false, "", true, true},
		{"none of GitClone, Workspace, empty-per-agent", false, "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ReincarnateEligible(tt.hasGitClone, tt.workspace, tt.emptyPerAgent)
			if got != tt.want {
				t.Errorf("ReincarnateEligible(%v, %q, %v) = %v, want %v", tt.hasGitClone, tt.workspace, tt.emptyPerAgent, got, tt.want)
			}
		})
	}
}

// ProvisionedOnly has no omitempty: false is sent explicitly so a client
// merging responses clears a previously seen true (ptone/scion#2929).
func TestAgentInfo_ProvisionedOnlyFalseIsExplicit(t *testing.T) {
	data, err := json.Marshal(AgentInfo{Name: "a"})
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if !strings.Contains(string(data), `"provisionedOnly":false`) {
		t.Errorf("expected explicit provisionedOnly false, got %s", data)
	}
}

// TestIsLocalDiskRuntime pins the shared local-disk runtime allow-list
// (miller79/scion#167) used by the Hub's reincarnate gate and the broker's
// Reprovision guard: everything not listed fails closed.
func TestIsLocalDiskRuntime(t *testing.T) {
	for name, want := range map[string]bool{
		"docker": true, "podman": true, "container": true, "apple": true, " Docker ": true,
		"kubernetes": false, "k8s": false, "cloudrun": false, "cloudrun-sandbox": false,
		"substrate": false, "mock": false, "": false,
	} {
		if got := IsLocalDiskRuntime(name); got != want {
			t.Errorf("IsLocalDiskRuntime(%q) = %v, want %v", name, got, want)
		}
	}
}
