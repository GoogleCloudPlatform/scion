//go:build unix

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

package config

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// debianStyleBashrc exercises the bash-only constructs from Debian's
// /etc/skel/.bashrc that break when sourced by zsh (shopt and bash PS1
// prompt escapes).
const debianStyleBashrc = `# Debian-style interactive bashrc fixture
case $- in
    *i*) ;;
      *) return;;
esac
shopt -s histappend
shopt -s checkwinsize
PS1='\[\e]0;\u@\h: \w\a\]${debian_chroot:+($debian_chroot)}\[\033[01;32m\]\u@\h\[\033[00m\]:\[\033[01;34m\]\w\[\033[00m\]\$ '
export BASHRC_MARKER=from_bashrc
`

func TestDefaultTemplateZshrc_InteractiveZshWithDebianBashrc(t *testing.T) {
	zshPath, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}

	zshrcBytes, err := EmbedsFS.ReadFile("embeds/templates/default/home/.zshrc")
	require.NoError(t, err)

	tmpHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpHome, ".zshrc"), zshrcBytes, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpHome, ".bashrc"), []byte(debianStyleBashrc), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpHome, ".scion"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpHome, ".scion", "scion-env"),
		[]byte("export SCION_TEST_MARKER='from_scion_env'\n"),
		0o644,
	))
	localBin := filepath.Join(tmpHome, ".local", "bin")
	userBin := filepath.Join(tmpHome, "bin")
	require.NoError(t, os.MkdirAll(localBin, 0o755))
	require.NoError(t, os.MkdirAll(userBin, 0o755))

	baseEnv := []string{
		"HOME=" + tmpHome,
		"TERM=xterm-256color",
		"PATH=/usr/local/bin:/usr/bin:/bin",
	}

	t.Run("zsh starts cleanly without sourcing .bashrc", func(t *testing.T) {
		cmd := exec.Command(zshPath, "--no-globalrcs", "-i", "-c",
			`source ~/.zshrc; print -r -- "MARKER=$SCION_TEST_MARKER"; print -r -- "BASHRC=$BASHRC_MARKER"; print -r -- "PS1=$PS1"; print -r -- "PATH=$PATH"`)
		cmd.Env = baseEnv
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		err := cmd.Run()
		require.NoError(t, err, "zsh -i failed; stderr=%q", stderr.String())
		assert.Empty(t, stderr.String(), "zsh -i must not emit errors when Debian ~/.bashrc is present")

		out := stdout.String()
		assert.Contains(t, out, "MARKER=from_scion_env", "zsh must source ~/.scion/scion-env")
		assert.Contains(t, out, "BASHRC=\n", "zsh must not source ~/.bashrc")
		assert.NotContains(t, out, `\u@\h`, "zsh PS1 must not contain raw bash prompt escapes")
		assert.NotContains(t, out, `\[`, "zsh PS1 must not contain raw bash non-printing brackets")

		var gotPath string
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "PATH=") {
				gotPath = strings.TrimPrefix(line, "PATH=")
			}
		}
		pathEntries := strings.Split(gotPath, ":")
		assert.Equal(t, 1, countString(pathEntries, localBin), "PATH should include ~/.local/bin exactly once even after re-sourcing")
		assert.Equal(t, 1, countString(pathEntries, userBin), "PATH should include ~/bin exactly once even after re-sourcing")
	})

	t.Run("zsh does not add empty PATH entry when PATH starts empty", func(t *testing.T) {
		cmd := exec.Command(zshPath, "--no-globalrcs", "-i", "-c",
			`PATH=""; source ~/.zshrc; print -r -- "PATH=$PATH"`)
		cmd.Env = baseEnv
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		err := cmd.Run()
		require.NoError(t, err, "zsh -i with empty PATH failed; stderr=%q", stderr.String())
		assert.Empty(t, stderr.String())

		gotPath := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(stdout.String()), "PATH="))
		assert.Equal(t, localBin+":"+userBin, gotPath,
			"PATH should contain only the user bin directories without leading or trailing colons")
	})

	t.Run("bash still sources .bashrc as before", func(t *testing.T) {
		bashPath, err := exec.LookPath("bash")
		if err != nil {
			t.Skip("bash not installed")
		}
		cmd := exec.Command(bashPath, "--norc", "-i", "-c", `source ~/.bashrc; printf 'BASHRC=%s\n' "$BASHRC_MARKER"`)
		cmd.Env = baseEnv
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		err = cmd.Run()
		require.NoError(t, err, "bash -i failed; stderr=%q", stderr.String())
		assert.Empty(t, stderr.String(), "bash -i must source Debian-style ~/.bashrc without errors")
		assert.Contains(t, stdout.String(), "BASHRC=from_bashrc")
	})
}

func countString(slice []string, target string) int {
	n := 0
	for _, s := range slice {
		if s == target {
			n++
		}
	}
	return n
}
