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
