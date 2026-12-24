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

//go:build !unix && !windows

package cliupdate

import (
	"context"
	"errors"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

func makeExecutable(string) error {
	return fmt.Errorf("marking CLI binary executable: %w on this platform", errors.ErrUnsupported)
}

func atomicReplace(
	context.Context,
	string,
	string,
	*privatefs.Tree,
	string,
	string,
	func(ctx context.Context, binaryPath, expectedTag string) error,
) (string, string, error) {
	return "", "", fmt.Errorf("atomic CLI binary replacement: %w on this platform", errors.ErrUnsupported)
}
