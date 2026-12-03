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
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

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

	t.Run("ADV-03 sequential name and emails remove-then-add and complex name replace merge", func(t *testing.T) {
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

		// 3. Per RFC 7644 §3.5.2.3, replace on complex attribute name merges
		// specified sub-attributes and leaves unspecified sub-attributes untouched.
		// 4. remove emails followed by non-empty add promotes to EmailsReplaced=true, ClearEmails=false.
		payload2 := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "name.familyName", "value": "Lovelace"},
				{"op": "replace", "path": "name", "value": {"givenName": "Alicia"}},
				{"op": "remove", "path": "emails"},
				{"op": "add", "path": "emails", "value": [{"value": "fresh@corp.example", "type": "work"}]}
			]
		}`
		var req2 scim.PatchRequest
		if err := json.Unmarshal([]byte(payload2), &req2); err != nil {
			t.Fatal(err)
		}
		got, perr = scim.NormalizeUserPatch(req2)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.ClearName || got.NameFamilyName == nil || *got.NameFamilyName != "Lovelace" || got.NameGivenName == nil || *got.NameGivenName != "Alicia" || got.NameFormatted != nil {
			t.Fatalf("expected complex replace name to merge sub-attributes without setting ClearName: clear=%v given=%v family=%v formatted=%v",
				got.ClearName, got.NameGivenName, got.NameFamilyName, got.NameFormatted)
		}
		if !got.EmailsReplaced || got.ClearEmails || len(got.Emails) != 1 || got.Email == nil || *got.Email != "fresh@corp.example" {
			t.Fatalf("expected remove+add emails to promote to EmailsReplaced=true: replaced=%v clear=%v email=%v emails=%+v",
				got.EmailsReplaced, got.ClearEmails, got.Email, got.Emails)
		}

		// 5. Pathless Okta-style replace on name merges without setting ClearName=true.
		payloadOkta := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "value": {"name": {"givenName": "Alicia"}}}
			]
		}`
		var reqOkta scim.PatchRequest
		if err := json.Unmarshal([]byte(payloadOkta), &reqOkta); err != nil {
			t.Fatal(err)
		}
		got, perr = scim.NormalizeUserPatch(reqOkta)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if got.ClearName || got.NameGivenName == nil || *got.NameGivenName != "Alicia" || got.NameFamilyName != nil || got.NameFormatted != nil {
			t.Fatalf("expected pathless replace name to keep ClearName=false and leave unspecified sub-attrs nil: clear=%v given=%v family=%v formatted=%v",
				got.ClearName, got.NameGivenName, got.NameFamilyName, got.NameFormatted)
		}

		// 6. Explicit replace name with value: null clears all name sub-attributes and sets ClearName=true.
		payloadNull := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "name.givenName", "value": "Alicia"},
				{"op": "replace", "path": "name", "value": null}
			]
		}`
		var reqNull scim.PatchRequest
		if err := json.Unmarshal([]byte(payloadNull), &reqNull); err != nil {
			t.Fatal(err)
		}
		got, perr = scim.NormalizeUserPatch(reqNull)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if !got.ClearName || got.NameGivenName != nil || got.NameFamilyName != nil || got.NameFormatted != nil {
			t.Fatalf("expected replace name=null to set ClearName=true and clear sub-attrs: clear=%v given=%v family=%v formatted=%v",
				got.ClearName, got.NameGivenName, got.NameFamilyName, got.NameFormatted)
		}
	})

	t.Run("filtered email removals, pruning, clear flags, and remove-then-filtered-add", func(t *testing.T) {
		t.Run("standalone remove emails[type eq work].value sets ClearWorkEmail", func(t *testing.T) {
			payload := `{
				"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
				"Operations": [
					{"op": "remove", "path": "emails[type eq \"work\"].value"}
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
			if !got.ClearWorkEmail || got.ClearPrimaryEmail || got.WorkEmail != nil || got.Email != nil {
				t.Fatalf("unexpected state: clearWork=%v clearPrimary=%v work=%v email=%v",
					got.ClearWorkEmail, got.ClearPrimaryEmail, got.WorkEmail, got.Email)
			}
		})

		t.Run("standalone remove emails[primary eq true] sets ClearPrimaryEmail", func(t *testing.T) {
			payload := `{
				"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
				"Operations": [
					{"op": "remove", "path": "emails[primary eq true]"}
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
			if !got.ClearPrimaryEmail || got.ClearWorkEmail || got.PrimaryEmail != nil || got.Email != nil {
				t.Fatalf("unexpected state: clearPrimary=%v clearWork=%v primary=%v email=%v",
					got.ClearPrimaryEmail, got.ClearWorkEmail, got.PrimaryEmail, got.Email)
			}
		})

		t.Run("replace emails followed by remove emails[primary eq true] prunes Emails and clears Email", func(t *testing.T) {
			payload := `{
				"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
				"Operations": [
					{"op": "replace", "path": "emails", "value": [{"value": "a@corp.com", "type": "other", "primary": true}]},
					{"op": "remove", "path": "emails[primary eq true]"}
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
			if !got.ClearPrimaryEmail || got.PrimaryEmail != nil || got.Email != nil || len(got.Emails) != 0 {
				t.Fatalf("expected pruned Emails and nil Email: clearPrimary=%v primary=%v email=%v emails=%+v",
					got.ClearPrimaryEmail, got.PrimaryEmail, got.Email, got.Emails)
			}
		})

		t.Run("replace emails with primary work entry followed by remove emails[primary eq true] clears stale WorkEmail too", func(t *testing.T) {
			payload := `{
				"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
				"Operations": [
					{"op": "replace", "path": "emails", "value": [{"value": "w@corp.com", "type": "work", "primary": true}]},
					{"op": "remove", "path": "emails[primary eq true]"}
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
			if !got.ClearPrimaryEmail || got.PrimaryEmail != nil || got.WorkEmail != nil || got.Email != nil || len(got.Emails) != 0 {
				t.Fatalf("expected all derived email fields cleared: clearPrimary=%v primary=%v work=%v email=%v emails=%+v",
					got.ClearPrimaryEmail, got.PrimaryEmail, got.WorkEmail, got.Email, got.Emails)
			}
		})

		t.Run("remove emails followed by add emails[type eq work].value promotes ClearEmails to EmailsReplaced", func(t *testing.T) {
			payload := `{
				"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
				"Operations": [
					{"op": "remove", "path": "emails"},
					{"op": "add", "path": "emails[type eq \"work\"].value", "value": "fresh-work@corp.com"}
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
			if got.ClearEmails || !got.EmailsReplaced || got.ClearWorkEmail || got.WorkEmail == nil || *got.WorkEmail != "fresh-work@corp.com" || got.Email == nil || *got.Email != "fresh-work@corp.com" {
				t.Fatalf("expected EmailsReplaced=true and ClearEmails=false: clear=%v replaced=%v clearWork=%v work=%v email=%v",
					got.ClearEmails, got.EmailsReplaced, got.ClearWorkEmail, got.WorkEmail, got.Email)
			}
		})

		t.Run("filtered remove clear flags reset when later op sets WorkEmail or replaces emails", func(t *testing.T) {
			payload := `{
				"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
				"Operations": [
					{"op": "remove", "path": "emails[type eq \"work\"].value"},
					{"op": "remove", "path": "emails[primary eq true]"},
					{"op": "replace", "path": "emails[type eq \"work\"].value", "value": "restored@corp.com"}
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
			if got.ClearWorkEmail || !got.ClearPrimaryEmail || got.WorkEmail == nil || *got.WorkEmail != "restored@corp.com" {
				t.Fatalf("unexpected clear flags: clearWork=%v clearPrimary=%v work=%v",
					got.ClearWorkEmail, got.ClearPrimaryEmail, got.WorkEmail)
			}

			payloadReplace := `{
				"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
				"Operations": [
					{"op": "remove", "path": "emails[primary eq true]"},
					{"op": "replace", "path": "emails", "value": [{"value": "replaced@corp.com", "type": "work"}]}
				]
			}`
			var reqReplace scim.PatchRequest
			if err := json.Unmarshal([]byte(payloadReplace), &reqReplace); err != nil {
				t.Fatal(err)
			}
			got, perr = scim.NormalizeUserPatch(reqReplace)
			if perr != nil {
				t.Fatalf("unexpected error: %v", perr)
			}
			if got.ClearPrimaryEmail || got.ClearWorkEmail || got.Email == nil || *got.Email != "replaced@corp.com" {
				t.Fatalf("expected replace emails to reset filtered clear flags: clearPrimary=%v clearWork=%v email=%v",
					got.ClearPrimaryEmail, got.ClearWorkEmail, got.Email)
			}
		})
	})

	t.Run("stringified Email.Primary in PATCH email arrays and objects (Entra style)", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "emails", "value": [
					{"value": "secondary@corp.example", "type": "other", "primary": "False"},
					{"value": "primary@corp.example", "type": "other", "primary": "True"}
				]}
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
		if len(got.Emails) != 2 || got.Emails[0].Primary || !got.Emails[1].Primary {
			t.Fatalf("unexpected decoded emails: %+v", got.Emails)
		}
		if got.PrimaryEmail == nil || *got.PrimaryEmail != "primary@corp.example" || got.Email == nil || *got.Email != "primary@corp.example" {
			t.Fatalf("expected PrimaryEmail=primary@corp.example, got primary=%v email=%v", got.PrimaryEmail, got.Email)
		}

		// Single-object add and filtered object replace with stringified primary.
		payloadSingle := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "add", "path": "emails", "value": {"value": "single@corp.example", "type": "other", "primary": "True"}},
				{"op": "replace", "path": "emails[type eq \"work\"]", "value": {"value": "work@corp.example", "type": "work", "primary": "False"}}
			]
		}`
		var reqSingle scim.PatchRequest
		if err := json.Unmarshal([]byte(payloadSingle), &reqSingle); err != nil {
			t.Fatal(err)
		}
		got, perr = scim.NormalizeUserPatch(reqSingle)
		if perr != nil {
			t.Fatalf("unexpected error: %v", perr)
		}
		if len(got.Emails) != 1 || !got.Emails[0].Primary || got.PrimaryEmail == nil || *got.PrimaryEmail != "single@corp.example" {
			t.Fatalf("unexpected single add emails: %+v primary=%v", got.Emails, got.PrimaryEmail)
		}
		if got.WorkEmail == nil || *got.WorkEmail != "work@corp.example" {
			t.Fatalf("unexpected filtered object WorkEmail: %v", got.WorkEmail)
		}
	})

	t.Run("bare unknown extension schema URNs accepted for object values and remove", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "urn:ietf:params:scim:schemas:extension:custom:1.0", "value": {"tier": "gold"}},
				{"op": "remove", "path": "urn:ietf:params:scim:schemas:extension:custom:1.0"},
				{"op": "replace", "value": {
					"displayName": "Alice Custom",
					"urn:ietf:params:scim:schemas:extension:custom:1.0": {"region": "us"}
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
		if got.DisplayName == nil || *got.DisplayName != "Alice Custom" {
			t.Fatalf("unexpected DisplayName: %v", got.DisplayName)
		}
	})

	t.Run("pathless colon-qualified extension attributes ignored cleanly alongside core attributes", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "value": {
					"displayName": "Alice",
					"urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:department": "Platform",
					"urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:manager.value": "mgr-42"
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
		if got.DisplayName == nil || *got.DisplayName != "Alice" {
			t.Fatalf("unexpected DisplayName: %v", got.DisplayName)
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
		{
			name: "nested valuePath brackets in PATCH path rejected (phoneNumbers)",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: `phoneNumbers[sub[a eq "1"]].value`, Value: json.RawMessage(`"+1-555-0100"`)}},
			},
			wantScimType: scim.ScimTypeInvalidPath,
		},
		{
			name: "nested valuePath brackets in PATCH path rejected (emails)",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: `emails[sub[type eq "work"]].value`, Value: json.RawMessage(`"alice@corp.example"`)}},
			},
			wantScimType: scim.ScimTypeInvalidPath,
		},
		{
			name: "bare enterprise extension URN with non-object value in pathless object rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Value: json.RawMessage(`{"urn:ietf:params:scim:schemas:extension:enterprise:2.0:User":123}`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "bare custom extension URN with non-object value in pathless object rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Value: json.RawMessage(`{"urn:ietf:params:scim:schemas:extension:custom:1.0":123}`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "bare enterprise extension URN with non-object value in explicit path rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: `urn:ietf:params:scim:schemas:extension:enterprise:2.0:User`, Value: json.RawMessage(`123`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "bare custom extension URN with non-object value in explicit path rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: `urn:ietf:params:scim:schemas:extension:custom:1.0`, Value: json.RawMessage(`123`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "invalid stringified primary boolean in PATCH emails array rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: "emails", Value: json.RawMessage(`[{"value":"alice@corp.example","type":"work","primary":"yes"}]`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name: "invalid primary value in filtered email object rejected",
			req: scim.PatchRequest{
				Schemas:    []string{scim.SchemaPatchOp},
				Operations: []scim.PatchOperation{{Op: "replace", Path: `emails[type eq "work"]`, Value: json.RawMessage(`{"value":"alice@corp.example","primary":123}`)}},
			},
			wantScimType: scim.ScimTypeInvalidValue,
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

	t.Run("Group bare unknown extension schema URN accepted for object values and remove", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "path": "urn:ietf:params:scim:schemas:extension:custom:1.0", "value": {"owner": "ops"}},
				{"op": "remove", "path": "urn:ietf:params:scim:schemas:extension:custom:1.0"},
				{"op": "replace", "value": {
					"displayName": "ExtGroup",
					"urn:ietf:params:scim:schemas:extension:custom:1.0": {"tier": "gold"}
				}}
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
		if got.DisplayName == nil || *got.DisplayName != "ExtGroup" {
			t.Fatalf("unexpected DisplayName: %v", got.DisplayName)
		}
	})

	t.Run("Group pathless colon-qualified extension attributes ignored cleanly alongside core attributes", func(t *testing.T) {
		payload := `{
			"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
			"Operations": [
				{"op": "replace", "value": {
					"displayName": "Eng",
					"urn:ietf:params:scim:schemas:extension:custom:2.0:Group:tier": "gold"
				}}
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
		if got.DisplayName == nil || *got.DisplayName != "Eng" {
			t.Fatalf("unexpected DisplayName: %v", got.DisplayName)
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
		{
			name:         "reject nested valuePath brackets in Group members filter",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"remove","path":"members[sub[value eq \"u1\"]]"}]}`,
			wantScimType: scim.ScimTypeInvalidPath,
		},
		{
			name:         "reject bare extension URN with non-object value in Group pathless object",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","value":{"urn:ietf:params:scim:schemas:extension:custom:1.0":123}}]}`,
			wantScimType: scim.ScimTypeInvalidValue,
		},
		{
			name:         "reject bare extension URN with non-object value in Group explicit path",
			payload:      `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"urn:ietf:params:scim:schemas:extension:custom:1.0","value":123}]}`,
			wantScimType: scim.ScimTypeInvalidValue,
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

func TestNormalizeGroupPatchLinearMembershipReplay(t *testing.T) {
	// Construct a <= 256 KiB payload with a 10,000-member replace followed by
	// 499 remove/add operations (total 500 ops == MaxPatchOps).
	const initialCount = 10000
	var b strings.Builder
	b.WriteString(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[`)
	b.WriteString(`{"op":"replace","path":"members","value":[`)
	for i := 0; i < initialCount; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"value":"m%d"}`, i)
	}
	b.WriteString(`]}`)

	// 250 removes (m0..m249) + 249 adds (re-add m0, plus n1..n248).
	const removeCount = 250
	const addCount = scim.MaxPatchOps - 1 - removeCount
	for i := 0; i < removeCount; i++ {
		fmt.Fprintf(&b, `,{"op":"remove","path":"members[value eq \"m%d\"]"}`, i)
	}
	b.WriteString(`,{"op":"add","path":"members","value":{"value":"m0"}}`)
	for i := 1; i < addCount; i++ {
		fmt.Fprintf(&b, `,{"op":"add","path":"members","value":{"value":"n%d"}}`, i)
	}
	b.WriteString(`]}`)

	payload := b.String()
	if len(payload) > scim.MaxBodyBytes {
		t.Fatalf("test payload %d bytes exceeds MaxBodyBytes (%d)", len(payload), scim.MaxBodyBytes)
	}

	var req scim.PatchRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	got, perr := scim.NormalizeGroupPatch(req)
	if perr != nil {
		t.Fatalf("unexpected error: %v", perr)
	}
	applied := got.ApplyMembers([]string{"stale-member"})
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("membership normalization/replay took %v, expected linear time well under 2s", elapsed)
	}

	want := make([]string, 0, initialCount-removeCount+addCount)
	for i := removeCount; i < initialCount; i++ {
		want = append(want, fmt.Sprintf("m%d", i))
	}
	want = append(want, "m0")
	for i := 1; i < addCount; i++ {
		want = append(want, fmt.Sprintf("n%d", i))
	}

	if got.ClearMembers {
		t.Fatal("expected ClearMembers=false")
	}
	if !slices.Equal(got.ReplaceMembers, want) {
		t.Fatalf("ReplaceMembers mismatch: got len=%d, want len=%d (first diff around head/tail: got[:3]=%v tail=%v)",
			len(got.ReplaceMembers), len(want), got.ReplaceMembers[:min(3, len(got.ReplaceMembers))], got.ReplaceMembers[max(0, len(got.ReplaceMembers)-3):])
	}
	if !slices.Equal(applied, want) {
		t.Fatalf("ApplyMembers mismatch: got len=%d, want len=%d", len(applied), len(want))
	}
}

func makeCaseVariants(word string, count int) []string {
	out := make([]string, 0, count)
	letters := []byte(strings.ToLower(word))
	limit := 1 << len(letters)
	for mask := 0; mask < limit && len(out) < count; mask++ {
		buf := make([]byte, len(letters))
		for i, c := range letters {
			if (mask>>i)&1 == 1 && c >= 'a' && c <= 'z' {
				buf[i] = c - ('a' - 'A')
			} else {
				buf[i] = c
			}
		}
		out = append(out, string(buf))
	}
	// If more keys than 2^len(word) are requested, pad with surrounding spaces
	// (which TrimSpace collapses to the same target attribute).
	for pad := 1; len(out) < count; pad++ {
		out = append(out, strings.Repeat(" ", pad)+word)
	}
	return out
}

func buildJSONObjectPayload(keys []string, rawVal string) json.RawMessage {
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		b.WriteString(rawVal)
	}
	b.WriteByte('}')
	return json.RawMessage(b.String())
}

func TestNormalizePatchPathlessMaxPatchOpsEnforcement(t *testing.T) {
	t.Run("Group pathless case-variant members keys across ops exceeding MaxPatchOps rejected", func(t *testing.T) {
		// 5 ops * 101 distinct case-variant "members" keys = 505 > MaxPatchOps (500).
		variants := makeCaseVariants("members", 101)
		objRaw := buildJSONObjectPayload(variants, `[{"value":"u1"}]`)
		ops := make([]scim.PatchOperation, 5)
		for i := range ops {
			ops[i] = scim.PatchOperation{Op: "add", Value: objRaw}
		}
		_, perr := scim.NormalizeGroupPatch(scim.PatchRequest{
			Schemas:    []string{scim.SchemaPatchOp},
			Operations: ops,
		})
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidValue {
			t.Fatalf("expected 400 invalidValue for >MaxPatchOps pathless Group keys, got %v", perr)
		}
	})

	t.Run("Group single pathless op with 501 case/whitespace-variant members keys rejected", func(t *testing.T) {
		variants := makeCaseVariants("members", scim.MaxPatchOps+1)
		objRaw := buildJSONObjectPayload(variants, `[{"value":"u1"}]`)
		_, perr := scim.NormalizeGroupPatch(scim.PatchRequest{
			Schemas:    []string{scim.SchemaPatchOp},
			Operations: []scim.PatchOperation{{Op: "add", Value: objRaw}},
		})
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidValue {
			t.Fatalf("expected 400 invalidValue, got %v", perr)
		}
	})

	t.Run("Group core-schema wrapper exceeding MaxPatchOps rejected (pathless and explicit path)", func(t *testing.T) {
		variants := makeCaseVariants("displayName", scim.MaxPatchOps+1)
		inner := buildJSONObjectPayload(variants, `"Eng"`)

		wrappedPathless := json.RawMessage(fmt.Sprintf(`{%q:%s}`, scim.SchemaCoreGroup, string(inner)))
		_, perr := scim.NormalizeGroupPatch(scim.PatchRequest{
			Schemas:    []string{scim.SchemaPatchOp},
			Operations: []scim.PatchOperation{{Op: "replace", Value: wrappedPathless}},
		})
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidValue {
			t.Fatalf("expected 400 invalidValue for pathless core Group wrapper, got %v", perr)
		}

		_, perr = scim.NormalizeGroupPatch(scim.PatchRequest{
			Schemas:    []string{scim.SchemaPatchOp},
			Operations: []scim.PatchOperation{{Op: "replace", Path: scim.SchemaCoreGroup, Value: inner}},
		})
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidValue {
			t.Fatalf("expected 400 invalidValue for explicit core Group wrapper path, got %v", perr)
		}
	})

	t.Run("User pathless case-variant keys exceeding MaxPatchOps rejected", func(t *testing.T) {
		variants := makeCaseVariants("displayName", scim.MaxPatchOps+1)
		objRaw := buildJSONObjectPayload(variants, `"Alice"`)
		_, perr := scim.NormalizeUserPatch(scim.PatchRequest{
			Schemas:    []string{scim.SchemaPatchOp},
			Operations: []scim.PatchOperation{{Op: "replace", Value: objRaw}},
		})
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidValue {
			t.Fatalf("expected 400 invalidValue for >MaxPatchOps pathless User keys, got %v", perr)
		}
	})

	t.Run("User core-schema wrapper exceeding MaxPatchOps rejected (pathless and explicit path)", func(t *testing.T) {
		variants := makeCaseVariants("displayName", scim.MaxPatchOps+1)
		inner := buildJSONObjectPayload(variants, `"Alice"`)

		wrappedPathless := json.RawMessage(fmt.Sprintf(`{%q:%s}`, scim.SchemaCoreUser, string(inner)))
		_, perr := scim.NormalizeUserPatch(scim.PatchRequest{
			Schemas:    []string{scim.SchemaPatchOp},
			Operations: []scim.PatchOperation{{Op: "replace", Value: wrappedPathless}},
		})
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidValue {
			t.Fatalf("expected 400 invalidValue for pathless core User wrapper, got %v", perr)
		}

		_, perr = scim.NormalizeUserPatch(scim.PatchRequest{
			Schemas:    []string{scim.SchemaPatchOp},
			Operations: []scim.PatchOperation{{Op: "replace", Path: scim.SchemaCoreUser, Value: inner}},
		})
		if perr == nil || perr.Status != http.StatusBadRequest || perr.ScimType != scim.ScimTypeInvalidValue {
			t.Fatalf("expected 400 invalidValue for explicit core User wrapper path, got %v", perr)
		}
	})
}
