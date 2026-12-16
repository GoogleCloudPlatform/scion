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

package util

import (
	"bytes"
	"errors"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// SSHIdentity holds a project-scoped SSH private key and the pinned
// known_hosts lines for its remote host. Its formatted and logged forms
// never contain key material.
type SSHIdentity struct {
	PrivateKey  []byte     // OpenSSH private key PEM; never logged, never in env/argv
	KnownHosts  []byte     // known_hosts lines for the remote host ONLY
	StrictTmpfs bool       // When true, refuse non-tmpfs fallback (ErrNoHostTmpfs); used in-container
	PinnedHost  string     // Optional original hostname for HostKeyAlias (requires PinnedIP)
	PinnedPort  int        // Optional SSH port (0 or 22 uses bare HostKeyAlias; non-22 uses [host]:port)
	PinnedIP    netip.Addr // Optional vetted IP for Hostname (requires PinnedHost)
}

// String describes i without ever exposing PrivateKey or KnownHosts contents.
func (i SSHIdentity) String() string {
	keyState := "unset"
	if len(bytes.TrimSpace(i.PrivateKey)) > 0 {
		keyState = "set"
	}
	khState := "unset"
	if len(bytes.TrimSpace(i.KnownHosts)) > 0 {
		khState = "set"
	}
	return "SSHIdentity{privateKey:" + keyState + ", knownHosts:" + khState + "}"
}

// GoString is String, so %#v never prints key material.
func (i SSHIdentity) GoString() string { return i.String() }

// LogValue is String, so a logged SSHIdentity never carries key material.
func (i SSHIdentity) LogValue() slog.Value { return slog.StringValue(i.String()) }

var (
	errHostGitSSHNonSSHRemote   = errors.New("host-side ssh git: remote URL is not an ssh URL")
	errHostGitSSHIdentityEmpty  = errors.New("host-side ssh git: ssh identity private key is empty")
	errHostGitSSHKnownHostEmpty = errors.New("host-side ssh git: ssh identity known_hosts is empty")
	errHostGitSSHInvalidPin     = errors.New("host-side ssh git: invalid pinned SSH host or IP")
)

func noopSSHCleanup() {}

// hostGitKeyedSSHCommand returns the GIT_SSH_COMMAND used for keyed host-side
// SSH git commands (design §3.9.3). Only the two Scion-generated temp paths
// appear in the command, shell-quoted with shellQuote; no user-controlled
// strings are interpolated.
func hostGitKeyedSSHCommand(identityFile, knownHostsFile string) string {
	return "ssh -F " + shellQuote(os.DevNull) +
		" -o BatchMode=yes" +
		" -o IdentityAgent=none" +
		" -o IdentitiesOnly=yes" +
		" -o IdentityFile=" + shellQuote(identityFile) +
		" -o CertificateFile=none" +
		" -o PubkeyAuthentication=yes" +
		" -o GSSAPIAuthentication=no" +
		" -o HostbasedAuthentication=no" +
		" -o PasswordAuthentication=no" +
		" -o KbdInteractiveAuthentication=no" +
		" -o ControlMaster=no" +
		" -o ControlPath=none" +
		" -o ProxyCommand=none" +
		" -o ProxyJump=none" +
		" -o StrictHostKeyChecking=yes" +
		" -o UserKnownHostsFile=" + shellQuote(knownHostsFile) +
		" -o GlobalKnownHostsFile=" + shellQuote(os.DevNull) +
		" -o UpdateHostKeys=no" +
		" -o CanonicalizeHostname=no" +
		" -o ClearAllForwardings=yes" +
		" -o PermitLocalCommand=no"
}

// hostGitKeyedSSHCommandWithPin returns hostGitKeyedSSHCommand with validated
// HostKeyAlias and Hostname options appended when pinnedHost and pinnedIP are
// set, pinning OpenSSH's TCP connection to the vetted IP while preserving
// StrictHostKeyChecking=yes against the original hostname in known_hosts.
func hostGitKeyedSSHCommandWithPin(identityFile, knownHostsFile, pinnedHost, pinnedIP string) string {
	cmd := hostGitKeyedSSHCommand(identityFile, knownHostsFile)
	if pinnedHost != "" && pinnedIP != "" {
		cmd += " -o HostKeyAlias=" + shellQuote(pinnedHost) +
			" -o Hostname=" + shellQuote(pinnedIP)
	}
	return cmd
}

// validateSSHPinnedTarget validates optional PinnedHost, PinnedPort, and
// PinnedIP fields on SSHIdentity. Either all must be unset, or PinnedHost must
// be a strict RFC-1123 ASCII hostname (<=253 bytes, labels [A-Za-z0-9-], no
// leading/trailing '-'), PinnedPort must be 0 or 1..65535, and PinnedIP must
// be a valid, zone-free netip.Addr. For non-22 ports, the returned HostKeyAlias
// uses OpenSSH's [host]:port known_hosts convention so StrictHostKeyChecking
// matches bracketed port-qualified known_hosts entries.
func validateSSHPinnedTarget(host string, port int, ip netip.Addr) (string, string, error) {
	hasHost := host != ""
	hasIP := ip.IsValid()
	if !hasHost && !hasIP {
		if port != 0 {
			return "", "", errHostGitSSHInvalidPin
		}
		return "", "", nil
	}
	if !hasHost || !hasIP {
		return "", "", errHostGitSSHInvalidPin
	}
	if port < 0 || port > 65535 {
		return "", "", errHostGitSSHInvalidPin
	}
	if ip.Zone() != "" {
		return "", "", errHostGitSSHInvalidPin
	}
	if !isStrictSSHHostname(host) {
		return "", "", errHostGitSSHInvalidPin
	}
	alias := host
	if port != 0 && port != 22 {
		alias = "[" + host + "]:" + strconv.Itoa(port)
	}
	return alias, ip.Unmap().String(), nil
}

func isStrictSSHHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if host[0] == '-' || host[len(host)-1] == '-' || host[0] == '.' || host[len(host)-1] == '.' {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			if !isAlphaNum && c != '-' {
				return false
			}
		}
	}
	return true
}

