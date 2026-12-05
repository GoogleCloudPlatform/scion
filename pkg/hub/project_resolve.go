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
	"context"
	"errors"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// resolveProjectByIDOrSlug resolves a project by its UUID (or {uuid}__{slug}
// composite ID) first, falling back to exact slug lookup only when the ID
// lookup returns store.ErrNotFound.
func (s *Server) resolveProjectByIDOrSlug(ctx context.Context, idOrSlug string) (*store.Project, error) {
	id := resolveProjectID(idOrSlug)
	project, err := s.store.GetProject(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		project, err = s.store.GetProjectBySlug(ctx, id)
	}
	return project, err
}
