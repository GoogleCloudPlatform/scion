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
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
)

func TestParseFilterValid(t *testing.T) {
	t.Run("simple equality and case-insensitive operators", func(t *testing.T) {
		expr, err := scim.ParseFilter(`userName EQ "alice@example.com"`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		cmp, ok := expr.(*scim.CompareExpr)
		if !ok {
			t.Fatalf("expected *CompareExpr, got %T", expr)
		}
		if cmp.Path.Name != "userName" || cmp.Path.SubAttr != "" || cmp.Path.URI != "" {
			t.Errorf("unexpected path: %+v", cmp.Path)
		}
		if cmp.Op != scim.OpEq {
			t.Errorf("got op %q, want %q", cmp.Op, scim.OpEq)
		}
		if cmp.Value.Kind != scim.ValueString || cmp.Value.String != "alice@example.com" {
			t.Errorf("unexpected value: %+v", cmp.Value)
		}
	})

	t.Run("presence operator and all comparison operators", func(t *testing.T) {
		cases := []struct {
			input string
			op    scim.CompareOp
			kind  scim.FilterValueKind
		}{
			{`externalId pr`, scim.OpPr, scim.ValueNull},
			{`externalId PR`, scim.OpPr, scim.ValueNull},
			{`userName ne "bob"`, scim.OpNe, scim.ValueString},
			{`displayName co "Smith"`, scim.OpCo, scim.ValueString},
			{`userName sw "alice"`, scim.OpSw, scim.ValueString},
			{`userName ew "@example.com"`, scim.OpEw, scim.ValueString},
			{`meta.lastModified gt "2026-01-01T00:00:00Z"`, scim.OpGt, scim.ValueString},
			{`meta.lastModified ge "2026-01-01T00:00:00Z"`, scim.OpGe, scim.ValueString},
			{`age lt 42`, scim.OpLt, scim.ValueNumber},
			{`score le -3.14e+2`, scim.OpLe, scim.ValueNumber},
			{`active eq true`, scim.OpEq, scim.ValueBool},
			{`active eq false`, scim.OpEq, scim.ValueBool},
			{`externalId eq null`, scim.OpEq, scim.ValueNull},
		}
		for _, tc := range cases {
			t.Run(tc.input, func(t *testing.T) {
				expr, err := scim.ParseFilter(tc.input)
				if err != nil {
					t.Fatalf("ParseFilter(%q) failed: %v", tc.input, err)
				}
				cmp, ok := expr.(*scim.CompareExpr)
				if !ok {
					t.Fatalf("expected *CompareExpr, got %T", expr)
				}
				if cmp.Op != tc.op {
					t.Fatalf("got op %q, want %q", cmp.Op, tc.op)
				}
				if cmp.Op != scim.OpPr && cmp.Value.Kind != tc.kind {
					t.Fatalf("got kind %v, want %v", cmp.Value.Kind, tc.kind)
				}
			})
		}
	})

	t.Run("JSON string escapes including quotes, slashes, newlines, tabs, unicode, and valid surrogate pair", func(t *testing.T) {
		expr, err := scim.ParseFilter(`displayName eq "Alice \"The Boss\" \\ \n\t\u0041\u00e9\uD83D\uDE00"`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		cmp := expr.(*scim.CompareExpr)
		want := "Alice \"The Boss\" \\ \n\tAé😀"
		if cmp.Value.String != want {
			t.Fatalf("got %q, want %q", cmp.Value.String, want)
		}
	})

	t.Run("schema URN prefixed attribute path", func(t *testing.T) {
		expr, err := scim.ParseFilter(`urn:ietf:params:scim:schemas:core:2.0:User:name.givenName eq "Alice"`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		cmp := expr.(*scim.CompareExpr)
		if cmp.Path.URI != scim.SchemaCoreUser || cmp.Path.Name != "name" || cmp.Path.SubAttr != "givenName" {
			t.Fatalf("unexpected URN AttrPath: %+v", cmp.Path)
		}
	})

	t.Run("operator precedence: not > and > or", func(t *testing.T) {
		// a eq "1" or not (b eq "2") and c eq "3"
		// must parse as: (a eq "1") or ((not (b eq "2")) and (c eq "3"))
		expr, err := scim.ParseFilter(`a eq "1" OR NOT (b eq "2") AND c eq "3"`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		orExpr, ok := expr.(*scim.LogicalExpr)
		if !ok || orExpr.Op != scim.LogicalOr {
			t.Fatalf("expected top-level OR, got %T (%+v)", expr, expr)
		}
		if left, ok := orExpr.Left.(*scim.CompareExpr); !ok || left.Path.Name != "a" {
			t.Fatalf("expected left=a, got %#v", orExpr.Left)
		}
		andExpr, ok := orExpr.Right.(*scim.LogicalExpr)
		if !ok || andExpr.Op != scim.LogicalAnd {
			t.Fatalf("expected right=AND, got %#v", orExpr.Right)
		}
		notExpr, ok := andExpr.Left.(*scim.NotExpr)
		if !ok {
			t.Fatalf("expected AND.Left=NOT, got %#v", andExpr.Left)
		}
		if inner, ok := notExpr.Expr.(*scim.CompareExpr); !ok || inner.Path.Name != "b" {
			t.Fatalf("expected NOT(b), got %#v", notExpr.Expr)
		}
		if right, ok := andExpr.Right.(*scim.CompareExpr); !ok || right.Path.Name != "c" {
			t.Fatalf("expected AND.Right=c, got %#v", andExpr.Right)
		}
	})

	t.Run("parentheses override precedence", func(t *testing.T) {
		expr, err := scim.ParseFilter(`(a eq "1" or b eq "2") and c eq "3"`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		andExpr, ok := expr.(*scim.LogicalExpr)
		if !ok || andExpr.Op != scim.LogicalAnd {
			t.Fatalf("expected top-level AND, got %#v", expr)
		}
		orExpr, ok := andExpr.Left.(*scim.LogicalExpr)
		if !ok || orExpr.Op != scim.LogicalOr {
			t.Fatalf("expected left=OR, got %#v", andExpr.Left)
		}
	})

	t.Run("valuePath without trailing sub-attribute comparison", func(t *testing.T) {
		expr, err := scim.ParseFilter(`members[value eq "u1"]`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		vp, ok := expr.(*scim.ValuePathExpr)
		if !ok {
			t.Fatalf("expected *ValuePathExpr, got %T", expr)
		}
		if vp.Path.Name != "members" || vp.SubAttr != "" || vp.Op != "" {
			t.Fatalf("unexpected ValuePathExpr: %+v", vp)
		}
		inner, ok := vp.Filter.(*scim.CompareExpr)
		if !ok || inner.Path.Name != "value" || inner.Op != scim.OpEq || inner.Value.String != "u1" {
			t.Fatalf("unexpected inner filter: %#v", vp.Filter)
		}
	})

	t.Run("valuePath with trailing sub-attribute comparison (Okta/Entra style)", func(t *testing.T) {
		expr, err := scim.ParseFilter(`emails[type eq "work"].value eq "alice@example.com"`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		vp, ok := expr.(*scim.ValuePathExpr)
		if !ok {
			t.Fatalf("expected *ValuePathExpr, got %T", expr)
		}
		if vp.Path.Name != "emails" || vp.SubAttr != "value" || vp.Op != scim.OpEq || vp.Value.String != "alice@example.com" {
			t.Fatalf("unexpected ValuePathExpr: %+v", vp)
		}
		inner, ok := vp.Filter.(*scim.CompareExpr)
		if !ok || inner.Path.Name != "type" || inner.Op != scim.OpEq || inner.Value.String != "work" {
			t.Fatalf("unexpected inner filter: %#v", vp.Filter)
		}
	})

	t.Run("valuePath with trailing sub-attribute presence operator", func(t *testing.T) {
		expr, err := scim.ParseFilter(`emails[type eq "work"].value pr`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		vp, ok := expr.(*scim.ValuePathExpr)
		if !ok || vp.SubAttr != "value" || vp.Op != scim.OpPr {
			t.Fatalf("unexpected ValuePathExpr: %#v", expr)
		}
	})

	t.Run("$ref inside valFilter and as sub-attribute", func(t *testing.T) {
		expr, err := scim.ParseFilter(`members[$ref eq "https://hub.example.com/scim/v2/Users/u1"]`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		vp, ok := expr.(*scim.ValuePathExpr)
		if !ok || vp.Path.Name != "members" {
			t.Fatalf("unexpected ValuePathExpr: %#v", expr)
		}
		inner, ok := vp.Filter.(*scim.CompareExpr)
		if !ok || inner.Path.Name != "$ref" || inner.Op != scim.OpEq || inner.Value.String != "https://hub.example.com/scim/v2/Users/u1" {
			t.Fatalf("unexpected inner filter: %#v", vp.Filter)
		}

		compound, err := scim.ParseFilter(`members[value eq "u1" and $ref eq "https://hub.example.com/scim/v2/Users/u1"]`)
		if err != nil {
			t.Fatalf("unexpected error for compound $ref valFilter: %v", err)
		}
		if _, ok := compound.(*scim.ValuePathExpr); !ok {
			t.Fatalf("expected *ValuePathExpr, got %T", compound)
		}

		dotted, err := scim.ParseFilter(`members.$ref eq "https://hub.example.com/scim/v2/Users/u1"`)
		if err != nil {
			t.Fatalf("unexpected error for dotted members.$ref: %v", err)
		}
		cmp, ok := dotted.(*scim.CompareExpr)
		if !ok || cmp.Path.Name != "members" || cmp.Path.SubAttr != "$ref" {
			t.Fatalf("unexpected dotted $ref AST: %#v", dotted)
		}
	})
}

func TestParseFilterErrorsAndDoSLimits(t *testing.T) {
	overMaxBytes := `userName eq "` + strings.Repeat("a", scim.MaxFilterBytes) + `"`

	// 9 levels of parentheses exceeds MaxFilterDepth (8).
	tooDeepParens := strings.Repeat("(", scim.MaxFilterDepth+1) + `userName eq "a"` + strings.Repeat(")", scim.MaxFilterDepth+1)
	okDeepParens := strings.Repeat("(", scim.MaxFilterDepth) + `userName eq "a"` + strings.Repeat(")", scim.MaxFilterDepth)

	if _, err := scim.ParseFilter(okDeepParens); err != nil {
		t.Fatalf("expected exact MaxFilterDepth=%d to succeed, got %v", scim.MaxFilterDepth, err)
	}

	// Build an OR chain that exceeds MaxFilterNodes (32).
	// N clauses = N CompareExpr + (N-1) LogicalExpr = 2N-1 nodes.
	// N=17 -> 33 nodes > 32.
	clauses := make([]string, 0, 17)
	for i := 0; i < 17; i++ {
		clauses = append(clauses, fmt.Sprintf(`userName eq "u%d"`, i))
	}
	tooManyNodes := strings.Join(clauses, " or ")

	cases := []struct {
		name  string
		input string
	}{
		{"empty input", ""},
		{"whitespace only", "   \t\n  "},
		{"missing value", `userName eq`},
		{"trailing token after pr", `userName pr "extra"`},
		{"trailing token after valid expr", `userName eq "a" extra`},
		{"unterminated string", `userName eq "alice`},
		{"unsupported escape sequence", `userName eq "alice\x20bob"`},
		{"short unicode escape", `userName eq "alice\u12"`},
		{"unescaped control char in string", "userName eq \"alice\nbob\""},
		{"unquoted string value", `userName eq alice`},
		{"not without parentheses", `not userName eq "alice"`},
		{"unclosed parenthesis", `(userName eq "alice"`},
		{"unopened parenthesis", `userName eq "alice")`},
		{"unclosed valuePath bracket", `emails[type eq "work"`},
		{"nested valuePath brackets", `emails[sub[a eq "1"]]`},
		{"valuePath trailing subAttr without operator", `emails[type eq "work"].value`},
		{"unknown operator", `userName like "alice"`},
		{"malformed number", `age eq 01`},
		{"missing space before string literal", `userName eq"alice"`},
		{"missing space after string literal", `userName eq "alice"and active eq true`},
		{"ADV-06 invalid UTF-8 bytes", "userName eq \"\xff\xfe\""},
		{"ADV-06 lone high surrogate", `displayName eq "\uD83D"`},
		{"ADV-06 high surrogate followed by non-low surrogate", `displayName eq "\uD83D\u0041"`},
		{"ADV-06 lone low surrogate", `displayName eq "\uDE00"`},
		{"ADV-08 whitespace before valuePath bracket", `emails [type eq "work"]`},
		{"top-level $ref outside valFilter", `$ref eq "https://hub.example.com/scim/v2/Users/u1"`},
		{"nested sub-attribute on $ref inside valFilter", `members[$ref.foo eq "x"]`},
		{"unknown $ attribute inside valFilter", `members[$other eq "x"]`},
		{"exceeds MaxFilterBytes", overMaxBytes},
		{"exceeds MaxFilterDepth", tooDeepParens},
		{"exceeds MaxFilterNodes", tooManyNodes},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expr, err := scim.ParseFilter(tc.input)
			if err == nil {
				t.Fatalf("expected invalidFilter error for %q, got AST %#v", tc.input, expr)
			}
			if err.Status != http.StatusBadRequest || err.ScimType != scim.ScimTypeInvalidFilter {
				t.Fatalf("got status=%d scimType=%q, want 400 %q (detail=%q)",
					err.Status, err.ScimType, scim.ScimTypeInvalidFilter, err.Detail)
			}
		})
	}
}

func TestAttrCaseExact(t *testing.T) {
	tests := []struct {
		resourceType string
		attrPath     string
		want         bool
	}{
		{"User", "id", true},
		{"User", "externalId", true},
		{"User", "EXTERNALID", true},
		{"Group", "id", true},
		{"Group", "externalId", true},
		{"Group", "members.value", true},
		{"Group", "MEMBERS.VALUE", true},
		{"User", "userName", false},
		{"User", "emails.value", false},
		{"User", "displayName", false},
		{"User", "name.givenName", false},
		{"User", "name.familyName", false},
		{"User", "name.formatted", false},
		{"User", scim.SchemaCoreUser + ":userName", false},
		{"User", scim.SchemaCoreUser + ":externalId", true},
		{"Group", "displayName", false},
	}

	for _, tc := range tests {
		t.Run(tc.resourceType+"/"+tc.attrPath, func(t *testing.T) {
			if got := scim.AttrCaseExact(tc.resourceType, tc.attrPath); got != tc.want {
				t.Fatalf("AttrCaseExact(%q, %q) = %v, want %v", tc.resourceType, tc.attrPath, got, tc.want)
			}
		})
	}
}
