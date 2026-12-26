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
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeProfileIdentitiesUserService struct {
	hubclient.UserService
	identities  []hubclient.LinkedIdentity
	listErr     error
	setPrimary  func(ctx context.Context, identityID string) (*hubclient.LinkedIdentity, error)
	unlinkFn    func(ctx context.Context, identityID string, req *hubclient.UnlinkIdentityRequest) (*hubclient.UnlinkIdentityResponse, error)
	unlinkCalls int
}

func (f *fakeProfileIdentitiesUserService) ListMyIdentities(_ context.Context) (*hubclient.ListIdentitiesResponse, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return &hubclient.ListIdentitiesResponse{Identities: f.identities}, nil
}

func (f *fakeProfileIdentitiesUserService) SetPrimaryIdentity(ctx context.Context, identityID string) (*hubclient.LinkedIdentity, error) {
	if f.setPrimary != nil {
		return f.setPrimary(ctx, identityID)
	}
	return &hubclient.LinkedIdentity{ID: identityID, Email: "alice@example.com", IsPrimary: true}, nil
}

func (f *fakeProfileIdentitiesUserService) UnlinkMyIdentity(ctx context.Context, identityID string, req *hubclient.UnlinkIdentityRequest) (*hubclient.UnlinkIdentityResponse, error) {
	f.unlinkCalls++
	if f.unlinkFn != nil {
		return f.unlinkFn(ctx, identityID, req)
	}
	return &hubclient.UnlinkIdentityResponse{UnlinkedIdentityID: identityID}, nil
}

func TestHubProfileIdentities_CLIModeAndWindowsGate(t *testing.T) {
	paths := []string{
		"hub.profile.identities",
		"hub.profile.identities.list",
		"hub.profile.identities.link",
		"hub.profile.identities.set-primary",
		"hub.profile.identities.unlink",
	}
	for _, p := range paths {
		require.NotNil(t, resolveCommandPath(rootCmd, p), "%s must be registered", p)
		assert.False(t, agentAllowed[p], "%s must be human-only (absent from agentAllowed)", p)
		assert.False(t, hubProfileAllowed[p], "%s must be absent from hubProfileAllowed", p)
		assert.True(t, windowsAllowed[p], "%s must be allowed on Windows", p)
	}

	hubReal := resolveCommandPath(rootCmd, "hub")
	require.NotNil(t, hubReal)

	humanRoot := &cobra.Command{Use: "scion"}
	humanRoot.AddCommand(cloneCommandShape(hubReal))
	applyModeRestrictions(humanRoot, ModeHuman)
	for _, p := range paths {
		assert.NotNil(t, resolveCommandPath(humanRoot, p), "human mode keeps %s", p)
	}

	agentRoot := &cobra.Command{Use: "scion"}
	agentRoot.AddCommand(cloneCommandShape(hubReal))
	applyModeRestrictions(agentRoot, ModeAgent)
	for _, p := range paths {
		assert.Nil(t, resolveCommandPath(agentRoot, p), "agent mode removes %s", p)
	}
	assert.NotNil(t, resolveCommandPath(agentRoot, "hub.profile.list"), "agent mode still keeps hub.profile.list")
}

