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

//go:build !unix

package runtimebroker

import (
	"context"
	"errors"
	"fmt"
)

// The node-local shared-dir migration hook moves trees with the project
// storage migration's mover (pkg/projectfs/migrate), which builds only on
// unix. The runtime broker never runs on this platform, so the hook does
// nothing here. See shared_dirs_migrate_hook_unix.go.

// startSharedDirsMigrationHook does nothing on this platform.
func (s *Server) startSharedDirsMigrationHook(ctx context.Context) {}

// stopSharedDirsMigrationHook does nothing on this platform.
func (s *Server) stopSharedDirsMigrationHook() {}

// triggerSharedDirsMigrationRetry does nothing on this platform.
func (s *Server) triggerSharedDirsMigrationRetry() {}

// CheckSharedDirInUse always fails closed with errors.ErrUnsupported on this platform.
func (s *Server) CheckSharedDirInUse(ctx context.Context, projectID, name, sourcePath string) ([]SharedDirBoundAgent, error) {
	return nil, fmt.Errorf("shared dir in-use check: %w on this platform", errors.ErrUnsupported)
}
