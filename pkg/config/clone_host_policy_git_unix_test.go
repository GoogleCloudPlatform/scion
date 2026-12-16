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

//go:build unix

package config

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCheckCloneHostAllowed_DifferentialAgainstGit verifies that for every
// accepted clone URL in the table, the host (and port) parsed by
// CheckCloneHostAllowed agrees with the host (and port) that local git itself
// parses and would contact — using non-network local probes only.
func TestCheckCloneHostAllowed_DifferentialAgainstGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	allowlist, err := NormalizeAllowedCloneHosts([]string{
		"allowed.example",
		"ghe.corp.internal:2222",
		"mirror.corp.internal:443",
		"10.0.0.5",
		"[2001:db8::1]",
		"[2001:db8::2]:2222",
	})
	require.NoError(t, err)

	// Prepare a local non-network SSH probe script that prints its argv and exits.
	tmpDir := t.TempDir()
	sshProbe := filepath.Join(tmpDir, "ssh-probe.sh")
	require.NoError(t, os.WriteFile(sshProbe, []byte("#!/bin/sh\nfor a in \"$@\"; do printf 'ARG:%s\\n' \"$a\" >&2; done\nexit 99\n"), 0o755))

	// Prepare a local non-network credential helper script that echoes git's
	// parsed credential_from_url key=value lines and exits non-zero.
	credProbe := filepath.Join(tmpDir, "cred-probe.sh")
	require.NoError(t, os.WriteFile(credProbe, []byte("#!/bin/sh\ncat >&2\nexit 1\n"), 0o755))

	cases := []struct {
		name  string
		url   string
		probe string // "cred" (https/git) or "ssh" (ssh/scp)
	}{
		{"https plain", "https://allowed.example/acme/repo.git", "cred"},
		{"https uppercase host", "https://ALLOWED.EXAMPLE/acme/repo.git", "cred"},
		{"https trailing dot", "https://allowed.example./acme/repo.git", "cred"},
		{"https explicit default port", "https://allowed.example:443/acme/repo.git", "cred"},
		{"https token user", "https://token@allowed.example/acme/repo.git", "cred"},
		{"https user and token", "https://x-access-token:ghp_abc123._~-@allowed.example/acme/repo.git", "cred"},
		{"https trailing slash", "https://allowed.example/acme/repo.git/", "cred"},
		{"https nested gitlab subgroup", "https://allowed.example/corp/platform/service.git", "cred"},
		{"https pinned port 443", "https://mirror.corp.internal:443/acme/repo.git", "cred"},
		{"https ipv4", "https://10.0.0.5/acme/repo.git", "cred"},
		{"https ipv6", "https://[2001:0db8::1]/acme/repo.git", "cred"},
		{"git plain", "git://allowed.example/acme/repo.git", "cred"},
		{"git explicit default port", "git://allowed.example:9418/acme/repo.git", "cred"},
		{"ssh plain", "ssh://allowed.example/acme/repo.git", "ssh"},
		{"ssh with user", "ssh://git@allowed.example/acme/repo.git", "ssh"},
		{"ssh explicit default port", "ssh://git@allowed.example:22/acme/repo.git", "ssh"},
		{"ssh custom port", "ssh://git@ghe.corp.internal:2222/acme/repo.git", "ssh"},
		{"ssh uppercase and trailing dot", "ssh://git@ALLOWED.EXAMPLE./acme/repo.git", "ssh"},
		{"ssh ipv6 custom port", "ssh://git@[2001:0db8::2]:2222/acme/repo.git", "ssh"},
		{"scp plain", "git@allowed.example:acme/repo.git", "ssh"},
		{"scp uppercase and trailing dot", "git@ALLOWED.EXAMPLE.:acme/repo.git", "ssh"},
		{"scp ipv4", "git@10.0.0.5:acme/repo.git", "ssh"},
		{"scp ipv6", "git@[2001:0db8::1]:acme/repo.git", "ssh"},
	}

	baseEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmpDir,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, CheckCloneHostAllowed(tc.url, allowlist), "policy must allow %s", tc.url)
			target, ok := parseCloneURLTarget(tc.url)
			require.True(t, ok, "parseCloneURLTarget must succeed for %s", tc.url)

			switch tc.probe {
			case "ssh":
				cmd := exec.Command("git", "ls-remote", tc.url)
				cmd.Env = append(append([]string{}, baseEnv...),
					"GIT_SSH_VARIANT=ssh",
					"GIT_SSH_COMMAND="+sshProbe,
				)
				out, _ := cmd.CombinedOutput()
				gitHost, gitPort := parseGitSSHProbeOutput(t, string(out))
				assert.Equal(t, target.host, gitHost, "host mismatch for %s (git output: %s)", tc.url, string(out))
				if gitPort != 0 {
					assert.Equal(t, target.port, gitPort, "port mismatch for %s", tc.url)
				} else {
					assert.Equal(t, 22, target.port, "default ssh port expected for %s", tc.url)
				}
			case "cred":
				cmd := exec.Command("git", "-c", "credential.helper=", "-c", "credential.helper=!"+credProbe, "credential", "fill")
				cmd.Env = baseEnv
				cmd.Stdin = strings.NewReader("url=" + tc.url + "\n\n")
				out, _ := cmd.CombinedOutput()
				gitHost, gitPort := parseGitCredentialProbeOutput(t, string(out))
				assert.Equal(t, target.host, gitHost, "host mismatch for %s (git output: %s)", tc.url, string(out))
				if gitPort != 0 {
					assert.Equal(t, target.port, gitPort, "port mismatch for %s", tc.url)
				}
			default:
				t.Fatalf("unknown probe kind %q", tc.probe)
			}
		})
	}
}

