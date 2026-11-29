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

package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
	"github.com/spf13/cobra"
)

func newInternalExecExportCmd() *cobra.Command {
	var maxBytes int64

	cmd := &cobra.Command{
		Use:    "exec-export -- <exe> [args...]",
		Short:  "Apply RLIMIT_FSIZE and exec a trajectory export command as a non-root user",
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if os.Geteuid() == 0 {
				return shipper.ErrRootExportRefused
			}
			exePath := args[0]
			if !filepath.IsAbs(exePath) {
				return fmt.Errorf("exec-export requires an absolute executable path, got %q", exePath)
			}
			if maxBytes < 0 {
				return errors.New("--max-bytes must be >= 0")
			}
			return execExportWithFsizeLimit(exePath, args, maxBytes)
		},
	}

	cmd.Flags().Int64Var(&maxBytes, "max-bytes", 0, "Optional RLIMIT_FSIZE byte ceiling (enforced as maxBytes+1)")

	return cmd
}

func init() {
	internalCmd.AddCommand(newInternalExecExportCmd())
}
