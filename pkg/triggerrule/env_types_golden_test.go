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

package triggerrule_test

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/stretchr/testify/require"
)

var updateTriggerGoldens = flag.Bool("update-trigger-goldens", false, "append new version entries to triggerrule env_types_versions.golden.json")

type triggerEnvGoldenDecl struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type triggerEnvGoldenType struct {
	Name   string            `json:"name"`
	Fields map[string]string `json:"fields"`
}

type triggerEnvGoldenEntry struct {
	EnvName      string                 `json:"env_name"`
	Version      int                    `json:"version"`
	Declarations []triggerEnvGoldenDecl `json:"declarations"`
	Types        []triggerEnvGoldenType `json:"types"`
}

func triggerEnvGoldenEntryFor(env celengine.Environment) triggerEnvGoldenEntry {
	decls := make([]triggerEnvGoldenDecl, 0, len(env.Variables))
	for _, v := range env.Variables {
		decls = append(decls, triggerEnvGoldenDecl{Name: v.Name, Type: v.Type.String()})
	}
	types := make([]triggerEnvGoldenType, 0, len(env.Types))
	for _, td := range env.Types {
		fields := make(map[string]string, len(td.Fields))
		for k, ft := range td.Fields {
			fields[k] = ft.String()
		}
		types = append(types, triggerEnvGoldenType{Name: td.Name, Fields: fields})
	}
	return triggerEnvGoldenEntry{
		EnvName:      env.Name,
		Version:      env.Version,
		Declarations: decls,
		Types:        types,
	}
}

// TestTriggerEnvTypesVersionGolden enforces R4 Amendment A1 §A1.2, A2 §A2.2,
// and #11882 G2: the trigger env-types golden is APPEND-ONLY keyed by
// "<env_name>@v<version>" across both triggerrule.Env() and triggerrule.AgentEnv().
// Any change to an environment's declarations or types without bumping its
// version fails both normal and update runs.
func TestTriggerEnvTypesVersionGolden(t *testing.T) {
	path := filepath.Join("testdata", "env_types_versions.golden.json")
	stored := map[string]triggerEnvGoldenEntry{}
	if data, err := os.ReadFile(path); err == nil {
		require.NoError(t, json.Unmarshal(data, &stored))
	} else if !os.IsNotExist(err) {
		require.NoError(t, err)
	}

	updated := false
	for _, env := range []celengine.Environment{triggerrule.Env(), triggerrule.AgentEnv()} {
		cur := triggerEnvGoldenEntryFor(env)
		key := fmt.Sprintf("%s@v%d", cur.EnvName, cur.Version)
		if existing, exists := stored[key]; exists {
			wantJSON, err := json.MarshalIndent(existing, "", "  ")
			require.NoError(t, err)
			gotJSON, err := json.MarshalIndent(cur, "", "  ")
			require.NoError(t, err)
			require.Equal(t, string(wantJSON), string(gotJSON),
				"trigger env %s changed without bumping version (append-only golden)", key)
			continue
		}
		if !*updateTriggerGoldens {
			t.Fatalf("missing entry %q in %s; run with -update-trigger-goldens to append", key, path)
		}
		stored[key] = cur
		updated = true
	}

	if updated {
		out, err := json.MarshalIndent(stored, "", "  ")
		require.NoError(t, err)
		out = append(out, '\n')
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, out, 0o644))
	}
}
