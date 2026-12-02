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

package scimserver

import (
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }

func TestEvaluateUserFilter(t *testing.T) {
	u := scim.User{
		ID:          "u-123",
		ExternalID:  "Ext-Alice-01",
		UserName:    "alice@example.com",
		DisplayName: "Alice Example",
		Active:      boolPtr(true),
		Emails: []scim.Email{
			{Value: "alice@example.com", Type: "work", Primary: true},
		},
		Groups: []scim.Member{
			{Value: "g-1", Display: "Engineering", Type: "direct"},
		},
		Meta: &scim.Meta{
			ResourceType: "User",
			Created:      "2026-01-15T10:00:00Z",
			LastModified: "2026-02-20T12:30:00Z",
			Location:     "https://hub.example.com/scim/v2/Users/u-123",
		},
	}

	cases := []struct {
		name    string
		filter  string
		want    bool
		wantErr bool
	}{
		{name: "userName case-insensitive eq", filter: `userName eq "ALICE@EXAMPLE.COM"`, want: true},
		{name: "userName sw", filter: `userName sw "ALICE@"`, want: true},
		{name: "userName ew", filter: `userName ew "EXAMPLE.COM"`, want: true},
		{name: "userName co", filter: `userName co "example"`, want: true},
		{name: "userName ne false", filter: `userName ne "alice@example.com"`, want: false},
		{name: "externalId case-exact match", filter: `externalId eq "Ext-Alice-01"`, want: true},
		{name: "externalId case-exact mismatch", filter: `externalId eq "ext-alice-01"`, want: false},
		{name: "core URI prefix", filter: `urn:ietf:params:scim:schemas:core:2.0:User:userName eq "alice@example.com"`, want: true},
		{name: "emails.value eq", filter: `emails.value eq "ALICE@example.com"`, want: true},
		{name: "emails valuePath work", filter: `emails[type eq "work"].value eq "ALICE@example.com"`, want: true},
		{name: "emails valuePath home miss", filter: `emails[type eq "home"].value eq "alice@example.com"`, want: false},
		{name: "emails valuePath primary", filter: `emails[primary eq true].value eq "alice@example.com"`, want: true},
		{name: "active eq true", filter: `active eq true`, want: true},
		{name: "active eq false", filter: `active eq false`, want: false},
		{name: "and/or/not", filter: `(active eq true and not (displayName sw "Bob")) or userName eq "nobody@example.com"`, want: true},
		{name: "groups valuePath", filter: `groups[value eq "g-1"]`, want: true},
		{name: "groups valuePath case-exact miss", filter: `groups[value eq "G-1"]`, want: false},
		{name: "meta.lastModified gt", filter: `meta.lastModified gt "2026-02-01T00:00:00Z"`, want: true},
		{name: "meta.lastModified lt", filter: `meta.lastModified lt "2026-02-01T00:00:00Z"`, want: false},
		{name: "pr operator", filter: `externalId pr`, want: true},
		{name: "invalid attribute", filter: `unknownAttr eq "foo"`, wantErr: true},
		{name: "wrong type for active", filter: `active eq "true"`, wantErr: true},
		{name: "invalid timestamp", filter: `meta.created gt "not-a-timestamp"`, wantErr: true},
		{name: "invalid right branch in short-circuit and", filter: `active eq false and bogusAttr eq "x"`, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expr, perr := scim.ParseFilter(tc.filter)
			require.Nil(t, perr, "parse filter %q", tc.filter)
			got, evalErr := EvaluateUserFilter(expr, u)
			if tc.wantErr {
				require.NotNil(t, evalErr)
				assert.Equal(t, http.StatusBadRequest, evalErr.Status)
				assert.Equal(t, scim.ScimTypeInvalidFilter, evalErr.ScimType)
				return
			}
			require.Nil(t, evalErr)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestEvaluateGroupFilterAndFastPath(t *testing.T) {
	g := scim.Group{
		ID:          "g-1",
		ExternalID:  "Ext-Grp-1",
		DisplayName: "Platform Engineering",
		Members: []scim.Member{
			{Value: "u-1", Display: "Alice", Type: "User"},
		},
	}

	expr, perr := scim.ParseFilter(`displayName eq "platform engineering"`)
	require.Nil(t, perr)
	ok, evalErr := EvaluateGroupFilter(expr, g)
	require.Nil(t, evalErr)
	assert.True(t, ok)
	assert.False(t, FilterReferencesAttr(expr, "members"))

	exprExt, perr := scim.ParseFilter(`externalId eq "Ext-Grp-1"`)
	require.Nil(t, perr)
	kind, val, fast := ExtractSimpleGroupEqFilter(exprExt)
	assert.True(t, fast)
	assert.Equal(t, "externalId", kind)
	assert.Equal(t, "Ext-Grp-1", val)

	exprMem, perr := scim.ParseFilter(`members[value eq "u-1"]`)
	require.Nil(t, perr)
	assert.True(t, FilterReferencesAttr(exprMem, "members"))
	ok, evalErr = EvaluateGroupFilter(exprMem, g)
	require.Nil(t, evalErr)
	assert.True(t, ok)

	exprEmailVP, perr := scim.ParseFilter(`emails[type eq "work"].value eq "alice@example.com"`)
	require.Nil(t, perr)
	ukind, uval, ufast := ExtractSimpleUserEqFilter(exprEmailVP)
	assert.True(t, ufast)
	assert.Equal(t, "email", ukind)
	assert.Equal(t, "alice@example.com", uval)
}

// TestEvaluateUserFilter_EmailsPrimaryNeUniversalNegation covers ADV-12:
// multi-valued emails.primary ne <bool> must use universal negation (true iff
// NO email entry has primary == <bool>), matching emails.value ne / members ne.
func TestEvaluateUserFilter_EmailsPrimaryNeUniversalNegation(t *testing.T) {
	exprNeTrue, perr := scim.ParseFilter(`emails.primary ne true`)
	require.Nil(t, perr)
	exprNeFalse, perr := scim.ParseFilter(`emails.primary ne false`)
	require.Nil(t, perr)

	cases := []struct {
		name        string
		emails      []scim.Email
		wantNeTrue  bool
		wantNeFalse bool
	}{
		{
			name:        "empty emails",
			emails:      nil,
			wantNeTrue:  true,
			wantNeFalse: true,
		},
		{
			name:        "single primary email",
			emails:      []scim.Email{{Value: "a@example.com", Primary: true}},
			wantNeTrue:  false,
			wantNeFalse: true,
		},
		{
			name:        "single non-primary email",
			emails:      []scim.Email{{Value: "b@example.com", Primary: false}},
			wantNeTrue:  true,
			wantNeFalse: false,
		},
		{
			name: "mixed primary and non-primary emails",
			emails: []scim.Email{
				{Value: "a@example.com", Primary: true},
				{Value: "b@example.com", Primary: false},
			},
			wantNeTrue:  false,
			wantNeFalse: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := scim.User{ID: "u-1", UserName: "a@example.com", Emails: tc.emails}
			gotNeTrue, evalErr := EvaluateUserFilter(exprNeTrue, u)
			require.Nil(t, evalErr)
			assert.Equal(t, tc.wantNeTrue, gotNeTrue, "emails.primary ne true")

			gotNeFalse, evalErr := EvaluateUserFilter(exprNeFalse, u)
			require.Nil(t, evalErr)
			assert.Equal(t, tc.wantNeFalse, gotNeFalse, "emails.primary ne false")
		})
	}
}
