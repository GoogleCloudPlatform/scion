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

// Package ghauth holds the naming convention for GitHub credentials stored
// as project secrets. It is a thin GitHub alias over pkg/scmauth.
package ghauth

import (
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
)

// DefaultKey is the generic GitHub credential name, used when no
// repo-specific or owner-level credential is set.
const DefaultKey = "GITHUB_TOKEN"

// NormalizeName uppercases a GitHub owner or repository name and replaces
// hyphens and dots with underscores, producing a valid env-var-style key
// segment.
func NormalizeName(name string) string {
	return scmauth.NormalizeName(name)
}

// RepoKey returns the repo-specific credential name for owner/repo:
// GH_{OWNER}__{REPO}. A trailing ".git" on repo is dropped first, so
// "templates.git" (as in a clone URL) names the same credential as
// "templates"; GitHub repository names cannot end in ".git". A repo named
// exactly ".git" is kept as is rather than reduced to an empty name.
func RepoKey(owner, repo string) string {
	keys := scmauth.Keys(scm.Repo{
		Provider: scm.GitHub,
		Path:     scm.RepoPath{owner, repo},
	})
	return keys[0]
}

// OwnerKey returns the owner-level credential name for owner: GH_{OWNER}.
func OwnerKey(owner string) string {
	keys := scmauth.Keys(scm.Repo{
		Provider: scm.GitHub,
		Path:     scm.RepoPath{owner},
	})
	return keys[0]
}

// Lookup returns the first convention credential set for owner/repo: the
// repo-specific RepoKey, then the owner-level OwnerKey. get returns the value
// stored under a name, or "" if it is unset. Lookup returns the value and the
// name it was found under, or two empty strings when neither is set; it never
// consults DefaultKey, whose place in the cascade differs between callers.
func Lookup(owner, repo string, get func(name string) string) (value, name string) {
	return scmauth.LookupConvention(scm.Repo{
		Provider: scm.GitHub,
		Path:     scm.RepoPath{owner, repo},
	}, get)
}
