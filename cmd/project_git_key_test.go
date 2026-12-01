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
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeProjectGitKeyService struct {
	hubclient.ProjectService
	key          *hubclient.ProjectGitSSHKey
	getErr       error
	putCalls     []*hubclient.PutProjectGitSSHKeyRequest
	deleteCalled bool
	scanResp     *hubclient.ScanProjectGitSSHKnownHostsResponse
	putKHCalls   []*hubclient.PutProjectGitSSHKnownHostsRequest
}

func (f *fakeProjectGitKeyService) GetGitSSHKey(_ context.Context, _ string) (*hubclient.ProjectGitSSHKey, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.key, nil
}

func (f *fakeProjectGitKeyService) PutGitSSHKey(_ context.Context, projectID string, req *hubclient.PutProjectGitSSHKeyRequest) (*hubclient.ProjectGitSSHKey, error) {
	f.putCalls = append(f.putCalls, req)
	nextVer := req.ExpectedVersion + 1
	f.key = &hubclient.ProjectGitSSHKey{
		ProjectID:   projectID,
		PublicKey:   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest",
		Fingerprint: "SHA256:testfingerprint",
		KeyType:     "ssh-ed25519",
		Version:     nextVer,
		CreatedAt:   time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC),
	}
	return f.key, nil
}

func (f *fakeProjectGitKeyService) DeleteGitSSHKey(_ context.Context, _ string) error {
	f.deleteCalled = true
	f.key = nil
	return nil
}

func (f *fakeProjectGitKeyService) ScanGitSSHKnownHosts(_ context.Context, _ string, _ *hubclient.ScanProjectGitSSHKnownHostsRequest) (*hubclient.ScanProjectGitSSHKnownHostsResponse, error) {
	return f.scanResp, nil
}

func (f *fakeProjectGitKeyService) PutGitSSHKnownHosts(_ context.Context, projectID string, req *hubclient.PutProjectGitSSHKnownHostsRequest) (*hubclient.ProjectGitSSHKnownHosts, error) {
	f.putKHCalls = append(f.putKHCalls, req)
	return &hubclient.ProjectGitSSHKnownHosts{
		ProjectID:        projectID,
		Version:          req.ExpectedVersion + 1,
		KnownHosts:       req.KnownHosts,
		KnownHostsSource: req.Source,
	}, nil
}

func TestProjectGitKey_AgentModeRefusal(t *testing.T) {
	assert.True(t, agentAllowed["project.git-key"], "parent project.git-key must be allowed for show")
	assert.True(t, agentAllowed["project.git-key.show"], "read-only show is agent-allowed")

	for _, sub := range []string{
		"project.git-key.generate",
		"project.git-key.set",
		"project.git-key.remove",
		"project.git-key.pin-host",
	} {
		assert.False(t, agentAllowed[sub], "mutation %s must be refused in agent mode", sub)
	}
}

func TestProjectGitKey_WindowsGateAllowed(t *testing.T) {
	for _, path := range []string{
		"project.git-key",
		"project.git-key.show",
		"project.git-key.generate",
		"project.git-key.set",
		"project.git-key.remove",
		"project.git-key.pin-host",
	} {
		assert.True(t, windowsAllowed[path], "%s must be in windowsAllowed", path)
	}
}

