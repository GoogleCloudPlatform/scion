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

package scim_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
)

func boolPtr(v bool) *bool { return &v }

func TestBuildLocation(t *testing.T) {
	tests := []struct {
		name      string
		publicURL string
		segments  []string
		want      string
	}{
		{
			name:      "empty public URL returns empty",
			publicURL: "",
			segments:  []string{"Users", "u1"},
			want:      "",
		},
		{
			name:      "whitespace and slashes only returns empty",
			publicURL: "  ///  ",
			segments:  []string{"Users", "u1"},
			want:      "",
		},
		{
			name:      "trims trailing slashes and joins segments",
			publicURL: "https://hub.example.com/scim/v2///",
			segments:  []string{"Users", "user-123"},
			want:      "https://hub.example.com/scim/v2/Users/user-123",
		},
		{
			name:      "escapes path traversal and spaces in segment",
			publicURL: "https://hub.example.com/scim/v2",
			segments:  []string{"Users", "alice/bob?x=1#frag"},
			want:      "https://hub.example.com/scim/v2/Users/alice%2Fbob%3Fx=1%23frag",
		},
		{
			name:      "schema URN preserves colons",
			publicURL: "https://hub.example.com/scim/v2",
			segments:  []string{"Schemas", scim.SchemaCoreUser},
			want:      "https://hub.example.com/scim/v2/Schemas/" + scim.SchemaCoreUser,
		},
		{
			name:      "skips empty segments cleanly",
			publicURL: "https://hub.example.com/scim/v2",
			segments:  []string{"", "ServiceProviderConfig", ""},
			want:      "https://hub.example.com/scim/v2/ServiceProviderConfig",
		},
		{
			name:      "ADV-04 strips query and fragment from publicURL",
			publicURL: "https://hub.example.com/scim/v2/?tenant=acme#section",
			segments:  []string{"Users", "u1"},
			want:      "https://hub.example.com/scim/v2/Users/u1",
		},
		{
			name:      "ADV-04 escapes bare dot and dot-dot segments while preserving URN colons",
			publicURL: "https://hub.example.com/scim/v2",
			segments:  []string{"Users", "..", ".", scim.SchemaCoreUser},
			want:      "https://hub.example.com/scim/v2/Users/%2E%2E/%2E/" + scim.SchemaCoreUser,
		},
		{
			name:      "allows http scheme with host",
			publicURL: "http://localhost:8080/scim/v2",
			segments:  []string{"Users", "u1"},
			want:      "http://localhost:8080/scim/v2/Users/u1",
		},
		{
			name:      "rejects https URL without host",
			publicURL: "https://",
			segments:  []string{"Users", "u1"},
			want:      "",
		},
		{
			name:      "rejects http URL without host",
			publicURL: "http://",
			segments:  []string{"Users", "u1"},
			want:      "",
		},
		{
			name:      "rejects non-http scheme ftp",
			publicURL: "ftp://hub.example.com/scim/v2",
			segments:  []string{"Users", "u1"},
			want:      "",
		},
		{
			name:      "rejects relative URL without scheme or host",
			publicURL: "/scim/v2",
			segments:  []string{"Users", "u1"},
			want:      "",
		},
		{
			name:      "rejects javascript scheme",
			publicURL: "javascript:alert(1)",
			segments:  []string{"Users", "u1"},
			want:      "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := scim.BuildLocation(tc.publicURL, tc.segments...)
			if got != tc.want {
				t.Fatalf("BuildLocation(%q, %v) = %q, want %q", tc.publicURL, tc.segments, got, tc.want)
			}
		})
	}
}

