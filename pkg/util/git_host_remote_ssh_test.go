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
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"testing"
)

// Mutation-catching exact-string test for hostGitKeyedSSHCommand (design §3.9.3),
// matching TestHostGitAnonSSHCommand. Deleting or altering any option fails this test.
func TestHostGitKeyedSSHCommand(t *testing.T) {
	idFile := "/tmp/scion-ssh-dir with space/a'b/id"
	khFile := "/tmp/scion-ssh-dir with space/a'b/kh"
	got := hostGitKeyedSSHCommand(idFile, khFile)
	want := "ssh -F " + shellQuote(os.DevNull) +
		" -o BatchMode=yes" +
		" -o IdentityAgent=none" +
		" -o IdentitiesOnly=yes" +
		" -o IdentityFile=" + shellQuote(idFile) +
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
		" -o UserKnownHostsFile=" + shellQuote(khFile) +
		" -o GlobalKnownHostsFile=" + shellQuote(os.DevNull) +
		" -o UpdateHostKeys=no" +
		" -o CanonicalizeHostname=no" +
		" -o ClearAllForwardings=yes" +
		" -o PermitLocalCommand=no"
	if got != want {
		t.Errorf("hostGitKeyedSSHCommand =\n%q\nwant\n%q", got, want)
	}
	for _, bad := range []string{"StrictHostKeyChecking=no", "accept-new", "IdentityFile=none", "PubkeyAuthentication=no"} {
		if strings.Contains(got, bad) {
			t.Errorf("hostGitKeyedSSHCommand must not contain %q", bad)
		}
	}
}

// SSHIdentity never exposes PrivateKey or KnownHosts bytes in any formatted or
// logged representation.
func TestSSHIdentity_Redaction(t *testing.T) {
	const keyMarker = "PRIVATE-KEY-SECRET-MARKER"
	const khMarker = "KNOWN-HOSTS-MARKER"
	ident := SSHIdentity{
		PrivateKey: []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n" + keyMarker + "\n-----END OPENSSH PRIVATE KEY-----\n"),
		KnownHosts: []byte("example.com ssh-ed25519 " + khMarker + "\n"),
	}

	var forms []string
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		forms = append(forms, fmt.Sprintf(f, ident), fmt.Sprintf(f, &ident))
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("m", "val", ident, "ptr", &ident)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("m", "val", ident, "ptr", &ident)
	forms = append(forms, buf.String())

	for _, s := range forms {
		if strings.Contains(s, keyMarker) || strings.Contains(s, khMarker) {
			t.Errorf("formatted SSHIdentity leaks sensitive material: %s", s)
		}
	}
	if got, want := ident.String(), "SSHIdentity{privateKey:set, knownHosts:set}"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
	if got, want := (SSHIdentity{}).String(), "SSHIdentity{privateKey:unset, knownHosts:unset}"; got != want {
		t.Errorf("empty String() = %q, want %q", got, want)
	}
	var nilPtr *SSHIdentity
	if got := fmt.Sprintf("%v", nilPtr); got != "<nil>" {
		t.Errorf("nil pointer %%v = %q, want <nil>", got)
	}
}

