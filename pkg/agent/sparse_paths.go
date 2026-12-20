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

package agent

import (
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// sparsePathsInput carries the sparse_paths values in effect for a start.
type sparsePathsInput struct {
	// Template is sparse_paths from the agent's merged template/agent config.
	// It wins over Profile.
	Template []string
	// Profile is sparse_paths from the agent's settings profile or flat
	// instance agent_defaults.
	Profile []string
	// ProfileSource names the settings key Profile came from, for errors.
	ProfileSource string
}

// applySparsePaths applies the effective sparse_paths to a per-agent clone
// start. Precedence is:
//  1. Template/agent config sparse_paths (when non-empty)
//  2. Profile / flat instance agent_defaults sparse_paths (when non-empty)
//  3. Request GitClone.SparsePaths (when non-empty)
//
// When any source is non-empty, all entries are strictly validated, trailing
// slashes trimmed, and deduplicated via api.NormalizeSparsePaths; an invalid
// entry fails the start with an error naming its source. On success, a copy
// of gc with SparsePaths set is returned and env[api.EnvGitSparsePaths] is set
// to the JSON-encoded normalized paths so the in-container clone (sciontool
// init) performs a cone-mode sparse checkout. gc itself is never modified.
// A nil gc (no per-agent clone) returns nil and leaves env untouched.
func applySparsePaths(gc *api.GitCloneConfig, env map[string]string, in sparsePathsInput) (*api.GitCloneConfig, error) {
	if gc == nil {
		if env != nil {
			delete(env, api.EnvGitSparsePaths)
		}
		return nil, nil
	}

	var (
		raw    []string
		source string
	)
	switch {
	case len(in.Template) > 0:
		raw, source = in.Template, "sparse_paths in the agent or template config"
	case len(in.Profile) > 0:
		raw, source = in.Profile, "settings "+in.ProfileSource
	case len(gc.SparsePaths) > 0:
		raw, source = gc.SparsePaths, "gitClone.sparsePaths"
	default:
		if env != nil {
			delete(env, api.EnvGitSparsePaths)
		}
		return gc, nil
	}

	norm, err := api.NormalizeSparsePaths(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	encoded, err := api.EncodeSparsePathsEnv(norm)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}

	out := *gc
	out.SparsePaths = norm
	if env != nil {
		env[api.EnvGitSparsePaths] = encoded
	}
	return &out, nil
}
