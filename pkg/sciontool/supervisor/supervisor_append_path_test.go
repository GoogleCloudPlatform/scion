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

package supervisor

import (
	"testing"
)

func TestChildEnv_ScionAppendPath(t *testing.T) {
	base := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"SCION_EXTRA_PATH=/extra/bin",
		"SCION_APPEND_PATH=/scion-volumes/hello-app/bin",
		"SCION_APP_DIR=/scion-volumes/hello-app",
	}

	env, err := ChildEnv(Config{}, base)
	if err != nil {
		t.Fatalf("ChildEnv: %v", err)
	}

	wantPath := "/extra/bin:/usr/local/bin:/usr/bin:/bin:/scion-volumes/hello-app/bin"
	if got := getEnvVar(env, "PATH"); got != wantPath {
		t.Fatalf("PATH = %q, want %q", got, wantPath)
	}
	if got := getEnvVar(env, "SCION_APPEND_PATH"); got != "" {
		t.Fatalf("SCION_APPEND_PATH was not stripped: %q", got)
	}
	if got := getEnvVar(env, "SCION_APP_DIR"); got != "/scion-volumes/hello-app" {
		t.Fatalf("SCION_APP_DIR = %q, want /scion-volumes/hello-app", got)
	}
}