// HostGitRemoteEnvSSH is the SSH sibling of HostGitRemoteEnv. It is used only
// when remoteURL is an SSH form (ssh:// or scp-style [user@]host:path). It
// returns the HostGitRemoteEnv-equivalent environment (with no HTTPS token and
// SSH_AUTH_SOCK dropped) with GIT_SSH_COMMAND replaced by the keyed command
// pointing at an ephemeral 0700 private directory holding the key and pinned
// known_hosts files (0600, O_EXCL).
//
// The returned cleanup removes that private directory. It is always non-nil
// and idempotent, even on error paths; callers should defer cleanup().
func HostGitRemoteEnvSSH(base []string, remoteURL string, ident *SSHIdentity) (env []string, cleanup func(), err error) {
	if !isSSHRemoteURL(remoteURL) {
		return nil, noopSSHCleanup, errHostGitSSHNonSSHRemote
	}
	if ident == nil || len(bytes.TrimSpace(ident.PrivateKey)) == 0 {
		return nil, noopSSHCleanup, errHostGitSSHIdentityEmpty
	}
	if len(bytes.TrimSpace(ident.KnownHosts)) == 0 {
		return nil, noopSSHCleanup, errHostGitSSHKnownHostEmpty
	}
	pinnedHost, pinnedIP, err := validateSSHPinnedTarget(ident.PinnedHost, ident.PinnedPort, ident.PinnedIP)
	if err != nil {
		return nil, noopSSHCleanup, err
	}

	idPath, khPath, dirCleanup, err := writeHostGitSSHFiles(ident)
	if err != nil {
		return nil, noopSSHCleanup, err
	}

	env = HostGitRemoteEnv(base, remoteURL, "")
	keyedCmd := "GIT_SSH_COMMAND=" + hostGitKeyedSSHCommandWithPin(idPath, khPath, pinnedHost, pinnedIP)
	replaced := false
	for i, kv := range env {
		if strings.HasPrefix(kv, "GIT_SSH_COMMAND=") {
			env[i] = keyedCmd
			replaced = true
		}
	}
	if !replaced {
		env = append(env, keyedCmd)
	}
	return env, dirCleanup, nil
}