func TestDefaultServiceProviderConfig(t *testing.T) {
	cfg := scim.DefaultServiceProviderConfig("https://hub.example.com/scim/v2/")
	if len(cfg.Schemas) != 1 || cfg.Schemas[0] != scim.SchemaServiceProviderConfig {
		t.Fatalf("unexpected schemas: %v", cfg.Schemas)
	}
	if !cfg.Patch.Supported {
		t.Error("expected patch.supported=true")
	}
	if cfg.Bulk.Supported {
		t.Error("expected bulk.supported=false")
	}
	if !cfg.Filter.Supported || cfg.Filter.MaxResults != scim.MaxPageSize {
		t.Errorf("unexpected filter capability: %+v", cfg.Filter)
	}
	if cfg.ChangePassword.Supported || cfg.Sort.Supported || cfg.ETag.Supported {
		t.Errorf("expected changePassword/sort/etag unsupported: changePassword=%v sort=%v etag=%v",
			cfg.ChangePassword.Supported, cfg.Sort.Supported, cfg.ETag.Supported)
	}
	if len(cfg.AuthenticationSchemes) != 1 || cfg.AuthenticationSchemes[0].Type != "oauthbearertoken" {
		t.Fatalf("unexpected authenticationSchemes: %+v", cfg.AuthenticationSchemes)
	}
	if cfg.Meta == nil || cfg.Meta.Location != "https://hub.example.com/scim/v2/ServiceProviderConfig" {
		t.Fatalf("unexpected meta: %+v", cfg.Meta)
	}

	emptyCfg := scim.DefaultServiceProviderConfig("")
	if emptyCfg.Meta == nil || emptyCfg.Meta.Location != "" {
		t.Fatalf("expected empty location when publicURL is empty, got %+v", emptyCfg.Meta)
	}
}

func TestDefaultResourceTypesAndSchemas(t *testing.T) {
	rts := scim.DefaultResourceTypes("https://hub.example.com/scim/v2")
	if len(rts) != 2 {
		t.Fatalf("expected 2 resource types, got %d", len(rts))
	}
	if rts[0].ID != "User" || rts[0].Endpoint != "/Users" || rts[0].Schema != scim.SchemaCoreUser {
		t.Errorf("unexpected User resource type: %+v", rts[0])
	}
	if rts[0].Meta == nil || rts[0].Meta.Location != "https://hub.example.com/scim/v2/ResourceTypes/User" {
		t.Errorf("unexpected User resource type meta: %+v", rts[0].Meta)
	}
	if rts[1].ID != "Group" || rts[1].Endpoint != "/Groups" || rts[1].Schema != scim.SchemaCoreGroup {
		t.Errorf("unexpected Group resource type: %+v", rts[1])
	}
	if rts[1].Meta == nil || rts[1].Meta.Location != "https://hub.example.com/scim/v2/ResourceTypes/Group" {
		t.Errorf("unexpected Group resource type meta: %+v", rts[1].Meta)
	}

	schemas := scim.DefaultSchemas("https://hub.example.com/scim/v2")
	if len(schemas) != 2 {
		t.Fatalf("expected 2 schemas, got %d", len(schemas))
	}
	if schemas[0].ID != scim.SchemaCoreUser || schemas[1].ID != scim.SchemaCoreGroup {
		t.Fatalf("unexpected schema IDs: %s, %s", schemas[0].ID, schemas[1].ID)
	}
	if schemas[0].Meta == nil || schemas[0].Meta.Location != "https://hub.example.com/scim/v2/Schemas/"+scim.SchemaCoreUser {
		t.Errorf("unexpected User schema meta: %+v", schemas[0].Meta)
	}

	// Verify core schema metadata integrity (required, mutability, returned, uniqueness, subAttributes).
	findAttr := func(attrs []scim.SchemaAttribute, name string) (scim.SchemaAttribute, bool) {
		for _, a := range attrs {
			if a.Name == name {
				return a, true
			}
		}
		return scim.SchemaAttribute{}, false
	}
	userNameAttr, ok := findAttr(schemas[0].Attributes, "userName")
	if !ok || !userNameAttr.Required || userNameAttr.CaseExact || userNameAttr.Uniqueness != "server" {
		t.Errorf("unexpected userName schema attr: %+v", userNameAttr)
	}
	emailsAttr, ok := findAttr(schemas[0].Attributes, "emails")
	if !ok || !emailsAttr.MultiValued || len(emailsAttr.SubAttributes) < 4 {
		t.Errorf("unexpected emails schema attr: %+v", emailsAttr)
	}
	membersAttr, ok := findAttr(schemas[1].Attributes, "members")
	if !ok || !membersAttr.MultiValued || len(membersAttr.SubAttributes) < 3 {
		t.Errorf("unexpected members schema attr: %+v", membersAttr)
	}
	memberValAttr, ok := findAttr(membersAttr.SubAttributes, "value")
	if !ok || !memberValAttr.CaseExact || memberValAttr.Mutability != "immutable" {
		t.Errorf("unexpected members.value schema attr: %+v", memberValAttr)
	}
}

