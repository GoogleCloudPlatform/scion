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

package hub

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

func koanfFromMap(t *testing.T, m map[string]any) *koanf.Koanf {
	t.Helper()
	k := koanf.New(".")
	if err := k.Load(confmap.Provider(m, "."), nil); err != nil {
		t.Fatalf("load koanf: %v", err)
	}
	return k
}

// --- ProjectDefaultScratchpad() unit tests ---

func TestProjectDefaultScratchpad_AbsentSection(t *testing.T) {
	// No project_defaults section in the cache → compiled default (true).
	fakeStore := newFakeHubSettingStore()
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, _ = ops.Refresh(context.Background())

	if got := ops.ProjectDefaultScratchpad(); !got {
		t.Error("expected true (compiled default) when section is absent, got false")
	}
}

func TestProjectDefaultScratchpad_ExplicitTrue(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("project_defaults", json.RawMessage(`{"default_scratchpad":true}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, _ = ops.Refresh(context.Background())

	if got := ops.ProjectDefaultScratchpad(); !got {
		t.Error("expected true when explicitly set to true, got false")
	}
}

func TestProjectDefaultScratchpad_ExplicitFalse(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("project_defaults", json.RawMessage(`{"default_scratchpad":false}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, _ = ops.Refresh(context.Background())

	if got := ops.ProjectDefaultScratchpad(); got {
		t.Error("expected false when explicitly set to false, got true")
	}
}

func TestProjectDefaultScratchpad_EmptyDoc(t *testing.T) {
	// Section exists in DB but field is omitted → compiled default (true).
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("project_defaults", json.RawMessage(`{}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, _ = ops.Refresh(context.Background())

	if got := ops.ProjectDefaultScratchpad(); !got {
		t.Error("expected true (compiled default) when field is omitted, got false")
	}
}

func TestProjectDefaultScratchpad_InvalidJSON(t *testing.T) {
	// Section exists but contains unparseable JSON → compiled default (true).
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("project_defaults", json.RawMessage(`{invalid`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, _ = ops.Refresh(context.Background())

	if got := ops.ProjectDefaultScratchpad(); !got {
		t.Error("expected true (compiled default) on parse error, got false")
	}
}

// --- defaultProjectSharedDirs() unit tests ---

func TestDefaultProjectSharedDirs_NoOps(t *testing.T) {
	// No OperationalSettings (file/SQLite mode) → compiled default (scratchpad ON).
	srv := &Server{}
	dirs := srv.defaultProjectSharedDirs()
	if len(dirs) != 1 {
		t.Fatalf("expected 1 shared dir, got %d", len(dirs))
	}
	if dirs[0].Name != "scratchpad" {
		t.Errorf("expected name=scratchpad, got %q", dirs[0].Name)
	}
	if dirs[0].ReadOnly {
		t.Error("expected ReadOnly=false")
	}
	if dirs[0].InWorkspace {
		t.Error("expected InWorkspace=false")
	}
}

func TestDefaultProjectSharedDirs_Enabled(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("project_defaults", json.RawMessage(`{"default_scratchpad":true}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, _ = ops.Refresh(context.Background())

	srv := &Server{}
	srv.operationalSettings.Store(ops)

	dirs := srv.defaultProjectSharedDirs()
	if len(dirs) != 1 || dirs[0].Name != "scratchpad" {
		t.Errorf("expected [scratchpad], got %v", dirs)
	}
}

func TestDefaultProjectSharedDirs_Disabled(t *testing.T) {
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("project_defaults", json.RawMessage(`{"default_scratchpad":false}`))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, _ = ops.Refresh(context.Background())

	srv := &Server{}
	srv.operationalSettings.Store(ops)

	dirs := srv.defaultProjectSharedDirs()
	if dirs != nil {
		t.Errorf("expected nil when disabled, got %v", dirs)
	}
}

func TestDefaultProjectSharedDirs_SharedDirSpec(t *testing.T) {
	// Verify the returned SharedDir matches the design spec exactly.
	srv := &Server{}
	dirs := srv.defaultProjectSharedDirs()
	expected := api.SharedDir{Name: "scratchpad", ReadOnly: false, InWorkspace: false}
	if len(dirs) != 1 || dirs[0] != expected {
		t.Errorf("expected %+v, got %+v", expected, dirs)
	}
}

func TestProjectDefaultScratchpad_KubernetesStorageAwareness(t *testing.T) {
	k8sNoStorage := map[string]any{
		"active_profile": "default",
		"profiles": map[string]any{
			"default": map[string]any{"runtime": "kubernetes"},
		},
		"runtimes": map[string]any{
			"kubernetes": map[string]any{"type": "kubernetes", "namespace": "scion-system"},
		},
	}

	t.Run("k8s without nfs or storage class disables default scratchpad", func(t *testing.T) {
		ops := NewOperationalSettings(newFakeHubSettingStore(), koanfFromMap(t, k8sNoStorage), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		if got := ops.ProjectDefaultScratchpad(); got {
			t.Fatal("expected false for k8s without NFS or shared_dir_storage_class")
		}
		srv := &Server{}
		srv.operationalSettings.Store(ops)
		if dirs := srv.defaultProjectSharedDirs(); dirs != nil {
			t.Fatalf("expected nil defaultProjectSharedDirs, got %v", dirs)
		}
	})

	t.Run("k8s with runtime shared_dir_storage_class enables default scratchpad", func(t *testing.T) {
		m := map[string]any{
			"active_profile": "default",
			"profiles":       map[string]any{"default": map[string]any{"runtime": "kubernetes"}},
			"runtimes": map[string]any{
				"kubernetes": map[string]any{"type": "kubernetes", "shared_dir_storage_class": "standard-rwx"},
			},
		}
		ops := NewOperationalSettings(newFakeHubSettingStore(), koanfFromMap(t, m), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		if got := ops.ProjectDefaultScratchpad(); !got {
			t.Fatal("expected true when runtimes.kubernetes.shared_dir_storage_class is set")
		}
	})

	t.Run("k8s with profile shared_dir_storage_class enables default scratchpad", func(t *testing.T) {
		m := map[string]any{
			"active_profile": "default",
			"profiles":       map[string]any{"default": map[string]any{"runtime": "kubernetes", "shared_dir_storage_class": "filestore-rwx"}},
			"runtimes":       map[string]any{"kubernetes": map[string]any{"type": "kubernetes"}},
		}
		ops := NewOperationalSettings(newFakeHubSettingStore(), koanfFromMap(t, m), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		if got := ops.ProjectDefaultScratchpad(); !got {
			t.Fatal("expected true when profiles.default.shared_dir_storage_class is set")
		}
	})

	t.Run("k8s with server NFS project storage enables default scratchpad", func(t *testing.T) {
		ops := NewOperationalSettings(newFakeHubSettingStore(), koanfFromMap(t, k8sNoStorage), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		srv := &Server{
			config: ServerConfig{
				ProjectStorageConfig: &config.V1ProjectStorageConfig{Backend: config.WorkspaceStorageBackendNFS},
			},
		}
		srv.operationalSettings.Store(ops)
		if !srv.defaultScratchpadEnabled() {
			t.Fatal("expected true when server.project_storage backend is nfs")
		}
		if dirs := srv.defaultProjectSharedDirs(); len(dirs) != 1 || dirs[0].Name != "scratchpad" {
			t.Fatalf("expected [scratchpad], got %v", dirs)
		}
	})

	t.Run("k8s with LegacySharedDirsLocal still disables default scratchpad", func(t *testing.T) {
		ops := NewOperationalSettings(newFakeHubSettingStore(), koanfFromMap(t, k8sNoStorage), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		srv := &Server{
			config: ServerConfig{
				ProjectStorageConfig: &config.V1ProjectStorageConfig{
					Backend:               config.WorkspaceStorageBackendGKESharedVolume,
					LegacySharedDirsLocal: true,
				},
			},
		}
		srv.operationalSettings.Store(ops)
		if srv.defaultScratchpadEnabled() {
			t.Fatal("expected false when LegacySharedDirsLocal keeps shared dirs on per-dir claims without storage class")
		}
	})

	t.Run("k8s with explicit DB override true stays enabled", func(t *testing.T) {
		fakeStore := newFakeHubSettingStore()
		fakeStore.seed("project_defaults", json.RawMessage(`{"default_scratchpad":true}`))
		ops := NewOperationalSettings(fakeStore, koanfFromMap(t, k8sNoStorage), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		srv := &Server{}
		srv.operationalSettings.Store(ops)
		if !srv.defaultScratchpadEnabled() {
			t.Fatal("expected explicit default_scratchpad=true to win over k8s auto-default")
		}
	})

	t.Run("k8s with cleared DB override reverts to false", func(t *testing.T) {
		fakeStore := newFakeHubSettingStore()
		fakeStore.seed("project_defaults", json.RawMessage(`{}`))
		ops := NewOperationalSettings(fakeStore, koanfFromMap(t, k8sNoStorage), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		srv := &Server{}
		srv.operationalSettings.Store(ops)
		if srv.defaultScratchpadEnabled() {
			t.Fatal("expected cleared project_defaults ({}) to fall back to k8s runtime-aware default (false)")
		}
	})

	t.Run("k8s DB runtimes adding shared_dir_storage_class dynamically enables default", func(t *testing.T) {
		fakeStore := newFakeHubSettingStore()
		fakeStore.seed("runtimes", json.RawMessage(`{"kubernetes":{"type":"kubernetes","shared_dir_storage_class":"rwx-dynamic"}}`))
		ops := NewOperationalSettings(fakeStore, koanfFromMap(t, k8sNoStorage), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		if got := ops.ProjectDefaultScratchpad(); !got {
			t.Fatal("expected true when DB runtimes section supplies shared_dir_storage_class")
		}
	})

	t.Run("docker active profile keeps default scratchpad enabled", func(t *testing.T) {
		m := map[string]any{
			"active_profile": "local",
			"profiles":       map[string]any{"local": map[string]any{"runtime": "docker"}},
			"runtimes":       map[string]any{"docker": map[string]any{"type": "docker"}},
		}
		ops := NewOperationalSettings(newFakeHubSettingStore(), koanfFromMap(t, m), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		if got := ops.ProjectDefaultScratchpad(); !got {
			t.Fatal("expected true for docker runtime")
		}
	})

	t.Run("flat k8s broker instances without storage class disable default scratchpad", func(t *testing.T) {
		srv := &Server{
			config: ServerConfig{
				StartupServerSettings: &config.V1ServerConfig{
					Broker: &config.V1BrokerConfig{
						Instances: []config.V1RuntimeBrokerInstanceConfig{
							{Key: "k8s-1", Name: "k8s-1", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "kubernetes"}},
						},
					},
				},
			},
		}
		if srv.defaultScratchpadEnabled() {
			t.Fatal("expected false when all flat broker instances are k8s without shared_dir_storage_class")
		}

		srv.config.StartupServerSettings.Broker.Instances[0].RuntimeTarget.SharedDirStorageClass = "standard-rwx"
		if !srv.defaultScratchpadEnabled() {
			t.Fatal("expected true when flat k8s broker instance sets shared_dir_storage_class")
		}
	})

	t.Run("flat broker instance with nil RuntimeTarget does not panic", func(t *testing.T) {
		srv := &Server{
			config: ServerConfig{
				StartupServerSettings: &config.V1ServerConfig{
					Broker: &config.V1BrokerConfig{
						Instances: []config.V1RuntimeBrokerInstanceConfig{
							{Key: "incomplete-1", Name: "incomplete-1", RuntimeTarget: nil},
						},
					},
				},
			},
		}
		if !srv.defaultScratchpadEnabled() {
			t.Fatal("expected conservative true when a flat broker instance has nil RuntimeTarget")
		}
	})

	t.Run("authoritative local ProjectStorageConfig overrides stale bootstrap nfs", func(t *testing.T) {
		m := map[string]any{
			"active_profile": "default",
			"profiles":       map[string]any{"default": map[string]any{"runtime": "kubernetes"}},
			"runtimes":       map[string]any{"kubernetes": map[string]any{"type": "kubernetes"}},
			"server": map[string]any{
				"project_storage": map[string]any{"backend": "nfs"},
			},
		}
		ops := NewOperationalSettings(newFakeHubSettingStore(), koanfFromMap(t, m), emptyKoanf())
		_, _ = ops.Refresh(context.Background())

		srv := &Server{
			config: ServerConfig{
				ProjectStorageConfig: &config.V1ProjectStorageConfig{
					Backend: config.WorkspaceStorageBackendLocal,
				},
			},
		}
		srv.operationalSettings.Store(ops)
		if srv.defaultScratchpadEnabled() {
			t.Fatal("expected authoritative Layer-0 local ProjectStorageConfig to override stale bootstrap nfs")
		}
	})

	t.Run("bootstrap null or non-boolean default_scratchpad does not act as explicit false", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			val  any
			want bool
		}{
			{name: "null falls back to docker default true", val: nil, want: true},
			{name: "invalid string falls back to docker default true", val: "maybe", want: true},
			{name: "string false parses as explicit false", val: "false", want: false},
			{name: "string true parses as explicit true", val: "true", want: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := map[string]any{
					"active_profile": "local",
					"profiles":       map[string]any{"local": map[string]any{"runtime": "docker"}},
					"runtimes":       map[string]any{"docker": map[string]any{"type": "docker"}},
					"project_defaults": map[string]any{
						"default_scratchpad": tc.val,
					},
				}
				ops := NewOperationalSettings(newFakeHubSettingStore(), koanfFromMap(t, m), emptyKoanf())
				_, _ = ops.Refresh(context.Background())
				if got := ops.ProjectDefaultScratchpad(); got != tc.want {
					t.Fatalf("val=%v: got %v, want %v", tc.val, got, tc.want)
				}
			})
		}
	})
}
