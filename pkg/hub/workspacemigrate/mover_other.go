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

package workspacemigrate

import (
	"context"
	"errors"
	"fmt"
)

// OSMover fails closed on non-Unix platforms (hub workspace moves are Unix-only).
type OSMover struct{}

func (OSMover) DirExists(string) (bool, error) {
	return false, fmt.Errorf("workspace migration mover: %w on this platform", errors.ErrUnsupported)
}

func (OSMover) SameFilesystem(string, string) (bool, error) {
	return false, fmt.Errorf("workspace migration mover: %w on this platform", errors.ErrUnsupported)
}

func (OSMover) CountIrregularPermissions(string, int) (int, error) {
	return 0, fmt.Errorf("workspace migration mover: %w on this platform", errors.ErrUnsupported)
}

func (OSMover) InspectMoveState(context.Context, Paths) (MoveState, error) {
	return MoveStateAmbiguous, fmt.Errorf("workspace migration mover: %w on this platform", errors.ErrUnsupported)
}

func (OSMover) Move(context.Context, Paths) (bool, error) {
	return false, fmt.Errorf("workspace migration mover: %w on this platform", errors.ErrUnsupported)
}

func (OSMover) FinalizeMove(context.Context, Paths) error {
	return fmt.Errorf("workspace migration mover: %w on this platform", errors.ErrUnsupported)
}

func (OSMover) Rollback(context.Context, Paths) error {
	return fmt.Errorf("workspace migration mover: %w on this platform", errors.ErrUnsupported)
}