func TestListMyIdentities(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	svc := &fakeProfileIdentitiesUserService{
		identities: []hubclient.LinkedIdentity{
			{
				ID:               "id-1",
				Provider:         "google",
				Email:            "alice@company.com",
				HostedDomain:     "company.com",
				IsPrimary:        true,
				IsCurrentSession: true,
				CreatedAt:        now,
				LastLoginAt:      &now,
			},
			{
				ID:        "id-2",
				Provider:  "google",
				Email:     "alice@gmail.com",
				IsPrimary: false,
				CreatedAt: now,
			},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, listMyIdentities(context.Background(), &buf, svc, false))
	out := buf.String()
	assert.Contains(t, out, "alice@company.com")
	assert.Contains(t, out, "company.com")
	assert.Contains(t, out, "current")
	assert.Contains(t, out, "alice@gmail.com")

	buf.Reset()
	require.NoError(t, listMyIdentities(context.Background(), &buf, svc, true))
	var decoded hubclient.ListIdentitiesResponse
	require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
	require.Len(t, decoded.Identities, 2)
	assert.Equal(t, "id-1", decoded.Identities[0].ID)

	buf.Reset()
	require.NoError(t, listMyIdentities(context.Background(), &buf, &fakeProfileIdentitiesUserService{}, false))
	assert.Contains(t, buf.String(), "No linked identities found.")
}

func TestLinkProfileIdentity(t *testing.T) {
	origOpen := profileIdentitiesOpenBrowser
	t.Cleanup(func() { profileIdentitiesOpenBrowser = origOpen })

	var opened string
	profileIdentitiesOpenBrowser = func(u string) error {
		opened = u
		return nil
	}

	var buf bytes.Buffer
	require.NoError(t, linkProfileIdentity(&buf, "https://hub.example.com/", false, false))
	assert.Equal(t, "https://hub.example.com/profile/settings", opened)
	assert.Contains(t, buf.String(), "Opened https://hub.example.com/profile/settings")

	opened = ""
	buf.Reset()
	require.NoError(t, linkProfileIdentity(&buf, "https://hub.example.com", true, false))
	assert.Empty(t, opened, "--no-browser must not launch browser")
	assert.Contains(t, buf.String(), "https://hub.example.com/profile/settings")

	profileIdentitiesOpenBrowser = func(string) error { return errors.New("no display") }
	buf.Reset()
	require.NoError(t, linkProfileIdentity(&buf, "https://hub.example.com", false, false))
	assert.Contains(t, buf.String(), "Open this URL in your browser")

	buf.Reset()
	require.NoError(t, linkProfileIdentity(&buf, "https://hub.example.com", true, true))
	var decoded map[string]string
	require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
	assert.Equal(t, "https://hub.example.com/profile/settings", decoded["url"])
}

func TestSetMyPrimaryIdentity(t *testing.T) {
	var gotID string
	svc := &fakeProfileIdentitiesUserService{
		identities: []hubclient.LinkedIdentity{
			{ID: "id-1", Email: "alice@company.com", IsPrimary: true},
			{ID: "id-2", Email: "alice@gmail.com"},
		},
		setPrimary: func(_ context.Context, identityID string) (*hubclient.LinkedIdentity, error) {
			gotID = identityID
			return &hubclient.LinkedIdentity{ID: identityID, Email: "alice@gmail.com", IsPrimary: true}, nil
		},
	}

	var buf bytes.Buffer
	require.NoError(t, setMyPrimaryIdentity(context.Background(), &buf, svc, "alice@gmail.com", false))
	assert.Equal(t, "id-2", gotID)
	assert.Contains(t, buf.String(), "Primary identity set to alice@gmail.com (id-2).")

	gotID = ""
	buf.Reset()
	require.NoError(t, setMyPrimaryIdentity(context.Background(), &buf, svc, "id-2", true))
	assert.Equal(t, "id-2", gotID)
	var decoded hubclient.LinkedIdentity
	require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
	assert.True(t, decoded.IsPrimary)

	err := setMyPrimaryIdentity(context.Background(), &buf, svc, "missing@example.com", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no linked identity found")
}

func TestUnlinkMyIdentity(t *testing.T) {
	origTerm := profileIdentitiesIsTerminal
	origConfirm := profileIdentitiesConfirm
	t.Cleanup(func() {
		profileIdentitiesIsTerminal = origTerm
		profileIdentitiesConfirm = origConfirm
	})

	t.Run("non-TTY without --yes refuses without calling API", func(t *testing.T) {
		profileIdentitiesIsTerminal = func() bool { return false }
		svc := &fakeProfileIdentitiesUserService{
			identities: []hubclient.LinkedIdentity{{ID: "id-2", Email: "alice@gmail.com"}},
		}
		var buf bytes.Buffer
		err := unlinkMyIdentity(context.Background(), &buf, svc, "alice@gmail.com", "", false, false)
		require.ErrorIs(t, err, errUnlinkNeedsConfirmation)
		assert.Equal(t, 0, svc.unlinkCalls)
	})

	t.Run("declined TTY prompt cancels without calling API", func(t *testing.T) {
		profileIdentitiesIsTerminal = func() bool { return true }
		profileIdentitiesConfirm = func(string) bool { return false }
		svc := &fakeProfileIdentitiesUserService{
			identities: []hubclient.LinkedIdentity{{ID: "id-2", Email: "alice@gmail.com"}},
		}
		var buf bytes.Buffer
		require.NoError(t, unlinkMyIdentity(context.Background(), &buf, svc, "id-2", "", false, false))
		assert.Equal(t, 0, svc.unlinkCalls)
		assert.Contains(t, buf.String(), "Not unlinked.")
	})

	t.Run("--yes with --new-primary resolves both and prints notices", func(t *testing.T) {
		profileIdentitiesIsTerminal = func() bool { return false }
		var gotID string
		var gotReq *hubclient.UnlinkIdentityRequest
		svc := &fakeProfileIdentitiesUserService{
			identities: []hubclient.LinkedIdentity{
				{ID: "id-1", Email: "alice@company.com", IsPrimary: true},
				{ID: "id-2", Email: "alice@gmail.com"},
			},
			unlinkFn: func(_ context.Context, identityID string, req *hubclient.UnlinkIdentityRequest) (*hubclient.UnlinkIdentityResponse, error) {
				gotID = identityID
				gotReq = req
				return &hubclient.UnlinkIdentityResponse{
					UnlinkedIdentityID:        identityID,
					NewPrimaryIdentityID:      req.NewPrimaryIdentityID,
					RoleDemoted:               true,
					CurrentSessionInvalidated: true,
				}, nil
			},
		}
		var buf bytes.Buffer
		require.NoError(t, unlinkMyIdentity(context.Background(), &buf, svc, "alice@company.com", "alice@gmail.com", true, false))
		assert.Equal(t, "id-1", gotID)
		require.NotNil(t, gotReq)
		assert.Equal(t, "id-2", gotReq.NewPrimaryIdentityID)
		out := buf.String()
		assert.Contains(t, out, "Unlinked identity id-1.")
		assert.Contains(t, out, "New primary identity: id-2")
		assert.Contains(t, out, "Hub role was updated")
		assert.Contains(t, out, "current session was invalidated")
	})
}