func TestUserHelpers(t *testing.T) {
	t.Run("IsActive defaults to true when nil", func(t *testing.T) {
		u := scim.User{}
		if !u.IsActive() {
			t.Fatal("expected nil Active to default to true")
		}
		u.Active = boolPtr(false)
		if u.IsActive() {
			t.Fatal("expected Active=false to return false")
		}
		u.Active = boolPtr(true)
		if !u.IsActive() {
			t.Fatal("expected Active=true to return true")
		}
	})

	t.Run("PrimaryEmail precedence and strict validation", func(t *testing.T) {
		tests := []struct {
			name string
			user scim.User
			want string
		}{
			{
				name: "primary email wins over work email",
				user: scim.User{
					UserName: "fallback@example.com",
					Emails: []scim.Email{
						{Value: "work@example.com", Type: "work"},
						{Value: "  Primary.User+tag@Example.COM ", Type: "other", Primary: true},
					},
				},
				want: "primary.user+tag@example.com",
			},
			{
				name: "work email wins when no primary",
				user: scim.User{
					UserName: "fallback@example.com",
					Emails: []scim.Email{
						{Value: "home@example.com", Type: "home"},
						{Value: "WORK@Corp.Example", Type: "WORK"},
					},
				},
				want: "work@corp.example",
			},
			{
				name: "first valid email when no primary or work",
				user: scim.User{
					UserName: "fallback@example.com",
					Emails: []scim.Email{
						{Value: "Alice <bad@example.com>", Type: "work", Primary: true},
						{Value: "not-an-email", Type: "work"},
						{Value: "other@example.org", Type: "other"},
					},
				},
				want: "other@example.org",
			},
			{
				name: "falls back to email-shaped userName",
				user: scim.User{
					UserName: "  Alice@Corp.Example ",
				},
				want: "alice@corp.example",
			},
			{
				name: "non-email userName returns empty",
				user: scim.User{
					UserName: "alice_local",
					Emails: []scim.Email{
						{Value: "Alice <alice@example.com>", Primary: true},
						{Value: "alice@localhost"},
						{Value: "bad email@example.com"},
						{Value: "alice\r\n@example.com"},
						{Value: "alice\u00a0bob@example.com"},
						{Value: strings.Repeat("a", 65) + "@example.com"},
					},
				},
				want: "",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				if got := tc.user.PrimaryEmail(); got != tc.want {
					t.Fatalf("PrimaryEmail() = %q, want %q", got, tc.want)
				}
			})
		}
	})

	t.Run("EffectiveDisplayName precedence including Google Cloud Identity name-only payload", func(t *testing.T) {
		tests := []struct {
			name string
			user scim.User
			want string
		}{
			{
				name: "displayName wins",
				user: scim.User{
					UserName:    "alice@example.com",
					DisplayName: "  Alice Preferred  ",
					Name:        &scim.Name{Formatted: "Alice Formatted", GivenName: "Alice", FamilyName: "Smith"},
				},
				want: "Alice Preferred",
			},
			{
				name: "name.formatted when displayName empty",
				user: scim.User{
					UserName: "alice@example.com",
					Name:     &scim.Name{Formatted: "  Dr. Alice Smith ", GivenName: "Alice", FamilyName: "Smith"},
				},
				want: "Dr. Alice Smith",
			},
			{
				name: "Google Cloud Identity givenName and familyName without displayName",
				user: scim.User{
					UserName: "alice@example.com",
					Name:     &scim.Name{GivenName: "Alice", FamilyName: "Lovelace"},
				},
				want: "Alice Lovelace",
			},
			{
				name: "givenName only",
				user: scim.User{
					UserName: "alice@example.com",
					Name:     &scim.Name{GivenName: "  Alice  "},
				},
				want: "Alice",
			},
			{
				name: "falls back to userName",
				user: scim.User{
					UserName: "  alice@example.com  ",
				},
				want: "alice@example.com",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				if got := tc.user.EffectiveDisplayName(); got != tc.want {
					t.Fatalf("EffectiveDisplayName() = %q, want %q", got, tc.want)
				}
			})
		}
	})
}