// D11 and input validation: HostGitRemoteEnvSSH refuses non-SSH URLs (including
// HTTPS and git://), nil/empty PrivateKey, and empty KnownHosts, returning a
// non-nil idempotent cleanup and never leaking key bytes in errors.
func TestHostGitRemoteEnvSSH_RefusesInvalidInputs(t *testing.T) {
	const keyMarker = "SECRET-KEY-BYTES-DO-NOT-LEAK"
	validIdent := &SSHIdentity{
		PrivateKey: []byte(keyMarker),
		KnownHosts: []byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"),
	}

	nonSSH := []string{
		"",
		"https://github.com/org/repo.git",
		"http://github.com/org/repo.git",
		"git://github.com/org/repo.git",
		"file:///srv/repo.git",
		"/srv/repo.git",
		"./repo.git",
		"rsync://git@github.com/org/repo.git",
		"ext::sh -c id",
		"-oProxyCommand=id:repo",
		"ssh://-oProxyCommand=id/repo",
		" ssh://git@github.com/org/repo.git",
		"C:/repos/repo.git",
	}
	for _, u := range nonSSH {
		t.Run("non-ssh/"+u, func(t *testing.T) {
			env, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), u, validIdent)
			if cleanup == nil {
				t.Fatalf("cleanup must be non-nil on error")
			}
			cleanup()
			cleanup() // idempotent
			if env != nil {
				t.Errorf("env must be nil on error")
			}
			if !errors.Is(err, errHostGitSSHNonSSHRemote) {
				t.Errorf("err = %v, want errHostGitSSHNonSSHRemote", err)
			}
			if err != nil && strings.Contains(err.Error(), keyMarker) {
				t.Errorf("error leaked key bytes")
			}
		})
	}

	for _, u := range []string{
		"ssh://git@github.com/org/repo.git",
		"SSH://git@github.com/org/repo.git",
		"git+ssh://git@github.com/org/repo.git",
		"ssh+git://git@github.com/org/repo.git",
		"git@github.com:org/repo.git",
	} {
		if !isSSHRemoteURL(u) {
			t.Errorf("isSSHRemoteURL(%q) = false, want true", u)
		}
	}

	t.Run("nil-identity", func(t *testing.T) {
		_, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "ssh://git@github.com/org/repo.git", nil)
		if cleanup == nil {
			t.Fatalf("cleanup must be non-nil")
		}
		cleanup()
		if !errors.Is(err, errHostGitSSHIdentityEmpty) {
			t.Errorf("err = %v, want errHostGitSSHIdentityEmpty", err)
		}
	})

	t.Run("empty-private-key", func(t *testing.T) {
		_, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@github.com:org/repo.git", &SSHIdentity{
			PrivateKey: []byte("  \n"),
			KnownHosts: validIdent.KnownHosts,
		})
		if cleanup == nil {
			t.Fatalf("cleanup must be non-nil")
		}
		cleanup()
		if !errors.Is(err, errHostGitSSHIdentityEmpty) {
			t.Errorf("err = %v, want errHostGitSSHIdentityEmpty", err)
		}
	})

	t.Run("empty-known-hosts", func(t *testing.T) {
		_, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@github.com:org/repo.git", &SSHIdentity{
			PrivateKey: validIdent.PrivateKey,
			KnownHosts: []byte("  \t\n"),
		})
		if cleanup == nil {
			t.Fatalf("cleanup must be non-nil")
		}
		cleanup()
		if !errors.Is(err, errHostGitSSHKnownHostEmpty) {
			t.Errorf("err = %v, want errHostGitSSHKnownHostEmpty", err)
		}
		if err != nil && strings.Contains(err.Error(), keyMarker) {
			t.Errorf("error leaked key bytes")
		}
	})
}

