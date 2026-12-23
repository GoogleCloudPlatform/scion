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

package cmd

import (
	"github.com/spf13/cobra"
)

// resolveProjectForApp returns the Hub client and resolved project ID for
// 'scion project app' subcommands. Overridden in tests.
var resolveProjectForApp = resolveLinkedProjectForSA

var projectAppCmd = &cobra.Command{
	Use:   "app",
	Short: "Inspect and manage the project's bound Scion Application",
	Long: `Inspect and manage the Scion Application bound to the current project on the Hub.

Examples:
  scion project app show
  scion project app attach https://github.com/org/my-app
  scion project app upgrade
  scion project app rollback
  scion project app detach
  scion project app sync
  scion project app sync --watch`,
}

func init() {
	projectCmd.AddCommand(projectAppCmd)
	projectAppCmd.AddCommand(projectAppShowCmd)
	projectAppCmd.AddCommand(projectAppAttachCmd)
	projectAppCmd.AddCommand(projectAppUpgradeCmd)
	projectAppCmd.AddCommand(projectAppRollbackCmd)
	projectAppCmd.AddCommand(projectAppDetachCmd)
	projectAppCmd.AddCommand(projectAppSyncCmd)
}
