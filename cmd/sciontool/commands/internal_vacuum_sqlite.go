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
	"strings"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
	"github.com/spf13/cobra"
)

func newInternalVacuumSQLiteCmd() *cobra.Command {
	var (
		srcPath  string
		dstPath  string
		maxBytes int64
	)

	cmd := &cobra.Command{
		Use:    "vacuum-sqlite",
		Short:  "Produce a read-only VACUUM INTO snapshot of a SQLite database as a non-root user",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() == 0 {
				return shipper.ErrRootSQLiteRefused
			}
			if strings.TrimSpace(srcPath) == "" {
				return errors.New("--src is required")
			}
			if strings.TrimSpace(dstPath) == "" {
				return errors.New("--dst is required")
			}
			if maxBytes > 0 {
				if err := setProcessFsizeLimit(maxBytes); err != nil {
					return fmt.Errorf("set RLIMIT_FSIZE=%d: %w", maxBytes, err)
				}
			}
			err := shipper.VacuumSQLiteSnapshotInCurrentProcess(cmd.Context(), srcPath, dstPath)
			if err != nil && maxBytes > 0 && isFsizeExceededErr(err) {
				return fmt.Errorf("%w: %v", shipper.ErrSnapshotCapExceeded, err)
			}
			return err
		},
	}

	cmd.Flags().StringVar(&srcPath, "src", "", "Source SQLite database path (required)")
	cmd.Flags().StringVar(&dstPath, "dst", "", "Destination snapshot path (required)")
	cmd.Flags().Int64Var(&maxBytes, "max-bytes", 0, "Optional RLIMIT_FSIZE byte ceiling for the produced snapshot")
	_ = cmd.MarkFlagRequired("src")
	_ = cmd.MarkFlagRequired("dst")

	return cmd
}

func isFsizeExceededErr(err error) bool {
	if errors.Is(err, syscall.EFBIG) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database or disk is full") ||
		strings.Contains(msg, "file too large") ||
		strings.Contains(msg, "disk i/o error")
}

func init() {
	internalCmd.AddCommand(newInternalVacuumSQLiteCmd())
}
