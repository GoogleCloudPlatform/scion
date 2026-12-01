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

// Package scm provides leaf-level SCM provider metadata shared across Scion.
// It must remain a leaf package and import nothing from pkg/config, pkg/agent,
// or pkg/hub.
package scm

import (
	"fmt"
	"strings"
)

type bundledHostKey struct {
	host string
	port int
	keys []string // "<key-type> <base64-public-key>" entries
}

// bundledSSHHostKeys holds the published SSH host public keys for supported
// SaaS SCM providers. Each provider's SHA256 fingerprints are verified
// independently in known_hosts_test.go against the provider's published docs.
//
// Sources:
//   - GitHub (github.com):
//     https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints
//     https://api.github.com/meta
//   - GitLab (gitlab.com, altssh.gitlab.com:443):
//     https://docs.gitlab.com/user/gitlab_com/#ssh-host-keys-fingerprints
//   - Bitbucket Cloud (bitbucket.org, altssh.bitbucket.org:443):
//     https://support.atlassian.com/bitbucket-cloud/docs/configure-ssh-and-two-step-verification/
//     https://bitbucket.org/site/ssh
//   - Azure DevOps (ssh.dev.azure.com):
//     https://learn.microsoft.com/en-us/azure/devops/repos/git/use-ssh-keys-to-authenticate
var (
	githubHostKeys = []string{
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl",
		"ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBEmKSENjQEezOmxkZMy7opKgwFB9nkt5YRrYMjNuG5N87uRgg6CLrbo5wAdT/y6v0mKV0U2w0WZ2YB/++Tpockg=",
		"ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQCj7ndNxQowgcQnjshcLrqPEiiphnt+VTTvDP6mHBL9j1aNUkY4Ue1gvwnGLVlOhGeYrnZaMgRK6+PKCUXaDbC7qtbW8gIkhL7aGCsOr/C56SJMy/BCZfxd1nWzAOxSDPgVsmerOBYfNqltV9/hWCqBywINIR+5dIg6JTJ72pcEpEjcYgXkE2YEFXV1JHnsKgbLWNlhScqb2UmyRkQyytRLtL+38TGxkxCflmO+5Z8CSSNY7GidjMIZ7Q4zMjA2n1nGrlTDkzwDCsw+wqFPGQA179cnfGWOWRVruj16z6XyvxvjJwbz0wQZ75XK5tKSb7FNyeIEs4TT4jk+S4dhPeAUC5y+bDYirYgM4GC7uEnztnZyaVWQ7B381AK4Qdrwt51ZqExKbQpTUNn+EjqoTwvqNj4kqx5QUCI0ThS/YkOxJCXmPUWZbhjpCg56i+2aB6CmK2JGhn57K5mj0MNdBXA4/WnwH6XoPWJzK5Nyu2zB3nAZp+S5hpQs+p1vN1/wsjk=",
	}

	gitlabHostKeys = []string{
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAfuCHKVTjquxvt6CM6tdG4SLp1Btn/nOeHHE5UOzRdf",
		"ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBFSMqzJeV9rUzU4kWitGjeR4PWSa29SPqJ1fVkhtj3Hw9xjLVXVYrU9QlYWrOLXBpQ6KWjbjTDTdDkoohFzgbEY=",
		"ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQCsj2bNKTBSpIYDEGk9KxsGh3mySTRgMtXL583qmBpzeQ+jqCMRgBqB98u3z++J1sKlXHWfM9dyhSevkMwSbhoR8XIq/U0tCNyokEi/ueaBMCvbcTHhO7FcwzY92WK4Yt0aGROY5qX2UKSeOvuP4D6TPqKF1onrSzH9bx9XUf2lEdWT/ia1NEKjunUqu1xOB/StKDHMoX4/OKyIzuS0q/T1zOATthvasJFoPrAjkohTyaDUz2LN5JoH839hViyEG82yB+MjcFV5MU3N1l1QL3cVUCh93xSaua1N85qivl+siMkPGbO5xR/En4iEY6K2XPASUEMaieWVNTRCtJ4S8H+9",
	}

	bitbucketHostKeys = []string{
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIazEu89wgQZ4bqs3d63QSMzYVa0MuJ2e2gKTKqu+UUO",
		"ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBPIQmuzMBuKdWeF4+a2sjSSpBK0iqitSQ+5BM9KhpexuGt20JpTVM7u5BDZngncgrqDMbWdxMWWOGtZ9UgbqgZE=",
		"ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQDQeJzhupRu0u0cdegZIa8e86EG2qOCsIsD1Xw0xSeiPDlCr7kq97NLmMbpKTX6Esc30NuoqEEHCuc7yWtwp8dI76EEEB1VqY9QJq6vk+aySyboD5QF61I/1WeTwu+deCbgKMGbUijeXhtfbxSxm6JwGrXrhBdofTsbKRUsrN1WoNgUa8uqN1Vx6WAJw1JHPhglEGGHea6QICwJOAr/6mrui/oB7pkaWKHj3z7d1IC4KWLtY47elvjbaTlkN04Kc/5LFEirorGYVbt15kAUlqGM65pk6ZBxtaO3+30LVlORZkxOh+LKL/BvbZ/iRNhItLqNyieoQj/uh/7Iv4uyH/cV/0b4WDSd3DptigWq84lJubb9t/DnZlrJazxyDCulTmKdOR7vs9gMTo+uoIrPSb8ScTtvw65+odKAlBj59dhnVp9zd7QUojOpXlL62Aw56U4oO+FALuevvMjiWeavKhJqlR7i5n9srYcrNV7ttmDw7kf/97P5zauIhxcjX+xHv4M=",
	}

	azureDevOpsHostKeys = []string{
		"ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQC7Hr1oTWqNqOlzGJOfGJ4NakVyIzf1rXYd4d7wo6jBlkLvCA4odBlL0mDUyZ0/QUfTTqeu+tm22gOsv+VrVTMk6vwRU75gY/y9ut5Mb3bR5BV58dKXyq9A9UeB5Cakehn5Zgm6x1mKoVyf+FFn26iYqXJRgzIZZcZ5V6hrE0Qg39kZm4az48o0AUbf6Sp4SLdvnuMa2sVNwHBboS7EJkm57XQPVU3/QpyNLHbWDdzwtrlS+ez30S3AdYhLKEOxAG8weOnyrtLJAUen9mTkol8oII1edf7mWWbWVf0nBmly21+nZcmCTISQBtdcyPaEno7fFQMDD26/s0lfKob4Kw8H",
	}

	bundledSSHHostKeys = []bundledHostKey{
		{host: "github.com", port: 22, keys: githubHostKeys},
		{host: "gitlab.com", port: 22, keys: gitlabHostKeys},
		{host: "altssh.gitlab.com", port: 443, keys: gitlabHostKeys},
		{host: "bitbucket.org", port: 22, keys: bitbucketHostKeys},
		{host: "altssh.bitbucket.org", port: 443, keys: bitbucketHostKeys},
		{host: "ssh.dev.azure.com", port: 22, keys: azureDevOpsHostKeys},
	}
)

// BundledKnownHosts returns pinned OpenSSH known_hosts lines for well-known
// SaaS SCM hosts (github.com, gitlab.com, altssh.gitlab.com:443,
// bitbucket.org, altssh.bitbucket.org:443, ssh.dev.azure.com).
//
// A port of 0 is treated as the default SSH port (22). Non-22 ports are
// formatted in OpenSSH's "[host]:port" notation. Returns ok=false if the
// host/port pair is not bundled.
func BundledKnownHosts(host string, port int) (lines []string, ok bool) {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return nil, false
	}
	if port == 0 {
		port = 22
	}
	if port < 0 || port > 65535 {
		return nil, false
	}
	for _, entry := range bundledSSHHostKeys {
		if entry.host == h && entry.port == port {
			hostField := entry.host
			if entry.port != 22 {
				hostField = fmt.Sprintf("[%s]:%d", entry.host, entry.port)
			}
			out := make([]string, len(entry.keys))
			for i, k := range entry.keys {
				out[i] = hostField + " " + k
			}
			return out, true
		}
	}
	return nil, false
}
