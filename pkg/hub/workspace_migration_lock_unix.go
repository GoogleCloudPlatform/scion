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

//go:build unix

package hub

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/projectfs/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// withProjectWorkspaceMigrationLock holds withWorkspaceProvisionLocks for the
// project's workspace tree on shared backends so concurrent broker/hub
// provisioning cannot interleave with the move or rollback (§1 step 2). On the
// local backend there is no cross-host shared provisioning state directory, so
// section runs directly.
func (s *Server) withProjectWorkspaceMigrationLock(ctx context.Context, project *store.Project, section func(context.Context) error) error {
	if !s.workspaceBackendShared() {
		return section(ctx)
	}
	resolved, err := s.projectWorkspaceResolved(project)
	if err != nil {
		return err
	}
	base, err := resolved.ResolvedHostBase()
	if err != nil {
		return err
	}
	return withWorkspaceProvisionLocks(ctx, migrate.Tree{Base: base, Rel: resolved.RelPath}, section)
}