func parseGitSSHProbeOutput(t *testing.T, output string) (host string, port int) {
	t.Helper()
	var args []string
	for _, line := range strings.Split(output, "\n") {
		if arg, ok := strings.CutPrefix(line, "ARG:"); ok {
			args = append(args, arg)
		}
	}
	require.NotEmpty(t, args, "expected ssh probe args in output: %s", output)
	// Walk ssh options (-o <opt>, -p <port>); first non-option arg is [user@]host.
	var dest string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-o":
			i++
		case "-p":
			require.Less(t, i+1, len(args))
			p, err := strconv.Atoi(args[i+1])
			require.NoError(t, err)
			port = p
			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				continue
			}
			dest = args[i]
			i = len(args)
		}
	}
	require.NotEmpty(t, dest, "expected destination in ssh args: %v", args)
	if _, h, ok := strings.Cut(dest, "@"); ok {
		dest = h
	}
	return canonicalProbeHost(dest), port
}

func parseGitCredentialProbeOutput(t *testing.T, stderr string) (host string, port int) {
	t.Helper()
	var rawHost string
	for _, line := range strings.Split(stderr, "\n") {
		if h, ok := strings.CutPrefix(line, "host="); ok {
			rawHost = strings.TrimSpace(h)
			break
		}
	}
	require.NotEmpty(t, rawHost, "expected host= in git credential stderr: %s", stderr)
	if strings.HasPrefix(rawHost, "[") {
		closeIdx := strings.Index(rawHost, "]")
		require.Greater(t, closeIdx, 1, "malformed IPv6 host %q", rawHost)
		host = canonicalProbeHost(rawHost[1:closeIdx])
		if rest := rawHost[closeIdx+1:]; strings.HasPrefix(rest, ":") {
			p, err := strconv.Atoi(rest[1:])
			require.NoError(t, err)
			port = p
		}
		return host, port
	}
	if h, pStr, ok := strings.Cut(rawHost, ":"); ok {
		p, err := strconv.Atoi(pStr)
		require.NoError(t, err)
		return canonicalProbeHost(h), p
	}
	return canonicalProbeHost(rawHost), 0
}

func canonicalProbeHost(h string) string {
	h = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]"))
	if ip := net.ParseIP(h); ip != nil {
		return strings.ToLower(ip.String())
	}
	return strings.TrimSuffix(h, ".")
}
