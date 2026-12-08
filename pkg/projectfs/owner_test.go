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

package projectfs

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
)

// A shared Layout's UID and GID travel only with the workspace and
// shared-dir Mounts it resolves (the leaves agents use), never with the
// project root, the project configuration or an agent root.
func TestResolvedOwner(t *testing.T) {
	l := Layout{Backend: BackendNFS, HostBase: "/mnt/share-1", UID: 1000, GID: 1001}
	const id = "4f1d2c3b-5a69-4e70-8b91-a2b3c4d5e6f7"
	want := shareddirs.Owner{UID: 1000, GID: 1001}

	sd, err := l.Resolve(Project{ID: id}, "", SharedDirMount(api.SharedDir{Name: "scratchpad"}, "/workspace"))
	if err != nil {
		t.Fatal(err)
	}
	if got := sd.Owner(); got != want {
		t.Errorf("shared dir owner = %+v, want %+v", got, want)
	}
	ws, err := l.Resolve(Project{ID: id}, "", WorkspaceMount(ModeSharedPlain, ""))
	if err != nil {
		t.Fatal(err)
	}
	if got := ws.Owner(); got != want {
		t.Errorf("workspace owner = %+v, want %+v", got, want)
	}

	pr, err := l.ProjectRoot(id)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := l.ProjectConfig(id)
	if err != nil {
		t.Fatal(err)
	}
	ar, err := l.AgentRoot(id, "worker")
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]Resolved{"ProjectRoot": pr, "ProjectConfig": cfg, "AgentRoot": ar} {
		if got := r.Owner(); got != (shareddirs.Owner{}) {
			t.Errorf("%s owner = %+v, want the zero Owner", name, got)
		}
	}
}

func TestLayoutLeafOwner_DefaultsUnsetNFSAndPreservesConfigured(t *testing.T) {
	const id = "4f1d2c3b-5a69-4e70-8b91-a2b3c4d5e6f7"
	cases := []struct {
		name   string
		layout Layout
		want   shareddirs.Owner
	}{
		{
			name:   "nfs unset uid and gid default to 1000",
			layout: Layout{Backend: BackendNFS, HostBase: "/mnt/share-1"},
			want:   shareddirs.Owner{UID: DefaultLeafOwnerID, GID: DefaultLeafOwnerID},
		},
		{
			name:   "nfs unset uid with configured gid",
			layout: Layout{Backend: BackendNFS, HostBase: "/mnt/share-1", GID: 2001},
			want:   shareddirs.Owner{UID: DefaultLeafOwnerID, GID: 2001},
		},
		{
			name:   "nfs configured uid with unset gid",
			layout: Layout{Backend: BackendNFS, HostBase: "/mnt/share-1", UID: 2000},
			want:   shareddirs.Owner{UID: 2000, GID: DefaultLeafOwnerID},
		},
		{
			name:   "nfs configured uid and gid preserved",
			layout: Layout{Backend: BackendNFS, HostBase: "/mnt/share-1", UID: 2000, GID: 2001},
			want:   shareddirs.Owner{UID: 2000, GID: 2001},
		},
		{
			name:   "cloudrun-volume unset stays zero",
			layout: Layout{Backend: BackendCloudRunVolume, HostBase: "/mnt/vol"},
			want:   shareddirs.Owner{},
		},
		{
			name:   "gke-shared-volume unset stays zero",
			layout: Layout{Backend: BackendGKESharedVolume, HostBase: "/mnt/vol"},
			want:   shareddirs.Owner{},
		},
		{
			name:   "local unset stays zero",
			layout: Layout{Backend: BackendLocal, HostBase: "/tmp/scion"},
			want:   shareddirs.Owner{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.layout.LeafOwner(); got != tc.want {
				t.Errorf("LeafOwner() = %+v, want %+v", got, tc.want)
			}
			if !tc.layout.Backend.Shared() {
				return
			}
			sd, err := tc.layout.Resolve(Project{ID: id}, "", SharedDirMount(api.SharedDir{Name: "scratchpad"}, "/workspace"))
			if err != nil {
				t.Fatal(err)
			}
			if got := sd.Owner(); got != tc.want {
				t.Errorf("shared dir Resolved.Owner() = %+v, want %+v", got, tc.want)
			}
			ws, err := tc.layout.Resolve(Project{ID: id}, "", WorkspaceMount(ModeSharedPlain, ""))
			if err != nil {
				t.Fatal(err)
			}
			if got := ws.Owner(); got != tc.want {
				t.Errorf("workspace Resolved.Owner() = %+v, want %+v", got, tc.want)
			}
			// Trust directories must keep the zero Owner even on NFS with unset uid/gid.
			pr, err := tc.layout.ProjectRoot(id)
			if err != nil {
				t.Fatal(err)
			}
			if got := pr.Owner(); got != (shareddirs.Owner{}) {
				t.Errorf("ProjectRoot.Owner() = %+v, want zero", got)
			}
		})
	}
}
