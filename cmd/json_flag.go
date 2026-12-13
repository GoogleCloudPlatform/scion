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
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// commandAllowedFormats lists additional --format values supported by specific
// commands beyond the global "json" and "plain" formats.
var commandAllowedFormats = map[string][]string{
	"scion list": {"tree"},
}

// resolveOutputFormat validates --format and the root --json alias, enforces
// interactiveOnlyCommands, and clears JSON output for jsonNoOpCommands.
func resolveOutputFormat(cmd *cobra.Command) error {
	allowed := []string{"json", "plain"}
	if extra, ok := commandAllowedFormats[cmd.CommandPath()]; ok {
		allowed = append(allowed, extra...)
	}
	if outputFormat != "" {
		valid := false
		for _, f := range allowed {
			if outputFormat == f {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("invalid format: %s (allowed: %s)", outputFormat, strings.Join(allowed, ", "))
		}
	}
	if outputJSONFlag {
		switch outputFormat {
		case "", "json":
			outputFormat = "json"
		case "tree":
			// Preserve outputFormat = "tree" alongside outputJSONFlag = true so
			// isJSONOutput() returns true while scion list emits nested tree JSON.
		default:
			return fmt.Errorf("cannot use --json with --format %s", outputFormat)
		}
	}
	if outputFormat == "json" {
		// Reject --format json / --json for interactive/streaming commands
		if reason, ok := interactiveOnlyCommands[cmd.CommandPath()]; ok {
			flag := "--format json"
			if outputJSONFlag && !cmd.Flags().Changed("format") {
				flag = "--json"
			}
			return fmt.Errorf("%s is not supported for '%s' because %s", flag, cmd.CommandPath(), reason)
		}
		// Silently ignore --format json / --json for commands that don't support structured output
		if jsonNoOpCommands[cmd.CommandPath()] {
			outputFormat = ""
			outputJSONFlag = false
		}
	}
	return nil
}
