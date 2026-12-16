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

package hub

import (
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// normalizeCloneURLLabel preserves explicit clone URL overrides while still
// normalizing schemeless git remotes stored in project labels. The logic lives
// in util.NormalizeCloneURL so the CLI reports exactly the URL the Hub uses.
func normalizeCloneURLLabel(cloneURL string) string {
	return util.NormalizeCloneURL(cloneURL)
}

func resolveCloneURL(override, gitRemote string) string {
	return util.ResolveCloneURL(override, gitRemote)
}

// checkHubProjectCloneURL validates cloneURL against both the transport gate
// (provision.CheckHostCloneURL) and the optional operator clone-host allow-list
// (config.CheckCloneHostAllowed). Used by every Hub path that sets, clones,
// fetches, pulls, or probes a project's clone URL.
func checkHubProjectCloneURL(cloneURL string, allowedCloneHosts []string) error {
	if err := provision.CheckHostCloneURL(cloneURL); err != nil {
		return err
	}
	return config.CheckCloneHostAllowed(cloneURL, allowedCloneHosts)
}