func TestNormalizeExternalID(t *testing.T) {
	if got := scim.NormalizeExternalID(""); got != nil {
		t.Fatalf("expected nil for empty string, got %q", *got)
	}
	if got := scim.NormalizeExternalID("   \t\n "); got != nil {
		t.Fatalf("expected nil for whitespace string, got %q", *got)
	}
	got := scim.NormalizeExternalID("  ext-123  ")
	if got == nil || *got != "ext-123" {
		t.Fatalf("expected %q, got %v", "ext-123", got)
	}
}

func TestParsePagination(t *testing.T) {
	tests := []struct {
		name       string
		query      string
		wantStart  int
		wantCount  int
		wantOffset int
		wantErr    bool
		wantType   string
	}{
		{
			name:       "defaults when omitted",
			query:      "",
			wantStart:  1,
			wantCount:  scim.DefaultPageSize,
			wantOffset: 0,
		},
		{
			name:       "Entra/Okta connectivity probe count=0",
			query:      "startIndex=1&count=0",
			wantStart:  1,
			wantCount:  0,
			wantOffset: 0,
		},
		{
			name:       "clamps startIndex below 1 to 1",
			query:      "startIndex=0&count=10",
			wantStart:  1,
			wantCount:  10,
			wantOffset: 0,
		},
		{
			name:       "clamps negative startIndex and negative count per RFC 7644",
			query:      "startIndex=-5&count=-10",
			wantStart:  1,
			wantCount:  0,
			wantOffset: 0,
		},
		{
			name:       "clamps count above MaxPageSize",
			query:      "startIndex=21&count=9999",
			wantStart:  21,
			wantCount:  scim.MaxPageSize,
			wantOffset: 20,
		},
		{
			name:     "rejects non-integer startIndex",
			query:    "startIndex=abc",
			wantErr:  true,
			wantType: scim.ScimTypeInvalidSyntax,
		},
		{
			name:     "rejects non-integer count",
			query:    "count=1.5",
			wantErr:  true,
			wantType: scim.ScimTypeInvalidSyntax,
		},
		{
			name:     "rejects integer overflow",
			query:    "startIndex=999999999999999999999999",
			wantErr:  true,
			wantType: scim.ScimTypeInvalidSyntax,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			got, perr := scim.ParsePagination(q)
			if tc.wantErr {
				if perr == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				if perr.Status != http.StatusBadRequest || perr.ScimType != tc.wantType {
					t.Fatalf("got error status=%d scimType=%q, want 400 %q", perr.Status, perr.ScimType, tc.wantType)
				}
				return
			}
			if perr != nil {
				t.Fatalf("unexpected error: %v", perr)
			}
			if got.StartIndex != tc.wantStart || got.Count != tc.wantCount || got.Offset() != tc.wantOffset {
				t.Fatalf("got %+v (offset=%d), want start=%d count=%d offset=%d",
					got, got.Offset(), tc.wantStart, tc.wantCount, tc.wantOffset)
			}
		})
	}
}

