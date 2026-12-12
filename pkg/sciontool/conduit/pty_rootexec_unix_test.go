//go:build unix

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

package conduit

import (
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
)

func TestPTYEnv_ScrubsPathWhenRequirePrivilegeDrop(t *testing.T) {
	t.Setenv("PATH", "/tmp/workload-writable:/usr/bin")
	t.Setenv("LANG", "C.UTF-8")

	env := ptyEnv(PTYUser{UID: 1000, GID: 1000, Username: "scion", RequirePrivilegeDrop: true})

	wantPath := "PATH=" + strings.Join(rootexec.SearchPath, ":")
	if !slices.Contains(env, wantPath) {
		t.Errorf("ptyEnv() = %v, want scrubbed %q", env, wantPath)
	}
	for _, kv := range env {
		if strings.Contains(kv, "/tmp/workload-writable") {
			t.Errorf("ptyEnv() leaked workload PATH entry: %q", kv)
		}
	}
	for _, want := range []string{"TERM=xterm-256color", "HOME=/home/scion", "USER=scion", "LOGNAME=scion", "LANG=C.UTF-8"} {
		if !slices.Contains(env, want) {
			t.Errorf("ptyEnv() missing %q in %v", want, env)
		}
	}
}