func TestProjectGitKey_CLIFlowsAndNoPrivateKeyOutput(t *testing.T) {
	ctx := context.Background()
	fake := &fakeProjectGitKeyService{
		scanResp: &hubclient.ScanProjectGitSSHKnownHostsResponse{
			Host:       "git.example.com",
			Port:       22,
			KnownHosts: "git.example.com ssh-ed25519 AAAAhost",
			Keys: []hubclient.ScannedSSHHostKey{{
				KeyType:        "ssh-ed25519",
				Fingerprint:    "SHA256:hostfp",
				PublicKey:      "ssh-ed25519 AAAAhost",
				KnownHostsLine: "git.example.com ssh-ed25519 AAAAhost",
			}},
		},
	}

	var out bytes.Buffer
	require.NoError(t, runProjectGitKeyGenerate(ctx, fake, "proj-1", false, 0, &out))
	assert.Contains(t, out.String(), "SHA256:testfingerprint")
	require.Len(t, fake.putCalls, 1)
	assert.True(t, fake.putCalls[0].Generate)
	assert.Equal(t, 0, fake.putCalls[0].ExpectedVersion)

	// Show prints public metadata.
	out.Reset()
	require.NoError(t, runProjectGitKeyShow(ctx, fake, "proj-1", &out))
	assert.Contains(t, out.String(), "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest")

	// Set uploads key and never prints private key bytes.
	const sentinelKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nSENTINEL-NEVER-PRINT-THIS\n-----END OPENSSH PRIVATE KEY-----\n"
	out.Reset()
	require.NoError(t, runProjectGitKeySet(ctx, fake, "proj-1", sentinelKey, true, 0, &out))
	assert.NotContains(t, out.String(), "SENTINEL-NEVER-PRINT-THIS")
	assert.NotContains(t, out.String(), "BEGIN OPENSSH PRIVATE KEY")
	require.Len(t, fake.putCalls, 2)
	assert.Equal(t, 1, fake.putCalls[1].ExpectedVersion)

	// Pin-host --scan without confirmation aborts without calling PutGitSSHKnownHosts.
	origFile, origScan, origClear, origYes, origVer := projectGitKeyPinHostFile, projectGitKeyPinHostScan, projectGitKeyPinHostClear, projectGitKeyPinHostYes, projectGitKeyPinHostExpectedVersion
	t.Cleanup(func() {
		projectGitKeyPinHostFile, projectGitKeyPinHostScan, projectGitKeyPinHostClear, projectGitKeyPinHostYes, projectGitKeyPinHostExpectedVersion = origFile, origScan, origClear, origYes, origVer
	})
	projectGitKeyPinHostFile = ""
	projectGitKeyPinHostScan = "git.example.com"
	projectGitKeyPinHostClear = false
	projectGitKeyPinHostYes = false
	projectGitKeyPinHostExpectedVersion = 0

	out.Reset()
	err := runProjectGitKeyPinHost(ctx, fake, "proj-1", nil, strings.NewReader("n\n"), &out)
	require.Error(t, err)
	assert.Contains(t, out.String(), "SHA256:hostfp")
	assert.Empty(t, fake.putKHCalls, "aborted scan must not persist known_hosts")

	// Confirming with 'y' persists known_hosts with source=scanned.
	out.Reset()
	require.NoError(t, runProjectGitKeyPinHost(ctx, fake, "proj-1", nil, strings.NewReader("y\n"), &out))
	require.Len(t, fake.putKHCalls, 1)
	assert.Equal(t, "scanned", fake.putKHCalls[0].Source)
	assert.Equal(t, 2, fake.putKHCalls[0].ExpectedVersion)

	// Remove deletes the key.
	out.Reset()
	require.NoError(t, runProjectGitKeyRemove(ctx, fake, "proj-1", &out))
	assert.True(t, fake.deleteCalled)
}

func TestParseScanHostPort_IPv6AndPorts(t *testing.T) {
	cases := []struct {
		raw      string
		wantHost string
		wantPort int
		wantErr  bool
	}{
		{"git.example.com", "git.example.com", 22, false},
		{"git.example.com:2222", "git.example.com", 2222, false},
		{"[::1]:2222", "::1", 2222, false},
		{"[::1]", "::1", 22, false},
		{"::1", "::1", 22, false},
		{"", "", 0, true},
		{"git.example.com:99999", "", 0, true},
	}
	for _, tc := range cases {
		h, p, err := parseScanHostPort(tc.raw)
		if tc.wantErr {
			require.Error(t, err, tc.raw)
			continue
		}
		require.NoError(t, err, tc.raw)
		assert.Equal(t, tc.wantHost, h, tc.raw)
		assert.Equal(t, tc.wantPort, p, tc.raw)
	}
}

