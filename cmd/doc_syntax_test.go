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

// Parse-check validates that fenced `scion ...` code examples in docs resolve
// to real commands with valid flags. It does NOT verify that a command does what
// the prose says it does — only that the syntax is recognised by the cobra tree.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hasTrailingContinuation reports whether s ends with an unescaped trailing
// backslash (an odd number of trailing '\' characters), indicating bash line
// continuation.
func hasTrailingContinuation(s string) bool {
	n := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// extractFencedLogicalLines returns trimmed logical lines from inside fenced
// code blocks, joining bash lines continued with a trailing backslash.
func extractFencedLogicalLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err, "reading %s", path)

	var out []string
	var buf strings.Builder
	inFence := false

	flush := func() {
		if buf.Len() > 0 {
			out = append(out, buf.String())
			buf.Reset()
		}
	}

	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") {
			flush()
			inFence = !inFence
			continue
		}
		if !inFence {
			continue
		}
		// In bash, comment lines do not continue across a trailing backslash.
		// Preserve "# scion ..." as a root shell prompt (handled by callers).
		if buf.Len() == 0 && strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, "# scion ") {
			continue
		}
		if hasTrailingContinuation(trimmed) {
			piece := strings.TrimRight(strings.TrimSuffix(trimmed, `\`), " \t")
			if piece != "" {
				if buf.Len() > 0 {
					buf.WriteByte(' ')
				}
				buf.WriteString(piece)
			}
			continue
		}
		if buf.Len() > 0 {
			if trimmed != "" {
				buf.WriteByte(' ')
				buf.WriteString(trimmed)
			}
			flush()
			continue
		}
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	flush()
	return out
}

// extractScionLines returns every `scion ...` command from fenced code blocks,
// joining backslash-continued shell lines before filtering.
func extractScionLines(t *testing.T, path string) []string {
	t.Helper()
	var lines []string
	for _, s := range extractFencedLogicalLines(t, path) {
		s = strings.TrimPrefix(s, "$ ")
		s = strings.TrimPrefix(s, "# ") // shell prompt, not comment
		if strings.HasPrefix(s, "#") {  // comment line
			continue
		}
		if !strings.HasPrefix(s, "scion ") {
			continue
		}
		// Skip placeholders, usage patterns, shell interpolations, and
		// cobra built-ins (help/completion) that aren't discoverable via Find.
		if strings.ContainsAny(s, "<>$") || strings.Contains(s, "[flags]") || strings.Contains(s, "...") {
			continue
		}
		if strings.HasPrefix(s, "scion help ") || s == "scion help" {
			continue
		}
		lines = append(lines, s)
	}
	return lines
}

// findCommandProblems validates that each scion command line resolves to a real
// cobra command with valid flags. It returns a list of human-readable problems.
//
// cobra's Find returns the deepest match and leaves unrecognised tokens in
// rest without error. When the resolved command has subcommands but takes
// no positional arguments of its own (see acceptsPositionalArgs) and the
// first unconsumed token is not a flag, it must match a registered
// subcommand — otherwise the doc example references a command that doesn't
// exist. Commands that accept positional args may legitimately receive the
// unconsumed token, so the check is skipped for them.
func findCommandProblems(lines []string, source string) []string {
	var problems []string
	for _, line := range lines {
		args := strings.Fields(line)[1:] // strip "scion"
		cmd, rest, findErr := rootCmd.Find(args)
		if findErr != nil {
			problems = append(problems,
				fmt.Sprintf("command not found: %s (from %s)", line, source))
			continue
		}

		// Detect unconsumed subcommand-like tokens on group commands that
		// take no positional args of their own.
		if cmd.HasSubCommands() && !acceptsPositionalArgs(cmd) && len(rest) > 0 {
			first := rest[0]
			if !strings.HasPrefix(first, "-") {
				found := false
				for _, sub := range cmd.Commands() {
					if sub.Name() == first {
						found = true
						break
					}
				}
				if !found {
					problems = append(problems,
						fmt.Sprintf("unknown subcommand %q for %q: %s (from %s)",
							first, cmd.Name(), line, source))
				}
			}
		}

		// Validate flag names exist without calling ParseFlags, which
		// mutates global cobra state (Changed bits + bound variables)
		// and breaks other tests in the full suite.
		for _, tok := range rest {
			if tok == "--" {
				break // POSIX end-of-flags marker; remaining tokens are positional
			}
			if !strings.HasPrefix(tok, "-") || tok == "-" {
				continue // positional arg, flag value, or "-" stdin
			}
			if strings.HasPrefix(tok, "--") {
				name, _, _ := strings.Cut(strings.TrimPrefix(tok, "--"), "=")
				if name == "" || strings.HasPrefix(name, "-") {
					problems = append(problems,
						fmt.Sprintf("unknown flag %s: %s (from %s)", tok, line, source))
					continue
				}
				f := cmd.Flags().Lookup(name)
				if f == nil {
					f = cmd.InheritedFlags().Lookup(name)
				}
				if f == nil {
					problems = append(problems,
						fmt.Sprintf("unknown flag --%s: %s (from %s)", name, line, source))
				} else if f.Deprecated != "" {
					problems = append(problems,
						fmt.Sprintf("deprecated flag --%s (%s): %s (from %s)", name, f.Deprecated, line, source))
				}
				continue
			}

			short, _, _ := strings.Cut(strings.TrimPrefix(tok, "-"), "=")
			if len(short) != 1 {
				problems = append(problems,
					fmt.Sprintf("unknown shorthand flag %s: %s (from %s)", tok, line, source))
				continue
			}
			f := cmd.Flags().ShorthandLookup(short)
			if f == nil {
				f = cmd.InheritedFlags().ShorthandLookup(short)
			}
			if f == nil {
				problems = append(problems,
					fmt.Sprintf("unknown shorthand flag -%s: %s (from %s)", short, line, source))
			} else if f.Deprecated != "" {
				problems = append(problems,
					fmt.Sprintf("deprecated flag -%s (%s): %s (from %s)", short, f.Deprecated, line, source))
			} else if f.ShorthandDeprecated != "" {
				problems = append(problems,
					fmt.Sprintf("deprecated shorthand flag -%s (%s): %s (from %s)", short, f.ShorthandDeprecated, line, source))
			}
		}
	}
	return problems
}

// acceptsPositionalArgs reports whether cmd takes positional arguments of its
// own, decided by its Args behaviour rather than by Runnable():
//   - a command that is not runnable (a pure group) takes none;
//   - a runnable command with nil Args accepts any positional args;
//   - otherwise it accepts positional args if its Args validator accepts
//     at least one of a few placeholder argument lists (1 to 3 args).
//
// This covers runnable groups such as "scion hub", "scion config" and
// "scion artifact", whose Args return pflag.ErrHelp for no args and
// cobra.NoArgs otherwise, so they are treated as taking none.
func acceptsPositionalArgs(cmd *cobra.Command) bool {
	if !cmd.Runnable() {
		return false
	}
	if cmd.Args == nil {
		return true
	}
	for n := 1; n <= 3; n++ {
		probe := make([]string, n)
		for i := range probe {
			probe[i] = "x"
		}
		if cmd.Args(cmd, probe) == nil {
			return true
		}
	}
	return false
}

// findDenyListProblems returns problems for any command lines that contain
// deny-listed patterns.
func findDenyListProblems(lines []string, denyPatterns []string, source string) []string {
	var problems []string
	for _, line := range lines {
		for _, pat := range denyPatterns {
			if strings.Contains(line, pat) {
				problems = append(problems,
					fmt.Sprintf("deny-listed pattern %q in code block: %s (from %s)",
						pat, line, source))
			}
		}
	}
	return problems
}

func TestDocSyntax(t *testing.T) {
	docFiles := []string{
		"../resources/platform_skills/scion-messaging/SKILL.md",
		"../resources/platform_skills/scion-messaging/references/decisions.md",
		"../resources/platform_skills/scion-artifacts/SKILL.md",
		"../docs-site/src/content/docs/hosted/user/messaging.md",
		"../docs-site/src/content/docs/reference/cli.md",
		"../docs-site/src/content/docs/glossary.md",
	}

	denyPatterns := []string{
		"scion message conv:", "scion message \"conv:",
		"scion message #", "scion message \"#",
		"scion msg conv:", "scion msg \"conv:",
		"scion msg #", "scion msg \"#",
	}

	totalLines := 0
	for _, rel := range docFiles {
		abs, err := filepath.Abs(rel)
		require.NoError(t, err)
		_, statErr := os.Stat(abs)
		require.NoError(t, statErr, "doc file missing: %s — update docFiles or restore the file", rel)
		lines := extractScionLines(t, abs)
		totalLines += len(lines)
		for _, p := range findCommandProblems(lines, rel) {
			t.Error(p)
		}
		for _, p := range findDenyListProblems(lines, denyPatterns, rel) {
			t.Error(p)
		}
	}
	// A drop means either the extractor broke or examples were deleted.
	// Raise this floor when adding examples; never lower it.
	// Floor: raise when adding examples to doc files. Current floor reflects
	// the docs on the C6-CLI branch (messaging docs are not yet updated with
	// new examples — the floor will be raised when that work lands).
	require.GreaterOrEqual(t, totalLines, 2,
		"expected at least 2 scion command lines across all doc files; got %d — "+
			"raise this floor when adding examples, never lower it", totalLines)

	// Deny-list scan of cobra tree Long and Example fields.
	// Guards against gated forms (conv:, #) appearing as runnable
	// examples in --help output.
	t.Run("cobra_help_deny_list", func(t *testing.T) {
		var cobraLines []string
		var walkCmd func(c *cobra.Command)
		walkCmd = func(c *cobra.Command) {
			for _, text := range []string{c.Long, c.Example} {
				if text == "" {
					continue
				}
				for _, line := range strings.Split(text, "\n") {
					s := strings.TrimSpace(line)
					if strings.HasPrefix(s, "scion ") {
						cobraLines = append(cobraLines, s)
					}
				}
			}
			for _, sub := range c.Commands() {
				walkCmd(sub)
			}
		}
		walkCmd(rootCmd)
		for _, p := range findDenyListProblems(cobraLines, denyPatterns, "cobra-help-text") {
			t.Error(p)
		}
	})

	// Rule 10: prove parse-check catches bad syntax.
	// These subtests call the same findCommandProblems / findDenyListProblems
	// functions used by the main body — deleting those functions would break
	// these subtests too (I-3 fix).
	t.Run("catches_bad_command", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "bad.md")
		require.NoError(t, os.WriteFile(tmp, []byte("```bash\nscion nonexistent-command --fake-flag\n```\n"), 0644))
		lines := extractScionLines(t, tmp)
		require.Len(t, lines, 1)
		problems := findCommandProblems(lines, tmp)
		assert.NotEmpty(t, problems,
			"expected findCommandProblems to reject unknown command")
	})

	// Rule 10: prove deny-list catches gated forms.
	t.Run("catches_deny_listed_pattern", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "deny.md")
		require.NoError(t, os.WriteFile(tmp, []byte("```bash\nscion message conv:abc123 \"hello\"\n```\n"), 0644))
		lines := extractScionLines(t, tmp)
		require.Len(t, lines, 1)
		problems := findDenyListProblems(lines, denyPatterns, tmp)
		assert.NotEmpty(t, problems,
			"expected findDenyListProblems to catch gated conv: pattern")
	})

	// Rule 10: prove the I-2 blind-spot fix catches unconsumed subcommands.
	t.Run("catches_unconsumed_subcommand", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "bad-sub.md")
		require.NoError(t, os.WriteFile(tmp, []byte("```bash\nscion schedule message --in 5m\n```\n"), 0644))
		lines := extractScionLines(t, tmp)
		require.Len(t, lines, 1)

		// Verify the blind spot: rootCmd.Find succeeds (no error) but
		// "message" is left as an unconsumed non-flag token after
		// "schedule", which is a pure group with no "message" subcommand.
		args := strings.Fields(lines[0])[1:] // ["schedule", "message", "--in", "5m"]
		cmd, rest, err := rootCmd.Find(args)
		require.NoError(t, err, "Find should succeed (returns deepest match)")
		require.True(t, cmd.HasSubCommands(), "schedule should have subcommands")
		require.False(t, cmd.Runnable(), "schedule should be a pure group (no Run/RunE)")
		require.True(t, len(rest) > 0, "should have unconsumed args")
		assert.Equal(t, "message", rest[0],
			"first unconsumed token should be 'message'")

		// The same function used by the main body should catch this.
		problems := findCommandProblems(lines, tmp)
		assert.NotEmpty(t, problems,
			"expected findCommandProblems to catch unconsumed subcommand 'message' on 'schedule'")
	})

	// Runnable groups whose Args reject positional args ("scion hub",
	// "scion config", "scion artifact", "scion conversation") must also get
	// the unknown-subcommand check, while their real subcommands stay valid.
	t.Run("catches_unknown_subcommand_on_runnable_group", func(t *testing.T) {
		for _, group := range []string{"hub", "config", "artifact", "conversation"} {
			cmd, _, err := rootCmd.Find([]string{group})
			require.NoError(t, err)
			require.Equal(t, group, cmd.Name())
			require.True(t, cmd.Runnable(), "%s should be a runnable group", group)

			bad := "scion " + group + " nosuch"
			assert.NotEmpty(t, findCommandProblems([]string{bad}, "test"),
				"expected findCommandProblems to report %q", bad)
		}
		for _, good := range []string{
			"scion hub status",
			"scion config list",
			"scion hub status --json",
			"scion conversation",
			"scion conversation list",
		} {
			assert.Empty(t, findCommandProblems([]string{good}, "test"),
				"expected no problems for %q", good)
		}
	})

	t.Run("short_and_inherited_flags", func(t *testing.T) {
		for _, valid := range []string{
			"scion decisions list -q release",
			"scion decisions list -q=release",
			"scion list -r",
			"scion decisions list --format json",
			"scion decisions list --format=json",
			"scion hub status --as alice",
			"scion decisions list -g my-project",
			"scion decisions list -g=my-project",
			"scion hub status -y",
			"scion message @alice@example.com -",
			"scion ssh my-agent -- ls -z",
		} {
			assert.Empty(t, findCommandProblems([]string{valid}, "test"),
				"expected no problems for %q", valid)
		}

		for _, invalid := range []string{
			"scion decisions list -z",
			"scion hub status -q",
			"scion hub status -json",
			"scion decisions list -search release",
			"scion decisions list -=release",
			"scion decisions list --=release",
			"scion decisions list ---search release",
		} {
			assert.NotEmpty(t, findCommandProblems([]string{invalid}, "test"),
				"expected findCommandProblems to reject %q", invalid)
		}
	})

	t.Run("continuation_lines", func(t *testing.T) {
		t.Run("valid_multiline_command", func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "valid-multi.md")
			md := "```bash\n" +
				"scion decisions list \\\n" +
				"  --format json \\\n" +
				"  -q release\n" +
				"scion hub status --json\n" +
				"```\n"
			require.NoError(t, os.WriteFile(tmp, []byte(md), 0644))
			lines := extractScionLines(t, tmp)
			require.Equal(t, []string{
				"scion decisions list --format json -q release",
				"scion hub status --json",
			}, lines)
			assert.Empty(t, findCommandProblems(lines, tmp))
		})

		t.Run("catches_invalid_flag_on_continuation_line", func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "bad-multi.md")
			md := "```bash\n" +
				"$ scion trigger create \\\n" +
				"  --endpoint ep-1 \\\n" +
				"  --target agent-1\n" +
				"```\n"
			require.NoError(t, os.WriteFile(tmp, []byte(md), 0644))
			lines := extractScionLines(t, tmp)
			require.Equal(t, []string{
				"scion trigger create --endpoint ep-1 --target agent-1",
			}, lines)
			problems := findCommandProblems(lines, tmp)
			require.Len(t, problems, 2)
			assert.Contains(t, problems[0], "--endpoint")
			assert.Contains(t, problems[1], "--target")
		})

		t.Run("escaped_backslash_does_not_continue", func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "escaped-bs.md")
			md := "```bash\n" +
				"scion message @alice@example.com done\\\\\n" +
				"scion hub status --no-such-flag\n" +
				"```\n"
			require.NoError(t, os.WriteFile(tmp, []byte(md), 0644))
			lines := extractScionLines(t, tmp)
			require.Equal(t, []string{
				`scion message @alice@example.com done\\`,
				"scion hub status --no-such-flag",
			}, lines)
			problems := findCommandProblems(lines, tmp)
			require.Len(t, problems, 1)
			assert.Contains(t, problems[0], "--no-such-flag")
		})

		t.Run("comment_trailing_backslash_does_not_swallow_command", func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "comment-bs.md")
			md := "```sh\n" +
				"# comment ending with \\\n" +
				"scion hub status --no-such-flag\n" +
				"```\n"
			require.NoError(t, os.WriteFile(tmp, []byte(md), 0644))
			lines := extractScionLines(t, tmp)
			require.Equal(t, []string{"scion hub status --no-such-flag"}, lines)
			problems := findCommandProblems(lines, tmp)
			require.Len(t, problems, 1)
			assert.Contains(t, problems[0], "--no-such-flag")
		})

		t.Run("fence_boundary_flushes_dangling_continuation", func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "fence-flush.md")
			md := "```bash\n" +
				"scion hub status --json \\\n" +
				"```\n\n" +
				"```bash\n" +
				"scion list --no-such-flag\n" +
				"```\n"
			require.NoError(t, os.WriteFile(tmp, []byte(md), 0644))
			lines := extractScionLines(t, tmp)
			require.Equal(t, []string{
				"scion hub status --json",
				"scion list --no-such-flag",
			}, lines)
			problems := findCommandProblems(lines, tmp)
			require.Len(t, problems, 1)
			assert.Contains(t, problems[0], "--no-such-flag")
		})

		t.Run("placeholder_extractor_joins_continuations", func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "placeholder-multi.md")
			md := "```bash\n" +
				"scion decisions record <key> <choice-id> \\\n" +
				"  --form <message-id>\n" +
				"```\n"
			require.NoError(t, os.WriteFile(tmp, []byte(md), 0644))
			lines := fencedScionLinesWithPlaceholders(t, tmp)
			require.Equal(t, []string{
				"scion decisions record <key> <choice-id> --form <message-id>",
			}, lines)
			problems := placeholderFlagProblems(lines, tmp)
			require.Len(t, problems, 1)
			assert.Contains(t, problems[0], "--form")
		})
	})
}

