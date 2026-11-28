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

package shipper

import (
	"errors"
	"strings"
	"time"
)

// DefaultExportTimeout bounds a single ExportCommand invocation.
const DefaultExportTimeout = 60 * time.Second

// ExportOutputPlaceholder is replaced with the destination temp path in
// ArtifactRule.ExportCommand.
const ExportOutputPlaceholder = "{out}"

// ExpandExportCommand substitutes ExportOutputPlaceholder ("{out}") in argv
// with dstPath without invoking a shell. It requires at least one argument,
// refuses "{out}" in argv[0], and requires at least one "{out}" placeholder in
// argv[1:].
func ExpandExportCommand(argv []string, dstPath string) ([]string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, errors.New("shipper: export_command must not be empty")
	}
	if strings.Contains(argv[0], ExportOutputPlaceholder) {
		return nil, errors.New("shipper: export_command[0] must not contain {out}")
	}
	if strings.TrimSpace(dstPath) == "" {
		return nil, errors.New("shipper: export output path is required")
	}
	out := make([]string, len(argv))
	out[0] = argv[0]
	replaced := false
	for i := 1; i < len(argv); i++ {
		if strings.Contains(argv[i], ExportOutputPlaceholder) {
			out[i] = strings.ReplaceAll(argv[i], ExportOutputPlaceholder, dstPath)
			replaced = true
		} else {
			out[i] = argv[i]
		}
	}
	if !replaced {
		return nil, errors.New("shipper: export_command must contain {out} placeholder")
	}
	return out, nil
}