func TestProjectGitKey_PinHostScanYesRequiresMatchingFingerprint(t *testing.T) {
	ctx := context.Background()
	fake := &fakeProjectGitKeyService{
		key: &hubclient.ProjectGitSSHKey{
			ProjectID:   "proj-1",
			PublicKey:   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest",
			Fingerprint: "SHA256:testfp",
			KeyType:     "ssh-ed25519",
			Version:     1,
		},
		scanResp: &hubclient.ScanProjectGitSSHKnownHostsResponse{
			Host: "git.example.com",
			Port: 22,
			Keys: []hubclient.ScannedSSHHostKey{
				{
					KeyType:        "ssh-ed25519",
					Fingerprint:    "SHA256:ed25519fp",
					PublicKey:      "ssh-ed25519 AAAA1",
					KnownHostsLine: "git.example.com ssh-ed25519 AAAA1",
				},
				{
					KeyType:        "ecdsa-sha2-nistp256",
					Fingerprint:    "SHA256:ecdsafp",
					PublicKey:      "ecdsa-sha2-nistp256 AAAA2",
					KnownHostsLine: "git.example.com ecdsa-sha2-nistp256 AAAA2",
				},
			},
			KnownHosts: "git.example.com ssh-ed25519 AAAA1\ngit.example.com ecdsa-sha2-nistp256 AAAA2",
		},
	}

	origFile, origScan, origClear, origYes, origFPs, origVer := projectGitKeyPinHostFile, projectGitKeyPinHostScan, projectGitKeyPinHostClear, projectGitKeyPinHostYes, projectGitKeyPinHostFingerprints, projectGitKeyPinHostExpectedVersion
	t.Cleanup(func() {
		projectGitKeyPinHostFile, projectGitKeyPinHostScan, projectGitKeyPinHostClear, projectGitKeyPinHostYes, projectGitKeyPinHostFingerprints, projectGitKeyPinHostExpectedVersion = origFile, origScan, origClear, origYes, origFPs, origVer
	})
	projectGitKeyPinHostFile = ""
	projectGitKeyPinHostScan = "git.example.com"
	projectGitKeyPinHostClear = false
	projectGitKeyPinHostYes = true
	projectGitKeyPinHostExpectedVersion = 0

	// --scan --yes without --fingerprint must fail without persisting.
	projectGitKeyPinHostFingerprints = nil
	var out bytes.Buffer
	err := runProjectGitKeyPinHost(ctx, fake, "proj-1", nil, strings.NewReader(""), &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--fingerprint")
	assert.Empty(t, fake.putKHCalls)

	// --scan --yes with a non-matching --fingerprint must fail without persisting.
	projectGitKeyPinHostFingerprints = []string{"SHA256:wrongfp"}
	out.Reset()
	err = runProjectGitKeyPinHost(ctx, fake, "proj-1", nil, strings.NewReader(""), &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SHA256:wrongfp")
	assert.Empty(t, fake.putKHCalls)

	// --scan --yes with a matching --fingerprint pins ONLY the matching key line.
	projectGitKeyPinHostFingerprints = []string{"SHA256:ed25519fp"}
	out.Reset()
	require.NoError(t, runProjectGitKeyPinHost(ctx, fake, "proj-1", nil, strings.NewReader(""), &out))
	require.Len(t, fake.putKHCalls, 1)
	assert.Equal(t, "git.example.com ssh-ed25519 AAAA1", fake.putKHCalls[0].KnownHosts)
	assert.Equal(t, "scanned", fake.putKHCalls[0].Source)
}

func TestPrintProjectGitSSHKey_SanitizesControlChars(t *testing.T) {
	var out bytes.Buffer
	printProjectGitSSHKey(&out, &hubclient.ProjectGitSSHKey{
		ProjectID:        "proj-1",
		KeyType:          "ssh-ed25519",
		Fingerprint:      "SHA256:fp",
		Version:          1,
		KnownHostsSource: "pinned",
		PublicKey:        "ssh-ed25519 AAAA\x1b[31mINJECT\x07",
		KnownHosts:       "git.example.com ssh-ed25519 AAAA\x1b[2J\ngit.example.com ecdsa-sha2-nistp256 BBBB\x00",
	})
	rendered := out.String()
	assert.NotContains(t, rendered, "\x1b")
	assert.NotContains(t, rendered, "\x07")
	assert.NotContains(t, rendered, "\x00")
	assert.Contains(t, rendered, "git.example.com ssh-ed25519 AAAA[2J\ngit.example.com ecdsa-sha2-nistp256 BBBB")
}