func TestAcceptsPositionalArgs(t *testing.T) {
	noop := func(*cobra.Command, []string) {}
	tests := []struct {
		name string
		cmd  *cobra.Command
		want bool
	}{
		{"pure group", &cobra.Command{Use: "g"}, false},
		{"runnable nil Args", &cobra.Command{Use: "r", Run: noop}, true},
		{"NoArgs", &cobra.Command{Use: "n", Args: cobra.NoArgs, Run: noop}, false},
		{"ExactArgs(1)", &cobra.Command{Use: "e", Args: cobra.ExactArgs(1), Run: noop}, true},
		{"MinimumNArgs(2)", &cobra.Command{Use: "m", Args: cobra.MinimumNArgs(2), Run: noop}, true},
		{"runnable group style", &cobra.Command{Use: "h", Run: noop, Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "help" {
				return pflag.ErrHelp
			}
			return cobra.NoArgs(cmd, args)
		}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, acceptsPositionalArgs(tt.cmd))
		})
	}
}

// fencedScionLinesWithPlaceholders returns every `scion ...` line from
// fenced code blocks, joining backslash-continued lines and including
// placeholder lines (extractScionLines skips those).
func fencedScionLinesWithPlaceholders(t *testing.T, path string) []string {
	t.Helper()
	var lines []string
	for _, s := range extractFencedLogicalLines(t, path) {
		if strings.HasPrefix(s, "scion ") {
			lines = append(lines, s)
		}
	}
	return lines
}