// isSSHRemoteURL reports whether raw is an ssh:// URL or an scp-style
// [user@]host:path address. It rejects HTTPS, HTTP, git://, file://, local
// paths, git remote-helper forms (<transport>::<addr>), control characters,
// surrounding whitespace, and leading dashes.
func isSSHRemoteURL(raw string) bool {
	if raw == "" || raw != strings.TrimSpace(raw) || strings.HasPrefix(raw, "-") || isGitRemoteHelperForm(raw) {
		return false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if strings.Contains(raw, "://") {
		scheme, _, hasScheme := strings.Cut(raw, "://")
		if !hasScheme {
			return false
		}
		switch strings.ToLower(scheme) {
		case "ssh", "git+ssh", "ssh+git":
		default:
			return false
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Opaque != "" ||
			strings.HasPrefix(u.Hostname(), "-") ||
			(u.User != nil && strings.HasPrefix(u.User.Username(), "-")) {
			return false
		}
		return true
	}
	// scp-style: [user@]host:path (or [user@][ipv6]:path) where the host/path
	// separator ':' precedes any '/' or '\'.
	hostPart, pathPart, ok := splitSCPRemote(raw)
	if !ok || pathPart == "" {
		return false
	}
	if at := strings.LastIndex(hostPart, "@"); at >= 0 {
		user := hostPart[:at]
		if user == "" || strings.HasPrefix(user, "-") || strings.ContainsAny(user, "@:") {
			return false
		}
		hostPart = hostPart[at+1:]
	}
	host := strings.TrimSuffix(strings.TrimPrefix(hostPart, "["), "]")
	// A one-letter host is a Windows drive letter ("C:/repos/x").
	if host == "" || strings.HasPrefix(host, "-") || len(host) == 1 {
		return false
	}
	return true
}

// splitSCPRemote splits an scp-style "[user@]host:path" or "[user@][ipv6]:path"
// string into its hostPart (including any "user@") and pathPart.
func splitSCPRemote(raw string) (hostPart, pathPart string, ok bool) {
	// Reject any '/' or '\' before the host/path separator.
	if openBracket := strings.Index(raw, "["); openBracket >= 0 {
		if strings.ContainsAny(raw[:openBracket], `/\`) {
			return "", "", false
		}
		closeBracket := strings.Index(raw[openBracket:], "]")
		if closeBracket < 0 {
			return "", "", false
		}
		closeIdx := openBracket + closeBracket
		if closeIdx+1 >= len(raw) || raw[closeIdx+1] != ':' {
			return "", "", false
		}
		return raw[:closeIdx+1], raw[closeIdx+2:], true
	}
	colon := strings.Index(raw, ":")
	if colon <= 0 || strings.ContainsAny(raw[:colon], `/\`) || colon == len(raw)-1 {
		return "", "", false
	}
	return raw[:colon], raw[colon+1:], true
}

// isGitRemoteHelperForm reports whether raw is git's "<transport>::<address>"
// form (e.g. ext::, fd::).
func isGitRemoteHelperForm(raw string) bool {
	i := 0
	for i < len(raw) {
		c := raw[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (i == 0 || ((c < '0' || c > '9') && c != '+' && c != '-' && c != '.')) {
			break
		}
		i++
	}
	return i > 0 && strings.HasPrefix(raw[i:], "::")
}
