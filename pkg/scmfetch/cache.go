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

package scmfetch

import (
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

// RefCacheKey returns the canonical cache key for a resolved ref on repo.
// Provider, host, and repo path are lowercased via Repo.Canonical(); ref
// preserves case.
func RefCacheKey(repo scm.Repo, ref, scope string) string {
	if scope == "" {
		scope = AnonScope
	}
	return fmt.Sprintf("ref:%s:%s@%s#%s", repo.Provider, repo.Canonical(), ref, scope)
}

// TreeCacheKey returns the canonical cache key for a tree listing at commitSHA.
// Provider, host, and repo path are lowercased via Repo.Canonical(); subPath
// preserves case.
func TreeCacheKey(repo scm.Repo, commitSHA, subPath, scope string) string {
	if scope == "" {
		scope = AnonScope
	}
	return fmt.Sprintf("tree:%s:%s@%s:%s#%s",
		repo.Provider, repo.Canonical(), commitSHA, strings.Trim(subPath, "/"), scope)
}

// RepoCacheKeyPrefixes returns the key prefixes matching every ref and tree
// cache entry for repo:
//
//	refPrefix  = "ref:{provider}:{canonical}@"
//	treePrefix = "tree:{provider}:{canonical}@"
func RepoCacheKeyPrefixes(repo scm.Repo) (refPrefix, treePrefix string) {
	root := string(repo.Provider) + ":" + repo.Canonical()
	return "ref:" + root + "@", "tree:" + root + "@"
}