// resolveCommandBeforeFlags resolves the cobra command from tokens (the fields
// after "scion") stopping before the first flag. When Find leaves tokens
// unconsumed on a command that has subcommands and takes no positional
// arguments, the first unconsumed token is reported as an unknown subcommand.
func resolveCommandBeforeFlags(tokens []string, line, source string) (*cobra.Command, string) {
	var path []string
	for _, tok := range tokens {
		if strings.HasPrefix(tok, "-") {
			break
		}
		path = append(path, tok)
	}
	cmd, rest, err := rootCmd.Find(path)
	if err != nil {
		return nil, fmt.Sprintf("command not found: %s (from %s)", line, source)
	}
	if len(rest) > 0 && cmd.HasSubCommands() && !acceptsPositionalArgs(cmd) {
		return nil, fmt.Sprintf("unknown subcommand %q for %q: %s (from %s)", rest[0], cmd.CommandPath(), line, source)
	}
	return cmd, ""
}

// placeholderFlagProblems checks the --flag names of fenced scion lines that
// use placeholders: the command is resolved from the tokens before the first
// flag, and every flag must exist on it.
func placeholderFlagProblems(lines []string, source string) []string {
	var problems []string
	for _, line := range lines {
		tokens := strings.Fields(line)[1:]
		cmd, prob := resolveCommandBeforeFlags(tokens, line, source)
		if prob != "" {
			problems = append(problems, prob)
			continue
		}
		for _, tok := range tokens {
			if !strings.HasPrefix(tok, "--") {
				continue
			}
			name, _, _ := strings.Cut(strings.TrimPrefix(tok, "--"), "=")
			if name == "" {
				continue
			}
			f := cmd.Flags().Lookup(name)
			if f == nil {
				f = cmd.InheritedFlags().Lookup(name)
			}
			if f == nil {
				problems = append(problems, fmt.Sprintf("unknown flag --%s for %q: %s (from %s)", name, cmd.CommandPath(), line, source))
			} else if f.Deprecated != "" {
				problems = append(problems, fmt.Sprintf("deprecated flag --%s (%s) for %q: %s (from %s)", name, f.Deprecated, cmd.CommandPath(), line, source))
			}
		}
	}
	return problems
}

