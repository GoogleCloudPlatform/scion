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

// configHubCmd is the parent command group for Hub-level configuration
// settings documents under `scion config hub`.
var configHubCmd = &cobra.Command{
	Use:   "hub",
	Short: "Manage Hub-level configuration settings",
	Long: `View and modify Hub-level configuration settings documents such as
maintenance (admin) mode and Hub-scoped injected skills.

These commands talk to the configured Hub API and are available in human mode
on all platforms.`,
}

func init() {
	configCmd.AddCommand(configHubCmd)
}
