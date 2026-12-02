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

package cmd

import (
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// remoteFetchCredential returns the SCM credential the CLI sends when it
// fetches source itself, or an anonymous scmfetch.Credential. For a registered
// SCM folder URL it reads the caller's environment in the same order the Hub
// uses for project credentials: deepest-first provider convention keys (see
// pkg/scmauth), then the provider's default key (e.g. GITHUB_TOKEN,
// GITLAB_TOKEN). Keys are read only for the URL's own provider. Other sources
// (archives, rclone, other hosts) read nothing. Only the variable name is
// logged, never its value.
func remoteFetchCredential(source string) scmfetch.Credential {
	repo, ok := config.SCMRepoForURL(source)
	if !ok {
		return scmfetch.Credential{Scope: scmfetch.AnonScope, Kind: scmfetch.CredAnonymous}
	}
	cred, name := config.EnvSCMCredentialWithName(repo)
	if name != "" {
		util.Debugf("%s: using credential %s for %s", repo.Provider, name, repo.Path.String())
	}
	return cred
}