// TestDocSyntax_PlatformSkillDecisions checks every fenced scion line of the
// scion-messaging skill and its Decisions reference (ptone/scion#7830,
// ptone/scion#8225), placeholder lines included, against the cobra tree,
// rejects removed legacy aliases (--choices, --choices-file), and verifies
// that no example passes decisions as inline JSON: the reference teaches
// --decisions-file.
func TestDocSyntax_PlatformSkillDecisions(t *testing.T) {
	files := []string{
		"../resources/platform_skills/scion-messaging/SKILL.md",
		"../resources/platform_skills/scion-messaging/references/decisions.md",
	}
	total := 0
	for _, rel := range files {
		lines := fencedScionLinesWithPlaceholders(t, rel)
		total += len(lines)
		for _, p := range placeholderFlagProblems(lines, rel) {
			t.Error(p)
		}
		for _, p := range agentHelpProblems(lines, rel) {
			t.Error(p)
		}
		for _, line := range lines {
			if strings.Contains(line, "--decisions ") || strings.Contains(line, "--decisions=") {
				t.Errorf("fenced example passes inline --decisions JSON; use --decisions-file <file>: %s (from %s)", line, rel)
			}
		}
	}
	require.GreaterOrEqual(t, total, 10, "expected the scion-messaging skill files to hold at least 10 fenced scion lines; got %d", total)

	t.Run("catches_unknown_flag_on_placeholder_line", func(t *testing.T) {
		problems := placeholderFlagProblems([]string{"scion decisions record <key> <choice-id> --form <message-id>"}, "test")
		assert.NotEmpty(t, problems)
		assert.Empty(t, placeholderFlagProblems([]string{"scion decisions record <key> <choice-id> --from <message-id>"}, "test"))
	})

	t.Run("catches_removed_choices_aliases", func(t *testing.T) {
		assert.NotEmpty(t, findCommandProblems([]string{`scion message @alice@example.com "hi" --choices '[]'`}, "test"))
		assert.NotEmpty(t, findCommandProblems([]string{`scion message @alice@example.com "hi" --choices-file /tmp/d.json`}, "test"))
		assert.Empty(t, findCommandProblems([]string{`scion message @alice@example.com "hi" --decisions-file /tmp/d.json`}, "test"))
		assert.NotEmpty(t, placeholderFlagProblems([]string{`scion message "conv:<id>" --choices-file <file>`}, "test"))
		assert.NotEmpty(t, placeholderFlagProblems([]string{`scion message "conv:<id>" --choices <json>`}, "test"))
		assert.Empty(t, placeholderFlagProblems([]string{`scion message "conv:<id>" --decisions-file <file>`}, "test"))
	})
}

