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

package projectremote

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateAndDeriveGitConfig_Valid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		raw           string
		wantRemote    string
		wantCloneURL  string
		wantSourceURL string
		wantTransport string
	}{
		{
			name:          "https github",
			raw:           "https://github.com/acme/widgets.git",
			wantRemote:    "github.com/acme/widgets",
			wantCloneURL:  "https://github.com/acme/widgets.git",
			wantSourceURL: "https://github.com/acme/widgets.git",
			wantTransport: TransportHTTPS,
		},
		{
			name:          "schemeless gitlab",
			raw:           "gitlab.com/acme/widgets",
			wantRemote:    "gitlab.com/acme/widgets",
			wantCloneURL:  "https://gitlab.com/acme/widgets.git",
			wantSourceURL: "gitlab.com/acme/widgets",
			wantTransport: TransportHTTPS,
		},
		{
			name:          "scp ssh",
			raw:           "git@github.com:acme/widgets.git",
			wantRemote:    "github.com/acme/widgets",
			wantCloneURL:  "git@github.com:acme/widgets.git",
			wantSourceURL: "git@github.com:acme/widgets.git",
			wantTransport: TransportSSH,
		},
		{
			name:          "ssh scheme uppercased",
			raw:           "SSH://git@gitlab.com/acme/widgets.git",
			wantRemote:    "gitlab.com/acme/widgets",
			wantCloneURL:  "ssh://git@gitlab.com/acme/widgets.git",
			wantSourceURL: "ssh://git@gitlab.com/acme/widgets.git",
			wantTransport: TransportSSH,
		},
		{
			name:          "git+ssh normalized to ssh",
			raw:           "git+ssh://git@gitlab.com/acme/widgets.git",
			wantRemote:    "gitlab.com/acme/widgets",
			wantCloneURL:  "ssh://git@gitlab.com/acme/widgets.git",
			wantSourceURL: "ssh://git@gitlab.com/acme/widgets.git",
			wantTransport: TransportSSH,
		},
		{
			name:          "azure devops strips trailing .git",
			raw:           "https://dev.azure.com/myorg/myproj/_git/myrepo.git",
			wantRemote:    "dev.azure.com/myorg/myproj/_git/myrepo",
			wantCloneURL:  "https://dev.azure.com/myorg/myproj/_git/myrepo",
			wantSourceURL: "https://dev.azure.com/myorg/myproj/_git/myrepo.git",
			wantTransport: TransportHTTPS,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, valErr := ValidateAndDeriveGitConfig(tc.raw)
			require.Nil(t, valErr)
			assert.Equal(t, tc.wantRemote, got.GitRemote)
			assert.Equal(t, tc.wantCloneURL, got.CloneURL)
			assert.Equal(t, tc.wantSourceURL, got.SourceURL)
			assert.Equal(t, tc.wantTransport, got.Transport)
		})
	}
}

func TestValidateAndDeriveGitConfig_Rejected(t *testing.T) {
	t.Parallel()

	const sentinel = "SUPER-SECRET-TOKEN-12345"
	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"https userinfo", "https://user:" + sentinel + "@github.com/acme/repo.git"},
		{"https bare token", "https://" + sentinel + "@github.com/acme/repo.git"},
		{"ssh password", "ssh://git:" + sentinel + "@github.com/acme/repo.git"},
		{"query string", "https://github.com/acme/repo.git?token=" + sentinel},
		{"fragment", "https://github.com/acme/repo.git#" + sentinel},
		{"file scheme", "file:///tmp/repo"},
		{"http scheme", "http://github.com/acme/repo.git"},
		{"ext remote helper", "ext::sh -c id"},
		{"absolute local path", "/tmp/repo"},
		{"relative local path", "./repo"},
		{"home local path", "~/repo"},
		{"option injection", "-oProxyCommand=id"},
		{"host only", "github.com"},
		{"overlength", "https://github.com/acme/" + strings.Repeat("a", MaxURLLabelLen) + ".git"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, valErr := ValidateAndDeriveGitConfig(tc.raw)
			require.NotNil(t, valErr, "expected %q to be rejected", tc.raw)
			assert.Equal(t, "gitRemote", valErr.Field)
			assert.NotContains(t, valErr.Message, sentinel, "validation error must never echo embedded secrets")
		})
	}
}

func TestClassifyChange(t *testing.T) {
	t.Parallel()

	base := RemoteSnapshot{
		GitRemote:     "github.com/acme/widgets",
		CloneURL:      "https://github.com/acme/widgets.git",
		DefaultBranch: "main",
		Provider:      "github",
		Transport:     TransportHTTPS,
	}

	assert.Equal(t, ChangeKindUnchanged, ClassifyChange(base, base, "github.com"))

	sshSame := base
	sshSame.CloneURL = "git@github.com:acme/widgets.git"
	sshSame.Transport = TransportSSH
	assert.Equal(t, ChangeKindTransportOnly, ClassifyChange(base, sshSame, "github.com"))

	sameOwner := base
	sameOwner.GitRemote = "github.com/acme/gadgets"
	sameOwner.CloneURL = "https://github.com/acme/gadgets.git"
	assert.Equal(t, ChangeKindSameOwner, ClassifyChange(base, sameOwner, "github.com"))

	sameProvider := base
	sameProvider.GitRemote = "github.com/otherorg/widgets"
	sameProvider.CloneURL = "https://github.com/otherorg/widgets.git"
	assert.Equal(t, ChangeKindSameProvider, ClassifyChange(base, sameProvider, "github.com"))

	providerChanged := RemoteSnapshot{
		GitRemote:     "gitlab.com/acme/widgets",
		CloneURL:      "https://gitlab.com/acme/widgets.git",
		DefaultBranch: "main",
		Provider:      "gitlab",
		Transport:     TransportHTTPS,
	}
	assert.Equal(t, ChangeKindProviderChanged, ClassifyChange(base, providerChanged, "github.com"))
}
