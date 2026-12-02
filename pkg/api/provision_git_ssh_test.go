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

package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestProvisionGitSSH_JSONRoundTrip(t *testing.T) {
	type wrapper struct {
		Name   string           `json:"name"`
		GitSSH *ProvisionGitSSH `json:"git_ssh,omitempty"`
	}

	const fakeKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nSECRET-KEY-MATERIAL-DO-NOT-LOG\n-----END OPENSSH PRIVATE KEY-----\n"
	const fakeKH = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"

	in := wrapper{
		Name: "agent-1",
		GitSSH: &ProvisionGitSSH{
			Key:        fakeKey,
			KnownHosts: fakeKH,
			Remote:     "git@github.com:org/repo.git",
			Version:    3,
		},
	}

	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if !strings.Contains(string(raw), `"git_ssh":`) {
		t.Fatalf("expected git_ssh wire key, got %s", raw)
	}

	var out wrapper
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if out.GitSSH == nil {
		t.Fatalf("expected non-nil GitSSH after round-trip")
	}
	if out.GitSSH.Key != fakeKey {
		t.Errorf("Key mismatch after round-trip")
	}
	if out.GitSSH.KnownHosts != fakeKH {
		t.Errorf("KnownHosts = %q, want %q", out.GitSSH.KnownHosts, fakeKH)
	}
	if out.GitSSH.Remote != "git@github.com:org/repo.git" {
		t.Errorf("Remote = %q, want %q", out.GitSSH.Remote, "git@github.com:org/repo.git")
	}
	if out.GitSSH.Version != 3 {
		t.Errorf("Version = %d, want 3", out.GitSSH.Version)
	}

	// Nil GitSSH is omitted on the wire (experiment-off byte-identical invariant).
	emptyRaw, err := json.Marshal(wrapper{Name: "agent-2"})
	if err != nil {
		t.Fatalf("json.Marshal(empty) failed: %v", err)
	}
	if strings.Contains(string(emptyRaw), "git_ssh") {
		t.Errorf("expected nil GitSSH to be omitted, got %s", emptyRaw)
	}
}

func TestProvisionGitSSH_RedactedInFormatAndLogs(t *testing.T) {
	const sentinelKey = "SUPER-SECRET-OPENSSH-PRIVATE-KEY-SENTINEL-98765"
	p := ProvisionGitSSH{
		Key:        sentinelKey,
		KnownHosts: "example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n",
		Version:    7,
	}

	for _, tc := range []struct {
		name string
		got  string
	}{
		{"String value", p.String()},
		{"String ptr", (&p).String()},
		{"GoString value", p.GoString()},
		{"GoString ptr", (&p).GoString()},
		{"%s value", fmt.Sprintf("val=%s", p)},
		{"%v value", fmt.Sprintf("%v", p)},
		{"%+v value", fmt.Sprintf("%+v", p)},
		{"%#v value", fmt.Sprintf("%#v", p)},
		{"%s ptr", fmt.Sprintf("ptr=%s", &p)},
		{"%v ptr", fmt.Sprintf("%v", &p)},
		{"%+v ptr", fmt.Sprintf("%+v", &p)},
		{"%#v ptr", fmt.Sprintf("%#v", &p)},
		{"struct %+v", fmt.Sprintf("%+v", struct{ GitSSH *ProvisionGitSSH }{GitSSH: &p})},
		{"struct %#v", fmt.Sprintf("%#v", struct{ GitSSH *ProvisionGitSSH }{GitSSH: &p})},
	} {
		if strings.Contains(tc.got, sentinelKey) {
			t.Errorf("%s leaked private key: %q", tc.name, tc.got)
		}
		if !strings.Contains(tc.got, "REDACTED") {
			t.Errorf("%s expected REDACTED marker, got %q", tc.name, tc.got)
		}
	}

	// slog text and JSON handlers must redact both value and pointer.
	for _, tc := range []struct {
		name    string
		handler func(*bytes.Buffer) slog.Handler
	}{
		{"text", func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) }},
		{"json", func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) }},
	} {
		var buf bytes.Buffer
		logger := slog.New(tc.handler(&buf))
		logger.Info("dispatch", "val", p, "ptr", &p, "nil_ptr", (*ProvisionGitSSH)(nil))
		out := buf.String()
		if strings.Contains(out, sentinelKey) {
			t.Errorf("slog %s leaked private key: %s", tc.name, out)
		}
		if !strings.Contains(out, "version") {
			t.Errorf("slog %s expected version attribute, got: %s", tc.name, out)
		}
	}
}