// TestDocSyntax_PlatformSkillArtifacts checks every fenced scion line of the
// scion-artifacts skill (ptone/scion#7897), placeholder lines included,
// against the cobra tree as agents see it in --help: the command exists and
// is available in agent mode, and each flag exists and is not hidden.
func TestDocSyntax_PlatformSkillArtifacts(t *testing.T) {
	const rel = "../resources/platform_skills/scion-artifacts/SKILL.md"
	lines := fencedScionLinesWithPlaceholders(t, rel)
	for _, p := range placeholderFlagProblems(lines, rel) {
		t.Error(p)
	}
	for _, p := range agentHelpProblems(lines, rel) {
		t.Error(p)
	}
	require.GreaterOrEqual(t, len(lines), 15, "expected the scion-artifacts skill to hold at least 15 fenced scion lines; got %d", len(lines))

	t.Run("catches_hidden_flag_and_human_only_command", func(t *testing.T) {
		assert.NotEmpty(t, agentHelpProblems([]string{`scion message @a "hi" --artifact <ref> --in 5m`}, "test"))
		assert.NotEmpty(t, agentHelpProblems([]string{"scion artifact share <ref>"}, "test"))
		assert.Empty(t, agentHelpProblems([]string{"scion artifact publish plan.md --review <ref> --note x"}, "test"))
	})

	t.Run("catches_unknown_subcommand_on_placeholder_line", func(t *testing.T) {
		for _, bad := range []string{
			"scion artifact pubish <ref>",
			"scion artifact pubish <file> --key <key>",
			"scion decisions shwo <key>",
			"scion conversation group craete <name>",
		} {
			p1 := placeholderFlagProblems([]string{bad}, "test")
			if assert.Len(t, p1, 1, "expected placeholderFlagProblems to reject %q", bad) {
				assert.Contains(t, p1[0], "unknown subcommand")
			}
			p2 := agentHelpProblems([]string{bad}, "test")
			if assert.Len(t, p2, 1, "expected agentHelpProblems to reject %q", bad) {
				assert.Contains(t, p2[0], "unknown subcommand")
			}
		}
		for _, good := range []string{
			"scion artifact get scion://artifact/<id>",
			"scion decisions show <key>",
			"scion conversation group create <name>",
		} {
			assert.Empty(t, placeholderFlagProblems([]string{good}, "test"), "expected no placeholderFlagProblems for %q", good)
			assert.Empty(t, agentHelpProblems([]string{good}, "test"), "expected no agentHelpProblems for %q", good)
		}
	})
}

