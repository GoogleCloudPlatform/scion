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

import "github.com/spf13/cobra"

var projectBundleCmd = &cobra.Command{
	Use:   "bundle",
	Short: "Work with project template bundle files and directories offline",
	Long: `Inspect and validate portable project template bundles (.scion-project.tgz
archives or unpacked bundle directories) locally without requiring Hub connectivity.

Examples:
  scion project bundle validate ./my-project-1.0.0.scion-project.tgz
  scion project bundle validate ./my-project-bundle/ --json`,
}

func init() {
	projectCmd.AddCommand(projectBundleCmd)
	projectBundleCmd.AddCommand(projectBundleValidateCmd)
}
