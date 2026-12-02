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

package harness

import (
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var (
	canonicalHarnessOnce sync.Once
	canonicalHarnessMap  map[string]string
)

// harnessAliases maps legacy or shorthand names to their canonical registered
// harness name.
var harnessAliases = map[string]string{
	"gemini": "gemini-cli",
}

func init() {
	store.RegisterCanonicalHarnessNameFunc(CanonicalName)
}

func buildCanonicalHarnessMap() map[string]string {
	names := AllHarnessNames()
	m := make(map[string]string, len(names)+len(harnessAliases)+2)
	for _, n := range names {
		lower := strings.ToLower(strings.TrimSpace(n))
		if lower != "" {
			m[lower] = n
		}
	}
	// Non-embedded built-in harnesses.
	m["generic"] = "generic"
	m[strings.ToLower(config.ShellHarnessConfigName)] = config.ShellHarnessConfigName
	for alias, target := range harnessAliases {
		m[alias] = target
	}
	return m
}

// CanonicalName normalizes a known harness name (case-insensitively, ignoring
// surrounding whitespace) to its canonical identifier, or returns "" when name
// does not match any registered or built-in harness.
//
// The set of recognized harnesses is derived from AllHarnessNames() (the
// embedded harnesses/ registry) plus the non-embedded built-ins ("generic",
// config.ShellHarnessConfigName) and legacy aliases ("gemini" -> "gemini-cli").
func CanonicalName(name string) string {
	canonicalHarnessOnce.Do(func() {
		canonicalHarnessMap = buildCanonicalHarnessMap()
	})
	return canonicalHarnessMap[strings.ToLower(strings.TrimSpace(name))]
}
