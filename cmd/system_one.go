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
	"github.com/spf13/pflag"
)

// systemOneCmd is the top-level command group for standalone System One
// semantic evaluation operations (ptone/scion#10138).
var systemOneCmd = newSystemOneCmd()

func newSystemOneCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "system-one",
		Short: "Run System One semantic evaluations",
		Long: `Run standalone System One semantic evaluations against Hub-managed
provider instances approved by the project.

Use 'scion system-one evaluate' to evaluate a System One rule spec against
text or JSON input, and 'scion system-one instances' to list the instances
enabled for standalone evaluation in the project.

See the scion-system-one skill for eligibility, spec examples, and result handling.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "help" {
				return pflag.ErrHelp
			}
			return cobra.NoArgs(cmd, args)
		},
		Run: func(cmd *cobra.Command, args []string) {},
	}
}

func init() {
	rootCmd.AddCommand(systemOneCmd)
}
