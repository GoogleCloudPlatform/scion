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
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
)

func TestParseBoolFlexible(t *testing.T) {
	valid := []struct {
		raw  string
		want bool
	}{
		{`true`, true},
		{`false`, false},
		{`"True"`, true},
		{`"False"`, false},
		{`"true"`, true},
		{`"false"`, false},
		{`"TRUE"`, true},
		{`"FALSE"`, false},
	}
	for _, tc := range valid {
		got, err := scim.ParseBoolFlexible(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("ParseBoolFlexible(%s) failed: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseBoolFlexible(%s) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	invalid := []string{``, `null`, `1`, `0`, `"1"`, `"yes"`, `{}`, `[]`}
	for _, raw := range invalid {
		if got, err := scim.ParseBoolFlexible(json.RawMessage(raw)); err == nil {
			t.Fatalf("ParseBoolFlexible(%s) = %v, want error", raw, got)
		}
	}
}

func TestNormalizeUserPatchIdPFixtures(t *testing.T) {
	t.Run("Microsoft Entra ID capitalized op and stringified bool deactivation", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "Replace", "path": "active", "value": "False"},
				{"op": "Add", "path": "emails[type eq \"work\"].value", "value": "Alice.Updated@Contoso.com"},
				{"op": "Replace", "path": "name.givenName", "value": "Alice"},
				{"op": "Replace", "path": "name.familyName", "value": "Cooper"},
				{"op": "Replace", "path": "displayName", "value": "Alice Cooper"}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.Active == nil || *got.Active != false {
			t.Fatalf("expected Active=false, got %v", got.Active)
		}
		if got.WorkEmail == nil || *got.WorkEmail != "alice.updated@contoso.com" {
			t.Fatalf("expected WorkEmail=alice.updated@contoso.com, got %v", got.WorkEmail)
		}
		if got.Email == nil || *got.Email != "alice.updated@contoso.com" {
			t.Fatalf("expected Email=alice.updated@contoso.com, got %v", got.Email)
		}
		if got.NameGivenName == nil || *got.NameGivenName != "Alice" {
			t.Fatalf("expected NameGivenName=Alice, got %v", got.NameGivenName)
		}
		if got.NameFamilyName == nil || *got.NameFamilyName != "Cooper" {
			t.Fatalf("expected NameFamilyName=Cooper, got %v", got.NameFamilyName)
		}
		if got.DisplayName == nil || *got.DisplayName != "Alice Cooper" {
			t.Fatalf("expected DisplayName=Alice Cooper, got %v", got.DisplayName)
		}
	})

	t.Run("Okta pathless object replace", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{
					"op": "replace",
					"value": {
						"active": false,
						"userName": "alice@okta-corp.example",
						"displayName": "Alice Okta",
						"externalId": "00u12345",
						"name": {
							"formatted": "Alice Okta",
							"givenName": "Alice",
							"familyName": "Okta"
						},
						"emails": [
							{"value": "alice@okta-corp.example", "type": "work", "primary": true}
						]
					}
				}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.Active == nil || *got.Active != false {
			t.Fatalf("expected Active=false, got %v", got.Active)
		}
		if got.UserName == nil || *got.UserName != "alice@okta-corp.example" {
			t.Fatalf("unexpected UserName: %v", got.UserName)
		}
		if got.ExternalID == nil || *got.ExternalID != "00u12345" || got.ClearExternalID {
			t.Fatalf("unexpected ExternalID: %v clear=%v", got.ExternalID, got.ClearExternalID)
		}
		if got.NameFormatted == nil || *got.NameFormatted != "Alice Okta" {
			t.Fatalf("unexpected NameFormatted: %v", got.NameFormatted)
		}
		if got.Email == nil || *got.Email != "alice@okta-corp.example" || len(got.Emails) != 1 {
			t.Fatalf("unexpected emails: email=%v emails=%+v", got.Email, got.Emails)
		}
	})

	t.Run("Google Cloud Identity primary email filter and remove optional fields", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "emails[primary eq true].value", "value": "alice@gcp-org.example"},
				{"op": "remove", "path": "externalId"},
				{"op": "remove", "path": "displayName"}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.PrimaryEmail == nil || *got.PrimaryEmail != "alice@gcp-org.example" {
			t.Fatalf("unexpected PrimaryEmail: %v", got.PrimaryEmail)
		}
		if !got.ClearExternalID || got.ExternalID != nil {
			t.Fatalf("expected ClearExternalID=true, got clear=%v val=%v", got.ClearExternalID, got.ExternalID)
		}
		if !got.ClearDisplayName || got.DisplayName != nil {
			t.Fatalf("expected ClearDisplayName=true, got clear=%v val=%v", got.ClearDisplayName, got.DisplayName)
		}
	})

	t.Run("ADV-01 Entra ID multi-op PATCH with enterprise extension, core wrapper, and RFC 7643 unmapped attrs", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "Replace", "path": "active", "value": "False"},
				{"op": "Replace", "path": "urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:department", "value": "Platform"},
				{"op": "Add", "path": "urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:manager.value", "value": "mgr-42"},
				{"op": "Replace", "path": "nickName", "value": "Ali"},
				{"op": "Replace", "path": "preferredLanguage", "value": "en-US"},
				{"op": "Replace", "path": "locale", "value": "en-US"},
				{"op": "Replace", "path": "timezone", "value": "America/Los_Angeles"},
				{"op": "Replace", "path": "userType", "value": "Employee"},
				{"op": "Replace", "path": "profileUrl", "value": "https://intranet.example/alice"},
				{"op": "Replace", "path": "phoneNumbers[type eq \"work\"].value", "value": "+1-555-0100"},
				{"op": "Replace", "path": "addresses[type eq \"work\"].country", "value": "US"},
				{"op": "Replace", "path": "roles", "value": [{"value": "engineer"}]},
				{"op": "Replace", "value": {
					"urn:ietf:params:scim:schemas:core:2.0:User": {
						"displayName": "Alice Enterprise"
					},
					"urn:ietf:params:scim:schemas:extension:enterprise:2.0:User": {
						"costCenter": "CC-99",
						"division": "Cloud"
					}
				}}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.Active == nil || *got.Active != false {
			t.Fatalf("expected Active=false, got %v", got.Active)
		}
		if got.DisplayName == nil || *got.DisplayName != "Alice Enterprise" {
			t.Fatalf("expected DisplayName from core URN wrapper, got %v", got.DisplayName)
		}
	})

	t.Run("ADV-02 filtered email precedence and home/secondary email non-overwrite", func(t *testing.T) {
		// Home / other / primary=false must NOT populate patch.Email.
		homeOnly := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "emails[type eq \"home\"].value", "value": "alice.home@gmail.com"},
				{"op": "replace", "path": "emails[type eq \"other\"].value", "value": "alice.other@gmail.com"},
				{"op": "replace", "path": "emails[type eq \"work\" and primary eq false].value", "value": "alice.secondary@corp.example"}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(homeOnly), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.Email != nil || got.PrimaryEmail != nil || got.WorkEmail != nil {
			t.Fatalf("home/secondary emails must not populate Email/PrimaryEmail/WorkEmail: email=%v primary=%v work=%v",
				got.Email, got.PrimaryEmail, got.WorkEmail)
		}

		// PrimaryEmail > WorkEmail > first-match Emails across ops; compound AND primary=true wins.
		precedence := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "emails[type eq \"work\" and primary eq true].value", "value": "primary@corp.example"},
				{"op": "replace", "path": "emails[type eq \"work\"].value", "value": "work@corp.example"},
				{"op": "add", "path": "emails", "value": [{"value": "home@gmail.com", "type": "home"}]}
			]
		}`
		if err := json.Unmarshal([]byte(precedence), &req); err != nil {
			t.Fatal(err)
		}
		got, perr = scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.PrimaryEmail == nil || *got.PrimaryEmail != "primary@corp.example" {
			t.Fatalf("expected PrimaryEmail=primary@corp.example, got %v", got.PrimaryEmail)
		}
		if got.WorkEmail == nil || *got.WorkEmail != "work@corp.example" {
			t.Fatalf("expected WorkEmail=work@corp.example, got %v", got.WorkEmail)
		}
		if got.Email == nil || *got.Email != "primary@corp.example" {
			t.Fatalf("expected Email to retain PrimaryEmail precedence, got %v", got.Email)
		}

		// First primary and first work match win in array replace (matching User.PrimaryEmail()).
		multiEmails := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "emails", "value": [
					{"value": "first-work@corp.example", "type": "work"},
					{"value": "second-work@corp.example", "type": "work"},
					{"value": "first-primary@corp.example", "type": "other", "primary": true},
					{"value": "second-primary@corp.example", "type": "other", "primary": true}
				]}
			]
		}`
		if err := json.Unmarshal([]byte(multiEmails), &req); err != nil {
			t.Fatal(err)
		}
		got, perr = scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.PrimaryEmail == nil || *got.PrimaryEmail != "first-primary@corp.example" {
			t.Fatalf("expected first primary email, got %v", got.PrimaryEmail)
		}
		if got.WorkEmail == nil || *got.WorkEmail != "first-work@corp.example" {
			t.Fatalf("expected first work email, got %v", got.WorkEmail)
		}
		if got.Email == nil || *got.Email != "first-primary@corp.example" {
			t.Fatalf("expected Email=first-primary@corp.example, got %v", got.Email)
		}
	})

	t.Run("ADV-03 sequential name and emails remove-then-add and whole-object replace", func(t *testing.T) {
		// 1. remove name followed by add name.givenName keeps ClearName=true.
		// 2. remove emails followed by add emails [] keeps ClearEmails=true.
		payload1 := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "remove", "path": "name"},
				{"op": "add", "path": "name", "value": {}},
				{"op": "add", "path": "name.givenName", "value": "Alice"},
				{"op": "remove", "path": "emails"},
				{"op": "add", "path": "emails", "value": []}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload1), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if !got.ClearName {
			t.Fatal("expected ClearName=true to be preserved across empty add name {} and add name.givenName")
		}
		if got.NameGivenName == nil || *got.NameGivenName != "Alice" || got.NameFamilyName != nil {
			t.Fatalf("unexpected name fields: given=%v family=%v", got.NameGivenName, got.NameFamilyName)
		}
		if !got.ClearEmails || got.EmailsReplaced {
			t.Fatalf("expected ClearEmails=true and EmailsReplaced=false after empty add, got clear=%v replaced=%v",
				got.ClearEmails, got.EmailsReplaced)
		}

		// 3. whole-object replace name clears prior subfields and sets ClearName=true.
		// 4. remove emails followed by non-empty add promotes to EmailsReplaced=true, ClearEmails=false.
		payload2 := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "name.familyName", "value": "Stale"},
				{"op": "replace", "path": "name", "value": {"givenName": "Fresh"}},
				{"op": "remove", "path": "emails"},
				{"op": "add", "path": "emails", "value": [{"value": "fresh@corp.example", "type": "work"}]}
			]
		}`
		if err := json.Unmarshal([]byte(payload2), &req); err != nil {
			t.Fatal(err)
		}
		got, perr = scim.NormalizeUserPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if !got.ClearName || got.NameFamilyName != nil || got.NameGivenName == nil || *got.NameGivenName != "Fresh" {
			t.Fatalf("expected whole-object replace name to clear stale familyName and set ClearName=true: clear=%v given=%v family=%v",
				got.ClearName, got.NameGivenName, got.NameFamilyName)
		}
		if !got.EmailsReplaced || got.ClearEmails || len(got.Emails) != 1 || got.Email == nil || *got.Email != "fresh@corp.example" {
			t.Fatalf("expected remove+add emails to promote to EmailsReplaced=true: replaced=%v clear=%v email=%v emails=%+v",
				got.EmailsReplaced, got.ClearEmails, got.Email, got.Emails)
		}
	})
}

func TestNormalizeUserPatchValidationErrors(t *testing.T) {
	tooManyOps := make([]scim.PatchOperation, scim.MaxPatchOps+1)
	for i := range tooManyOps {
		tooManyOps[i] = scim.PatchOperation{Op: "replace", Path: "displayName", Value: json.RawMessage(`"Alice"`)}
	}

	tests := []struct {
		name         string
		req          scim.PatchRequest
		wantScimType string
	}{
		{
			name: "missing PatchOp schema",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaCoreUser},
				Operations: []scim.PatchOperation{{Op: "replace", Path: "active", Value: json.RawMessage(`false`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "empty operations",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: nil,
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "exceeds MaxPatchOps",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: tooManyOps,
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "immutable id path",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: "id", Value: json.RawMessage(`"new-id"`)}},
			},
			wantScimType: scim.ScimTypeMutability,
		},
		{
			name: "immutable id in pathless replace",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Value: json.RawMessage(`{"id":"new-id"}`)}},
			},
			wantScimType: scim.ScimTypeMutability,
		},
		{
			name: "immutable meta.created",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: "meta.created", Value: json.RawMessage(`"2026-01-01T00:00:00Z"`)}},
			},
			wantScimType: scim.ScimTypeMutability,
		},
		{
			name: "cannot remove required userName",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "remove", Path: "userName"}},
			},
			wantScimType: scim.ScimTypeMutability,
		},
		{
			name: "cannot remove active",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "remove", Path: "active"}},
			},
			wantScimType: scim.ScimTypeMutability,
		},
		{
			name: "remove without path is noTarget",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "remove"}},
			},
			wantScimType: scim.ScimTypeNoTarget,
		},
		{
			name: "malformed path syntax",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: `emails[type eq`, Value: json.RawMessage(`"a@b.com"`)}},
			},
			wantScimType: scim.ScimTypeInvalidPath,
		},
		{
			name: "invalid bool value for active",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: "active", Value: json.RawMessage(`123`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "empty userName value rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: "userName", Value: json.RawMessage(`"   "`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "invalid email address in work email filter",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: `emails[type eq "work"].value`, Value: json.RawMessage(`"not-an-email"`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "null userName value rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: "userName", Value: json.RawMessage(`null`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "null active value rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: "active", Value: json.RawMessage(`null`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "wrong schema URN prefix on User patch rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: scim.SchemaCoreGroup + ":displayName", Value: json.RawMessage(`"Alice"`)}},
			},
			wantScimType: scim.ScimTypeInvalidPath,
		},
		{
			name: "ADV-01 cross-resource Group URN wrapper in pathless User patch rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Value: json.RawMessage(`{"urn:ietf:params:scim:schemas:core:2.0:Group":{"displayName":"X"}}`)}},
			},
			wantScimType: scim.ScimTypeInvalidPath,
		},
		{
			name: "ADV-01 immutable id inside core User URN wrapper rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Value: json.RawMessage(`{"urn:ietf:params:scim:schemas:core:2.0:User":{"id":"u2"}}`)}},
			},
			wantScimType: scim.ScimTypeMutability,
		},
		{
			name: "ADV-01 malformed extension URN path rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: `urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:bad[filter`, Value: json.RawMessage(`"x"`)}},
			},
			wantScimType: scim.ScimTypeInvalidPath,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, perr := scim.NormalizeUserPatch(tc.req)
			if perr == nil {
				t.Fatalf("expected error %q, got nil", tc.wantScimType)
			}
			if perr.Status != http.StatusBadRequest || perr.ScimType != tc.wantScimType {
				t.Fatalf("got status=%d scimType=%q, want 400 %q (detail=%q)",
					perr.Status, perr.ScimType, tc.wantScimType, perr.Detail)
			}
		})
	}

	t.Run("ADV-08 remove active detail does not call active required", func(t *testing.T) {
		_, perr := scim.NormalizeUserPatch(scim.PatchRequest{
			Schemas:    []string{scim.SchemaPatchOp},
			Operations: []scim.PatchOperation{{Op: "remove", Path: "active"}},
		})
		if perr == nil || perr.ScimType != scim.ScimTypeMutability {
			t.Fatalf("expected mutability error, got %v", perr)
		}
		if perr.Detail != `attribute "active" cannot be removed` {
			t.Fatalf("unexpected active remove detail: %q", perr.Detail)
		}
	})
}

func TestNormalizeGroupPatchIdPFixturesAndOrdering(t *testing.T) {
	t.Run("Okta remove members[value eq uid] followed by single-object add preserves order", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "remove", "path": "members[value eq \"u1\"]"},
				{"op": "add", "path": "members", "value": {"value": "u1"}},
				{"op": "add", "path": "members", "value": [{"value": "u2", "type": "User"}]}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeGroupPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if len(got.MemberOps) != 3 {
			t.Fatalf("expected 3 ordered member ops, got %+v", got.MemberOps)
		}
		if got.MemberOps[0].Kind != scim.MemberOpRemove || !slices.Equal(got.MemberOps[0].MemberIDs, []string{"u1"}) {
			t.Fatalf("unexpected op 0: %+v", got.MemberOps[0])
		}
		if got.MemberOps[1].Kind != scim.MemberOpAdd || !slices.Equal(got.MemberOps[1].MemberIDs, []string{"u1"}) {
			t.Fatalf("unexpected op 1: %+v", got.MemberOps[1])
		}
		if got.MemberOps[2].Kind != scim.MemberOpAdd || !slices.Equal(got.MemberOps[2].MemberIDs, []string{"u2"}) {
			t.Fatalf("unexpected op 2: %+v", got.MemberOps[2])
		}
		applied := got.ApplyMembers([]string{"u1", "u3"})
		if !slices.Equal(applied, []string{"u3", "u1", "u2"}) {
			t.Fatalf("ApplyMembers = %v, want [u3 u1 u2]", applied)
		}
	})

	t.Run("Entra ID members array remove and displayName replace", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "Remove", "path": "members", "value": [{"value": "u1"}, {"value": "u2"}]},
				{"op": "Replace", "path": "displayName", "value": "Platform Engineers"},
				{"op": "Replace", "path": "externalId", "value": "entra-grp-99"}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeGroupPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.DisplayName == nil || *got.DisplayName != "Platform Engineers" {
			t.Fatalf("unexpected DisplayName: %v", got.DisplayName)
		}
		if got.ExternalID == nil || *got.ExternalID != "entra-grp-99" {
			t.Fatalf("unexpected ExternalID: %v", got.ExternalID)
		}
		if got.ClearMembers {
			t.Fatal("expected ClearMembers=false when removing specific members")
		}
		applied := got.ApplyMembers([]string{"u1", "u2", "u3"})
		if !slices.Equal(applied, []string{"u3"}) {
			t.Fatalf("ApplyMembers = %v, want [u3]", applied)
		}
	})

	t.Run("remove members with empty or null value clears all members", func(t *testing.T) {
		for _, payload := range []string{
			`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"members"}]}`,
			`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"members","value":null}]}`,
		} {
			var req scim.PatchRequest
			if err := json.Unmarshal([]byte(payload), &req); err != nil {
				t.Fatal(err)
			}
			got, perr := scim.NormalizeGroupPatch(req)
			if perr != nil {
				t.Fatalf("unexpected error: %v", perr)
			}
			if !got.ClearMembers {
				t.Fatalf("expected ClearMembers=true for %s", payload)
			}
			if applied := got.ApplyMembers([]string{"u1", "u2"}); len(applied) != 0 {
				t.Fatalf("expected empty members after clear, got %v", applied)
			}
		}
	})

	t.Run("replace members with empty array clears, and replace then add preserves order", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "members", "value": []},
				{"op": "add", "path": "members", "value": [{"value": "u9"}]}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeGroupPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.ClearMembers {
			t.Fatal("expected ClearMembers=false after subsequent add")
		}
		if !slices.Equal(got.ReplaceMembers, []string{"u9"}) {
			t.Fatalf("ReplaceMembers = %v, want [u9]", got.ReplaceMembers)
		}
		if applied := got.ApplyMembers([]string{"u1", "u2"}); !slices.Equal(applied, []string{"u9"}) {
			t.Fatalf("ApplyMembers = %v, want [u9]", applied)
		}
	})

	t.Run("pathless object replace on Group", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{
					"op": "replace",
					"value": {
						"displayName": "Security",
						"externalId": "sec-1",
						"members": [{"value": "u1"}, {"value": "u2"}]
					}
				}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeGroupPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.DisplayName == nil || *got.DisplayName != "Security" {
			t.Fatalf("unexpected DisplayName: %v", got.DisplayName)
		}
		if !slices.Equal(got.ReplaceMembers, []string{"u1", "u2"}) {
			t.Fatalf("ReplaceMembers = %v, want [u1 u2]", got.ReplaceMembers)
		}
	})

	t.Run("clear then remove then add yields consistent ReplaceMembers and ApplyMembers", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "remove", "path": "members"},
				{"op": "remove", "path": "members[value eq \"u1\"]"},
				{"op": "add", "path": "members", "value": [{"value": "u2"}]}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeGroupPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.ClearMembers {
			t.Fatal("expected ClearMembers=false after add")
		}
		if !slices.Equal(got.ReplaceMembers, []string{"u2"}) {
			t.Fatalf("ReplaceMembers = %v, want [u2]", got.ReplaceMembers)
		}
		if applied := got.ApplyMembers([]string{"u1", "u3"}); !slices.Equal(applied, []string{"u2"}) {
			t.Fatalf("ApplyMembers = %v, want [u2]", applied)
		}
	})

	t.Run("remove members with empty array does not clear existing members", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "remove", "path": "members", "value": []}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeGroupPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.ClearMembers {
			t.Fatal("expected ClearMembers=false for empty array remove")
		}
		if applied := got.ApplyMembers([]string{"u1"}); !slices.Equal(applied, []string{"u1"}) {
			t.Fatalf("ApplyMembers = %v, want [u1]", applied)
		}
	})

	t.Run("ADV-01 Group pathless core URN wrapper and extension URN ignored", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{
					"op": "replace",
					"value": {
						"urn:ietf:params:scim:schemas:core:2.0:Group": {"displayName": "CoreWrapped"},
						"urn:ietf:params:scim:schemas:extension:custom:2.0:Group": {"owner": "ops"}
					}
				},
				{"op": "replace", "path": "urn:ietf:params:scim:schemas:extension:custom:2.0:Group:tier", "value": "gold"}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeGroupPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.DisplayName == nil || *got.DisplayName != "CoreWrapped" {
			t.Fatalf("unexpected DisplayName: %v", got.DisplayName)
		}
	})

	t.Run("ADV-07 compound members[value eq uid and type eq User] remove filter in either order", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "remove", "path": "members[value eq \"u1\" and type eq \"User\"]"},
				{"op": "remove", "path": "members[type eq \"user\" and value eq \"u2\"]"}
			]
		}`
		var req scim.PatchRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			t.Fatal(err)
		}
		got, perr := scim.NormalizeGroupPatch(req)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if applied := got.ApplyMembers([]string{"u1", "u2", "u3"}); !slices.Equal(applied, []string{"u3"}) {
			t.Fatalf("ApplyMembers = %v, want [u3]", applied)
		}
	})
}

