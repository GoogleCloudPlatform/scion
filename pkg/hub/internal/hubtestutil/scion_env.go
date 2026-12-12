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

package hubtestutil

import (
	"fmt"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

// AmbientScionEnvKeys lists the specific SCION_* environment variables cleared
// once for the whole test binary before any test runs, mirroring
// pkg/config/main_test.go. Tests that need any of these set them with t.Setenv.
var AmbientScionEnvKeys = []string{
	projectkeys.EnvProjectID,
	projectkeys.EnvHubProjectID,
	"SCION_PROJECT_TYPE",
	"SCION_AGENT_ID",
	"SCION_HOST_UID",
	"SCION_CLI_MODE",
	"SCION_HUB_ENDPOINT",
	"SCION_HUB_URL",
}

// AmbientScionEnvPrefixes lists the SCION_* environment variable prefixes
// cleared once for the whole test binary before any test runs. It covers the
// settings env layers stripped by pkg/config/main_test.go (SCION_SERVER_*,
// SCION_SEED_*) as well as SCION_HUB_* container/client env vars, while
// leaving deliberate test opt-in variables (such as SCION_TEST_POSTGRES_URL,
// SCION_TEST_POSTGRES_DSN, SCION_TZ_CHILD, SCION_PERF_BUDGET*, and
// SCION_HUB_TEST_* harness controls) untouched.
var AmbientScionEnvPrefixes = []string{
	"SCION_SERVER_",
	"SCION_SEED_",
	"SCION_HUB_",
}

// AmbientScionEnvExemptPrefixes lists prefixes that are preserved even when
// they match an entry in AmbientScionEnvPrefixes (for example SCION_HUB_TEST_*
// memory-guard and leak-guard harness controls).
var AmbientScionEnvExemptPrefixes = []string{
	"SCION_HUB_TEST_",
}

// ClearAmbientScionEnv unsets ambient SCION_* environment variables (the
// explicit keys in AmbientScionEnvKeys and any variable matching a prefix in
// AmbientScionEnvPrefixes, except those matching AmbientScionEnvExemptPrefixes)
// for the whole test binary so tests running inside an agent container do not
// inherit live container or hub configuration. Deliberate test opt-in variables
// (such as SCION_TEST_POSTGRES_URL, SCION_TEST_POSTGRES_DSN, SCION_TZ_CHILD,
// SCION_PERF_BUDGET*, and SCION_HUB_TEST_* harness controls) are left
// untouched. Call it once from TestMain, before m.Run(): unlike t.Setenv in a
// shared helper it cannot panic for parallel tests. Tests that need any
// cleared variable set it themselves with t.Setenv.
func ClearAmbientScionEnv() {
	for _, k := range AmbientScionEnvKeys {
		if err := os.Unsetenv(k); err != nil {
			fmt.Fprintf(os.Stderr, "ClearAmbientScionEnv: unsetting %s: %v\n", k, err)
			os.Exit(1)
		}
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if hasAnyPrefix(name, AmbientScionEnvExemptPrefixes) {
			continue
		}
		if hasAnyPrefix(name, AmbientScionEnvPrefixes) {
			if err := os.Unsetenv(name); err != nil {
				fmt.Fprintf(os.Stderr, "ClearAmbientScionEnv: unsetting %s: %v\n", name, err)
				os.Exit(1)
			}
		}
	}
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
