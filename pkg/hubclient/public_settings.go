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

package hubclient

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

const publicSettingsPath = "/api/v1/settings/public"

// PublicUploadLimits mirrors hub.PublicUploadLimits from GET /api/v1/settings/public.
type PublicUploadLimits struct {
	MaxAttachmentSize    int64 `json:"maxAttachmentSize"`
	MaxWorkspaceFileSize int64 `json:"maxWorkspaceFileSize"`
}

// PublicSettings holds the subset of GET /api/v1/settings/public fields
// consumed by Go clients.
type PublicSettings struct {
	Uploads *PublicUploadLimits `json:"uploads,omitempty"`
}

// PublicSettingsReader fetches non-sensitive server settings from the hub
// (GET /api/v1/settings/public). The hub client implements it; callers
// type-assert a Client to it.
type PublicSettingsReader interface {
	PublicSettings(ctx context.Context) (*PublicSettings, error)
}

// PublicSettings implements PublicSettingsReader.
func (c *client) PublicSettings(ctx context.Context) (*PublicSettings, error) {
	resp, err := c.get(ctx, publicSettingsPath, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[PublicSettings](resp)
}
