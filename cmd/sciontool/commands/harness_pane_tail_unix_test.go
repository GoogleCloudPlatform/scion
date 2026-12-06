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

//go:build unix

package commands

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
)

func TestBuildCaptureHarnessPaneCmd_PrivilegeDropMatrix(t *testing.T) {
	if _, err := rootexec.Resolve("tmux"); err != nil {
		t.Skipf("tmux not in trusted rootexec dirs: %v", err)
	}

	tests := []struct {
		name     string
		uid, gid int
		wantDrop bool
	}{
		{name: "both positive", uid: 1000, gid: 1001, wantDrop: true},
		{name: "min positive boundary", uid: 1, gid: 1, wantDrop: true},
		{name: "both zero", uid: 0, gid: 0, wantDrop: false},
		{name: "uid zero gid positive", uid: 0, gid: 1000, wantDrop: false},
		{name: "uid positive gid zero", uid: 1000, gid: 0, wantDrop: false},
		{name: "uid negative gid positive", uid: -1, gid: 1000, wantDrop: false},
		{name: "uid positive gid negative", uid: 1000, gid: -1, wantDrop: false},
		{name: "both negative", uid: -1, gid: -1, wantDrop: false},
		{name: "uid negative gid zero", uid: -1, gid: 0, wantDrop: false},
		{name: "uid zero gid negative", uid: 0, gid: -1, wantDrop: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, err := buildCaptureHarnessPaneCmd(context.Background(), tt.uid, tt.gid, harnessPaneCaptureLines)
			if err != nil {
				t.Fatalf("buildCaptureHarnessPaneCmd(%d, %d): %v", tt.uid, tt.gid, err)
			}
			if tt.wantDrop {
				if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil {
					t.Fatalf("expected SysProcAttr.Credential for uid=%d gid=%d, got %+v", tt.uid, tt.gid, cmd.SysProcAttr)
				}
				if cmd.SysProcAttr.Credential.Uid != uint32(tt.uid) {
					t.Errorf("Credential.Uid = %d, want %d", cmd.SysProcAttr.Credential.Uid, tt.uid)
				}
				if cmd.SysProcAttr.Credential.Gid != uint32(tt.gid) {
					t.Errorf("Credential.Gid = %d, want %d", cmd.SysProcAttr.Credential.Gid, tt.gid)
				}
			} else if cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
				t.Fatalf("expected nil Credential for uid=%d gid=%d, got %+v", tt.uid, tt.gid, cmd.SysProcAttr.Credential)
			}
		})
	}
}
