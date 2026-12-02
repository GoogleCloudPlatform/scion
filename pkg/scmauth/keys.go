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

// Package scmauth holds the naming convention for SCM credentials stored as
// secrets or environment variables across GitHub, GitLab, Azure DevOps, and
// Bitbucket.
//
// It is a leaf package that imports only pkg/scm and the standard library.
package scmauth

import (
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

// validSecretNameRe matches uppercase env-var-style secret names: [A-Z][A-Z0-9_]*.
var validSecretNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// ValidSecretName reports whether name is a valid uppercase env-var-style
// secret name matching [A-Z][A-Z0-9_]*.
func ValidSecretName(name string) bool {
	return validSecretNameRe.MatchString(name)
}

// NormalizeName uppercases a namespace or repository segment and replaces
// hyphens and dots with underscores, producing a valid env-var-style key
// segment.
func NormalizeName(name string) string {
	s := strings.ToUpper(name)
	s = strings.ReplaceAll(s, "-", "_")
	s = strings.ReplaceAll(s, ".", "_")
	return s
}

// Prefix returns the convention secret prefix for p ("GH_", "GL_", "ADO_",
// "BB_"), or "" for an unknown provider.
func Prefix(p scm.Provider) string {
	switch p {
	case scm.GitHub:
		return "GH_"
	case scm.GitLab:
		return "GL_"
	case scm.AzureDevOps:
		return "ADO_"
	case scm.Bitbucket:
		return "BB_"
	default:
		return ""
	}
}

// DefaultKey returns the generic default token key for p:
//   - GitHub:      "GITHUB_TOKEN"
//   - GitLab:      "GITLAB_TOKEN"
//   - AzureDevOps: "AZURE_DEVOPS_EXT_PAT"
//   - Bitbucket:   "BITBUCKET_TOKEN"
//
// Returns "" for an unknown provider.
func DefaultKey(p scm.Provider) string {
	return p.GitAuth().EnvName
}

// Keys returns the convention credential names for repo, ordered deepest-first
// (full repo key first, walking up ancestors to the top-level namespace):
//   - GitHub acme/api          -> ["GH_ACME__API", "GH_ACME"]
//   - GitLab grp/sub/api       -> ["GL_GRP__SUB__API", "GL_GRP__SUB", "GL_GRP"]
//   - Azure DevOps org/prj/api -> ["ADO_ORG__PRJ__API", "ADO_ORG__PRJ", "ADO_ORG"]
//   - Bitbucket ws/api         -> ["BB_WS__API", "BB_WS"]
//
// A trailing ".git" suffix on the final segment is dropped unless the segment
// is literally ".git". Returns nil if repo.Provider is unknown or repo.Path is
// empty.
func Keys(repo scm.Repo) []string {
	prefix := Prefix(repo.Provider)
	if prefix == "" || len(repo.Path) == 0 {
		return nil
	}
	norm := make([]string, len(repo.Path))
	for i, seg := range repo.Path {
		if i == len(repo.Path)-1 && len(seg) > len(".git") && strings.HasSuffix(strings.ToLower(seg), ".git") {
			seg = seg[:len(seg)-len(".git")]
		}
		norm[i] = NormalizeName(seg)
	}
	out := make([]string, 0, len(norm))
	for depth := len(norm); depth >= 1; depth-- {
		out = append(out, prefix+strings.Join(norm[:depth], "__"))
	}
	return out
}

// LookupConvention checks repo's convention keys in deepest-first order and
// returns the first non-empty value and the key name it was found under. It
// does not consult DefaultKey, allowing callers such as the Hub resolver to
// insert a provider minter between convention keys and DefaultKey.
func LookupConvention(repo scm.Repo, get func(name string) string) (value, name string) {
	if get == nil {
		return "", ""
	}
	for _, key := range Keys(repo) {
		if val := get(key); val != "" {
			return val, key
		}
	}
	return "", ""
}

// Lookup checks repo's convention keys in deepest-first order and then falls
// back to DefaultKey(repo.Provider). It returns the first non-empty value and
// the key name it was found under, or ("", "") if none is set.
func Lookup(repo scm.Repo, get func(name string) string) (value, name string) {
	if val, key := LookupConvention(repo, get); val != "" {
		return val, key
	}
	if get == nil {
		return "", ""
	}
	if def := DefaultKey(repo.Provider); def != "" {
		if val := get(def); val != "" {
			return val, def
		}
	}
	return "", ""
}