func TestNormalizeGroupPatchValidationErrors(t *testing.T) {
	tests := []struct {
		name         string
		payload      string
		wantScimType string
	}{
		{
			name:         "reject nested Group member type",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"add","path":"members","value":[{"value":"g2","type":"Group"}]}]}`,
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name:         "reject empty member value",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"add","path":"members","value":{"value":"   "}}]}`,
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name:         "reject remove displayName as mutability",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"displayName"}]}`,
			wantScimType: scim.ScimTypeMutability,
		},
		{
			name:         "reject immutable id",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"id","value":"g2"}]}`,
			wantScimType: scim.ScimTypeMutability,
		},
		{
			name:         "reject invalid members filter path",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"members[display eq \"Alice\"]"}]}`,
			wantScimType: scim.ScimTypeInvalidPath,
		},
		{
			name:         "reject empty displayName",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"displayName","value":""}]}`,
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name:         "ADV-07 reject compound members filter with type eq Group",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"members[value eq \"g2\" and type eq \"Group\"]"}]}`,
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name:         "ADV-07 reject compound members filter with ne operator",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"members[value eq \"u1\" and type ne \"Group\"]"}]}`,
			wantScimType: scim.ScimTypeInvalidPath,
		},
		{
			name:         "ADV-01 reject cross-resource User URN wrapper on Group patch",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","value":{"urn:ietf:params:scim:schemas:core:2.0:User":{"active":false}}}]}`,
			wantScimType: scim.ScimTypeInvalidPath,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var req scim.PatchRequest
			if err := json.Unmarshal([]byte(tc.payload), &req); err != nil {
				t.Fatal(err)
			}
			_, perr := scim.NormalizeGroupPatch(req)
			if perr == nil {
				t.Fatalf("expected error %q, got nil", tc.wantScimType)
			}
			if perr.Status != http.StatusBadRequest || perr.ScimType != tc.wantScimType {
				t.Fatalf("got status=%d scimType=%q, want 400 %q (detail=%q)",
					perr.Status, perr.ScimType, tc.wantScimType, perr.Detail)
			}
		})
	}
}
