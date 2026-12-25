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

import "github.com/GoogleCloudPlatform/scion/pkg/hub/clireleases"

// Type and constant aliases for pkg/hub/clireleases (zero *Server methods).
const (
	HubSettingSectionCLIReleasesConfig  = clireleases.HubSettingSectionConfig
	HubSettingSectionCLIReleasesCatalog = clireleases.HubSettingSectionCatalog
)

type (
	CLIReleasesConfig      = clireleases.Config
	CLIReleasesCatalog     = clireleases.Catalog
	CLIReleaseRecord       = clireleases.ReleaseRecord
	CLIReleaseAssetRecord  = clireleases.AssetRecord
	CLIReleaseManifest     = clireleases.ManifestResponse
	CLIReleasesAdminStatus = clireleases.AdminStatusResponse
	CLIReleasesService     = clireleases.Service
)