// agentHelpProblems reports fenced scion lines whose command is not
// available in agent mode (agentAllowed) or that use a hidden flag, which
// --help does not list.
func agentHelpProblems(lines []string, source string) []string {
	var problems []string
	for _, line := range lines {
		tokens := strings.Fields(line)[1:]
		cmd, prob := resolveCommandBeforeFlags(tokens, line, source)
		if prob != "" {
			problems = append(problems, prob)
			continue
		}
		key := strings.ReplaceAll(strings.TrimPrefix(cmd.CommandPath(), rootCmd.Name()+" "), " ", ".")
		if !agentAllowed[key] {
			problems = append(problems, fmt.Sprintf("%q is not available in agent mode: %s (from %s)", cmd.CommandPath(), line, source))
		}
		for _, tok := range tokens {
			if !strings.HasPrefix(tok, "--") {
				continue
			}
			name, _, _ := strings.Cut(strings.TrimPrefix(tok, "--"), "=")
			f := cmd.Flags().Lookup(name)
			if f == nil {
				f = cmd.InheritedFlags().Lookup(name)
			}
			if f != nil && f.Hidden {
				problems = append(problems, fmt.Sprintf("hidden flag --%s for %q: %s (from %s)", name, cmd.CommandPath(), line, source))
			}
		}
	}
	return problems
}
