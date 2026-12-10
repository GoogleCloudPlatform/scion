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
		srcPath       string
		dstPath       string
		maxBytes      int64
		allowTables   []string
		schemaProfile string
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
			hitFsize, stopFsize, err := setProcessFsizeLimit(maxBytes)
			if err != nil {
				return fmt.Errorf("set RLIMIT_FSIZE=%d: %w", maxBytes, err)
			}
			defer stopFsize()
			ctx := cmd.Context()
			if len(allowTables) > 0 {
				ctx = shipper.WithSnapshotAllowedTables(ctx, allowTables)
			}
			if strings.TrimSpace(schemaProfile) != "" {
				ctx = shipper.WithSnapshotSchemaProfile(ctx, schemaProfile)
			}
			err = shipper.VacuumSQLiteSnapshotInCurrentProcess(ctx, srcPath, dstPath)
			if err != nil && maxBytes > 0 && (hitFsize() || isFsizeExceededErr(err)) {
				return fmt.Errorf("%w: %v", shipper.ErrSnapshotCapExceeded, err)
			}
			return err
		},
	}

	cmd.Flags().StringVar(&srcPath, "src", "", "Source SQLite database path (required)")
	cmd.Flags().StringVar(&dstPath, "dst", "", "Destination snapshot path (required)")
	cmd.Flags().Int64Var(&maxBytes, "max-bytes", 0, "Optional RLIMIT_FSIZE byte ceiling for the produced snapshot")
	cmd.Flags().StringSliceVar(&allowTables, "allow-tables", nil, "Optional comma-separated allowlist of SQLite tables to copy")
	cmd.Flags().StringVar(&schemaProfile, "schema-profile", "", "Optional expected SQLite schema profile to validate before snapshotting")
	_ = cmd.MarkFlagRequired("src")
	_ = cmd.MarkFlagRequired("dst")

	return cmd
}

func isFsizeExceededErr(err error) bool {
	return errors.Is(err, syscall.EFBIG)
}

func init() {
	internalCmd.AddCommand(newInternalVacuumSQLiteCmd())
}