func TestNewListResponseNeverSerializesNullResources(t *testing.T) {
	var nilUsers []scim.User
	resp := scim.NewListResponse(nilUsers, 42, 1)
	if len(resp.Schemas) != 1 || resp.Schemas[0] != scim.SchemaListResponse {
		t.Fatalf("unexpected schemas: %v", resp.Schemas)
	}
	if resp.TotalResults != 42 || resp.StartIndex != 1 || resp.ItemsPerPage != 0 {
		t.Fatalf("unexpected metadata: %+v", resp)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"Resources":[]`) {
		t.Fatalf("expected non-null empty Resources array, got %s", string(raw))
	}
}

func TestAttributeSelectionAndProjection(t *testing.T) {
	user := scim.User{
		Schemas:     []string{scim.SchemaCoreUser},
		ID:          "u-1",
		ExternalID:  "ext-1",
		UserName:    "alice@example.com",
		DisplayName: "Alice Smith",
		Active:      boolPtr(true),
		Name: &scim.Name{
			Formatted:  "Alice Smith",
			GivenName:  "Alice",
			FamilyName: "Smith",
		},
		Emails: []scim.Email{
			{Value: "alice@example.com", Type: "work", Primary: true},
		},
		Groups: []scim.Member{
			{Value: "g-1", Display: "Engineering"},
		},
		Meta: &scim.Meta{
			ResourceType: "User",
			Location:     "https://hub.example.com/scim/v2/Users/u-1",
		},
	}

	group := scim.Group{
		Schemas:     []string{scim.SchemaCoreGroup},
		ID:          "g-1",
		ExternalID:  "grp-ext-1",
		DisplayName: "Engineering",
		Members: []scim.Member{
			{Value: "u-1", Display: "Alice Smith", Type: "User"},
		},
		Meta: &scim.Meta{
			ResourceType: "Group",
			Location:     "https://hub.example.com/scim/v2/Groups/g-1",
		},
	}

	t.Run("Entra excludedAttributes=members hides group members while keeping id and schemas", func(t *testing.T) {
		q, _ := url.ParseQuery("excludedAttributes=members")
		sel := scim.ParseAttributeSelection(q)
		if !sel.Excludes("members") || !sel.Excludes("MEMBERS") {
			t.Fatal("expected members to be excluded case-insensitively")
		}
		if sel.Excludes("id") || sel.Excludes("schemas") {
			t.Fatal("id and schemas must never be excluded")
		}
		projected := scim.ProjectGroup(group, sel)
		if _, hasMembers := projected["members"]; hasMembers {
			t.Fatalf("expected members to be omitted, got %+v", projected)
		}
		if projected["id"] != "g-1" || projected["displayName"] != "Engineering" {
			t.Fatalf("unexpected projected group: %+v", projected)
		}
		if _, hasSchemas := projected["schemas"]; !hasSchemas {
			t.Fatalf("expected schemas to be preserved: %+v", projected)
		}
	})

	t.Run("attributes takes precedence over excludedAttributes per RFC 7644", func(t *testing.T) {
		q, _ := url.ParseQuery("attributes=userName,name.givenName&excludedAttributes=userName,id,schemas")
		sel := scim.ParseAttributeSelection(q)
		if !sel.Includes("userName") || sel.Excludes("userName") {
			t.Fatal("expected attributes to override excludedAttributes")
		}
		if !sel.Includes("id") || !sel.Includes("schemas") {
			t.Fatal("expected returned:always attributes id and schemas to remain included")
		}
		if sel.Includes("emails") {
			t.Fatal("expected emails to be excluded when not listed in attributes")
		}

		projected := scim.ProjectUser(user, sel)
		if projected["id"] != "u-1" || projected["userName"] != "alice@example.com" {
			t.Fatalf("missing required/requested fields: %+v", projected)
		}
		if _, ok := projected["emails"]; ok {
			t.Fatalf("emails should not be projected: %+v", projected)
		}
		if _, ok := projected["displayName"]; ok {
			t.Fatalf("displayName should not be projected: %+v", projected)
		}
		nameObj, ok := projected["name"].(map[string]any)
		if !ok {
			t.Fatalf("expected projected name sub-object, got %T (%+v)", projected["name"], projected["name"])
		}
		if nameObj["givenName"] != "Alice" {
			t.Fatalf("expected name.givenName=Alice, got %+v", nameObj)
		}
		if _, ok := nameObj["familyName"]; ok {
			t.Fatalf("expected name.familyName to be omitted, got %+v", nameObj)
		}
	})

	t.Run("excludedAttributes cannot strip returned:always id or schemas", func(t *testing.T) {
		q, _ := url.ParseQuery("excludedAttributes=id,schemas,groups")
		sel := scim.ParseAttributeSelection(q)
		projected := scim.ProjectUser(user, sel)
		if projected["id"] != "u-1" {
			t.Fatalf("expected id preserved, got %+v", projected)
		}
		if _, ok := projected["schemas"]; !ok {
			t.Fatalf("expected schemas preserved, got %+v", projected)
		}
		if _, ok := projected["groups"]; ok {
			t.Fatalf("expected groups excluded, got %+v", projected)
		}
	})

	t.Run("default and sub-attribute projection includes group members", func(t *testing.T) {
		groupWithRef := group
		groupWithRef.Members = []scim.Member{
			{Value: "u-1", Ref: "https://hub.example.com/scim/v2/Users/u-1", Display: "Alice Smith", Type: "User"},
		}
		full := scim.ProjectGroup(groupWithRef, scim.ParseAttributeSelection(nil))
		members, ok := full["members"].([]map[string]any)
		if !ok || len(members) != 1 || members[0]["value"] != "u-1" || members[0]["$ref"] != "https://hub.example.com/scim/v2/Users/u-1" {
			t.Fatalf("unexpected full projected members: %+v", full["members"])
		}

		q, _ := url.ParseQuery("attributes=displayName,members.value")
		narrow := scim.ProjectGroup(groupWithRef, scim.ParseAttributeSelection(q))
		narrowMembers, ok := narrow["members"].([]map[string]any)
		if !ok || len(narrowMembers) != 1 || narrowMembers[0]["value"] != "u-1" {
			t.Fatalf("unexpected narrow projected members: %+v", narrow["members"])
		}
		if _, hasDisplay := narrowMembers[0]["display"]; hasDisplay {
			t.Fatalf("expected members.display omitted, got %+v", narrowMembers[0])
		}
	})

	t.Run("ADV-08 ProjectUser and ProjectGroup clone Schemas slice without aliasing caller", func(t *testing.T) {
		uCopy := user
		uCopy.Schemas = []string{scim.SchemaCoreUser}
		pu := scim.ProjectUser(uCopy, scim.ParseAttributeSelection(nil))
		puSchemas := pu["schemas"].([]string)
		puSchemas[0] = "mutated"
		if uCopy.Schemas[0] != scim.SchemaCoreUser {
			t.Fatalf("ProjectUser aliased User.Schemas: got %v", uCopy.Schemas)
		}

		gCopy := group
		gCopy.Schemas = []string{scim.SchemaCoreGroup}
		pg := scim.ProjectGroup(gCopy, scim.ParseAttributeSelection(nil))
		pgSchemas := pg["schemas"].([]string)
		pgSchemas[0] = "mutated"
		if gCopy.Schemas[0] != scim.SchemaCoreGroup {
			t.Fatalf("ProjectGroup aliased Group.Schemas: got %v", gCopy.Schemas)
		}
	})
}

func TestProtocolErrorFormatting(t *testing.T) {
	err := &scim.ProtocolError{
		Status:   http.StatusConflict,
		ScimType: scim.ScimTypeUniqueness,
		Detail:   "userName already exists",
	}
	if !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "uniqueness") {
		t.Fatalf("unexpected Error() string: %q", err.Error())
	}
	resp := err.Response()
	raw, mErr := json.Marshal(resp)
	if mErr != nil {
		t.Fatal(mErr)
	}
	// RFC 7644 §3.12 requires status to be serialized as a JSON string.
	if !strings.Contains(string(raw), `"status":"409"`) {
		t.Fatalf("expected RFC 7644 string status in ErrorResponse, got %s", string(raw))
	}
	if !strings.Contains(string(raw), scim.SchemaError) {
		t.Fatalf("expected Error schema URN, got %s", string(raw))
	}
}