func TestHostGitRemoteEnvSSH_PinnedHostIPValidation(t *testing.T) {
	validIdent := func(host string, port int, ip netip.Addr) *SSHIdentity {
		return &SSHIdentity{
			PrivateKey: []byte("-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----\n"),
			KnownHosts: []byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"),
			PinnedHost: host,
			PinnedPort: port,
			PinnedIP:   ip,
		}
	}

	// Valid IPv4, IPv6, IPv4-mapped IPv6 (formatted unmapped), default port 22, and non-22 port.
	for _, tc := range []struct {
		name      string
		host      string
		port      int
		ip        netip.Addr
		wantAlias string
		wantIP    string
	}{
		{
			name:      "ipv4-default-port",
			host:      "git.example.com",
			port:      0,
			ip:        netip.MustParseAddr("93.184.216.34"),
			wantAlias: "git.example.com",
			wantIP:    "93.184.216.34",
		},
		{
			name:      "ipv4-explicit-port-22",
			host:      "git.example.com",
			port:      22,
			ip:        netip.MustParseAddr("93.184.216.34"),
			wantAlias: "git.example.com",
			wantIP:    "93.184.216.34",
		},
		{
			name:      "ipv4-non-default-port",
			host:      "git.example.com",
			port:      2222,
			ip:        netip.MustParseAddr("93.184.216.34"),
			wantAlias: "[git.example.com]:2222",
			wantIP:    "93.184.216.34",
		},
		{
			name:      "ipv6",
			host:      "git.example.com",
			port:      22,
			ip:        netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
			wantAlias: "git.example.com",
			wantIP:    "2606:2800:220:1:248:1893:25c8:1946",
		},
		{
			name:      "ipv4-mapped-ipv6-unmapped",
			host:      "git-1.example.com",
			port:      2222,
			ip:        netip.MustParseAddr("::ffff:93.184.216.34"),
			wantAlias: "[git-1.example.com]:2222",
			wantIP:    "93.184.216.34",
		},
	} {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			env, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@git.example.com:org/repo.git", validIdent(tc.host, tc.port, tc.ip))
			if err != nil {
				t.Fatalf("HostGitRemoteEnvSSH: %v", err)
			}
			defer cleanup()

			var sshCmd string
			for _, kv := range env {
				if strings.HasPrefix(kv, "GIT_SSH_COMMAND=") {
					sshCmd = strings.TrimPrefix(kv, "GIT_SSH_COMMAND=")
					break
				}
			}
			wantSuffix := " -o HostKeyAlias=" + shellQuote(tc.wantAlias) + " -o Hostname=" + shellQuote(tc.wantIP)
			if !strings.HasSuffix(sshCmd, wantSuffix) {
				t.Fatalf("GIT_SSH_COMMAND = %q, want suffix %q", sshCmd, wantSuffix)
			}
			if !strings.Contains(sshCmd, "-o StrictHostKeyChecking=yes") {
				t.Fatalf("GIT_SSH_COMMAND lost StrictHostKeyChecking=yes: %q", sshCmd)
			}
			if !strings.Contains(sshCmd, "-o ProxyCommand=none") {
				t.Fatalf("GIT_SSH_COMMAND lost ProxyCommand=none: %q", sshCmd)
			}
		})
	}

	// Invalid / partial / zoned / metacharacter pins must fail closed.
	invalidCases := []struct {
		name string
		host string
		port int
		ip   netip.Addr
	}{
		{name: "host-without-ip", host: "git.example.com"},
		{name: "ip-without-host", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "port-without-host-or-ip", port: 2222},
		{name: "negative-port", host: "git.example.com", port: -1, ip: netip.MustParseAddr("93.184.216.34")},
		{name: "port-above-65535", host: "git.example.com", port: 65536, ip: netip.MustParseAddr("93.184.216.34")},
		{name: "zoned-ipv6", host: "git.example.com", ip: netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946%eth0")},
		{name: "leading-dash-host", host: "-oProxyCommand=id", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "trailing-dash-label", host: "bad-.example.com", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "empty-label", host: "a..b.example.com", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "space-in-host", host: "a b.example.com", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "semicolon-in-host", host: "a;id.example.com", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "quote-in-host", host: "a'b.example.com", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "percent-in-host", host: "a%h.example.com", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "dollar-in-host", host: "$(id).example.com", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "colon-in-host", host: "git.example.com:22", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "slash-in-host", host: "git.example.com/org", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "overlong-host", host: strings.Repeat("a.", 127) + "a", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "overlong-label", host: strings.Repeat("a", 64) + ".example.com", ip: netip.MustParseAddr("93.184.216.34")},
		{name: "non-ascii-host", host: "café.example.com", ip: netip.MustParseAddr("93.184.216.34")},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, cleanup, err := HostGitRemoteEnvSSH(hostAuthEnv(), "git@git.example.com:org/repo.git", validIdent(tc.host, tc.port, tc.ip))
			if cleanup == nil {
				t.Fatalf("cleanup must be non-nil")
			}
			cleanup()
			if !errors.Is(err, errHostGitSSHInvalidPin) {
				t.Fatalf("err = %v, want errHostGitSSHInvalidPin", err)
			}
		})
	}
}
