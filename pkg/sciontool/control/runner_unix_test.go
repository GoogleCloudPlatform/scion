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

package control

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
)

func TestNewLocalRunner_PrivilegeDropMatrix(t *testing.T) {
	const w = 4242
	if os.Getuid() == w {
		t.Skip("test process uid collides with workload uid used here")
	}
	runningAsRoot := os.Getuid() == 0

	tests := []struct {
		name     string
		uid, gid int
		wantDrop bool
	}{
		{name: "both positive", uid: w, gid: w, wantDrop: true},
		{name: "min positive boundary", uid: 1, gid: 1, wantDrop: true},
		{name: "both zero", uid: 0, gid: 0, wantDrop: false},
		{name: "uid positive gid zero", uid: w, gid: 0, wantDrop: false},
		{name: "uid zero gid positive", uid: 0, gid: w, wantDrop: false},
		{name: "uid negative gid positive", uid: -1, gid: w, wantDrop: false},
		{name: "uid positive gid negative", uid: w, gid: -1, wantDrop: false},
		{name: "both negative", uid: -1, gid: -1, wantDrop: false},
		{name: "uid negative gid zero", uid: -1, gid: 0, wantDrop: false},
		{name: "uid zero gid negative", uid: 0, gid: -1, wantDrop: false},
	}

	for _, tt := range tests {
		t.Run(tt.name+"/enforced", func(t *testing.T) {
			run := NewLocalRunner(tt.uid, tt.gid, "", true)
			// Empty argv is checked immediately after the privilege-drop gate,
			// so drop=true reaches "empty argv" while drop=false fails closed
			// with errNoPrivilegeDrop.
			_, err := run.Run(context.Background(), nil, nil)
			if tt.wantDrop {
				if errors.Is(err, errNoPrivilegeDrop) {
					t.Fatalf("NewLocalRunner(%d, %d, enforced) returned errNoPrivilegeDrop; want drop allowed", tt.uid, tt.gid)
				}
				if err == nil || !strings.Contains(err.Error(), "empty argv") {
					t.Fatalf("NewLocalRunner(%d, %d, enforced) err = %v, want empty argv error", tt.uid, tt.gid, err)
				}
			} else {
				if !errors.Is(err, errNoPrivilegeDrop) {
					t.Fatalf("NewLocalRunner(%d, %d, enforced) err = %v, want errNoPrivilegeDrop", tt.uid, tt.gid, err)
				}
			}
		})

		t.Run(tt.name+"/unenforced", func(t *testing.T) {
			run := NewLocalRunner(tt.uid, tt.gid, "", false)
			out, err := run.Run(context.Background(), []string{"/bin/echo", "ok"}, nil)
			if !tt.wantDrop {
				if err != nil {
					t.Fatalf("NewLocalRunner(%d, %d, unenforced) unexpected err = %v (should not set Credential)", tt.uid, tt.gid, err)
				}
				if strings.TrimSpace(out) != "ok" {
					t.Fatalf("NewLocalRunner(%d, %d, unenforced) out = %q, want %q", tt.uid, tt.gid, out, "ok")
				}
				return
			}
			// wantDrop: non-root cannot setuid/setgid via Credential so the
			// command fails to start; root succeeds under the target uid.
			if !runningAsRoot {
				if err == nil || !strings.Contains(err.Error(), "could not run") {
					t.Fatalf("NewLocalRunner(%d, %d, unenforced) as non-root err = %v, want could not run (Credential set)", tt.uid, tt.gid, err)
				}
			} else if err != nil {
				t.Fatalf("NewLocalRunner(%d, %d, unenforced) as root unexpected err = %v", tt.uid, tt.gid, err)
			}
		})
	}
}

func TestRunnerEnv_ScrubsPathWhenPrivilegeDropRequired(t *testing.T) {
	t.Setenv("PATH", "/tmp/attacker:/usr/bin")
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("SCION_SECRET", "do-not-leak")

	env := runnerEnv("scion", true)
	var gotPath, gotLang, gotHome string
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "PATH="):
			gotPath = strings.TrimPrefix(kv, "PATH=")
		case strings.HasPrefix(kv, "LANG="):
			gotLang = strings.TrimPrefix(kv, "LANG=")
		case strings.HasPrefix(kv, "HOME="):
			gotHome = strings.TrimPrefix(kv, "HOME=")
		case strings.HasPrefix(kv, "SCION_SECRET="):
			t.Errorf("credential leaked into runnerEnv: %s", kv)
		}
	}
	wantPath := strings.Join(rootexec.SearchPath, ":")
	if gotPath != wantPath {
		t.Errorf("PATH = %q, want %q", gotPath, wantPath)
	}
	if gotLang != "C.UTF-8" {
		t.Errorf("LANG = %q, want C.UTF-8", gotLang)
	}
	if gotHome != "/home/scion" {
		t.Errorf("HOME = %q, want /home/scion", gotHome)
	}
}
