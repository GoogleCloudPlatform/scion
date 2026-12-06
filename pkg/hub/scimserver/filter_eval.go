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
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
)

func invalidFilterErr(detail string) *scim.ProtocolError {
	return &scim.ProtocolError{
		Status:   http.StatusBadRequest,
		ScimType: scim.ScimTypeInvalidFilter,
		Detail:   detail,
	}
}

// FilterReferencesAttr reports whether expr references the given top-level
// attribute name (case-insensitive, stripping optional core schema URN).
func FilterReferencesAttr(expr scim.FilterExpr, targetAttr string) bool {
	if expr == nil {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(targetAttr))
	switch e := expr.(type) {
	case *scim.LogicalExpr:
		return FilterReferencesAttr(e.Left, target) || FilterReferencesAttr(e.Right, target)
	case *scim.NotExpr:
		return FilterReferencesAttr(e.Expr, target)
	case *scim.CompareExpr:
		return strings.EqualFold(e.Path.Name, target)
	case *scim.ValuePathExpr:
		return strings.EqualFold(e.Path.Name, target)
	default:
		return false
	}
}

// ExtractSimpleUserEqFilter detects single-predicate equality filters that map
// directly to indexed database lookups ("email" or "externalId").
func ExtractSimpleUserEqFilter(expr scim.FilterExpr) (kind string, value string, ok bool) {
	switch e := expr.(type) {
	case *scim.CompareExpr:
		if e.Op != scim.OpEq || e.Value.Kind != scim.ValueString {
			return "", "", false
		}
		if e.Path.URI != "" && !strings.EqualFold(e.Path.URI, scim.SchemaCoreUser) {
			return "", "", false
		}
		attr := canonicalAttrPath(e.Path)
		switch attr {
		case "externalid":
			return "externalId", e.Value.String, true
		case "username", "emails.value":
			return "email", e.Value.String, true
		default:
			return "", "", false
		}
	case *scim.ValuePathExpr:
		if e.Path.URI != "" && !strings.EqualFold(e.Path.URI, scim.SchemaCoreUser) {
			return "", "", false
		}
		if !strings.EqualFold(e.Path.Name, "emails") || !strings.EqualFold(e.SubAttr, "value") {
			return "", "", false
		}
		if e.Op != scim.OpEq || e.Value.Kind != scim.ValueString {
			return "", "", false
		}
		// Match emails[type eq "work"].value eq "..." or emails[primary eq true].value eq "..."
		if cmp, ok := e.Filter.(*scim.CompareExpr); ok && cmp.Op == scim.OpEq && cmp.Path.URI == "" && cmp.Path.SubAttr == "" {
			if strings.EqualFold(cmp.Path.Name, "type") && cmp.Value.Kind == scim.ValueString && strings.EqualFold(cmp.Value.String, "work") {
				return "email", e.Value.String, true
			}
			if strings.EqualFold(cmp.Path.Name, "primary") && cmp.Value.Kind == scim.ValueBool && cmp.Value.Bool {
				return "email", e.Value.String, true
			}
		}
		return "", "", false
	default:
		return "", "", false
	}
}

// ExtractSimpleGroupEqFilter detects single-predicate equality filters on
// externalId for an O(1) indexed lookup.
func ExtractSimpleGroupEqFilter(expr scim.FilterExpr) (kind string, value string, ok bool) {
	cmp, isCmp := expr.(*scim.CompareExpr)
	if !isCmp || cmp.Op != scim.OpEq || cmp.Value.Kind != scim.ValueString {
		return "", "", false
	}
	if cmp.Path.URI != "" && !strings.EqualFold(cmp.Path.URI, scim.SchemaCoreGroup) {
		return "", "", false
	}
	if canonicalAttrPath(cmp.Path) == "externalid" {
		return "externalId", cmp.Value.String, true
	}
	return "", "", false
}

func canonicalAttrPath(p scim.AttrPath) string {
	name := strings.ToLower(strings.TrimSpace(p.Name))
	if p.SubAttr != "" {
		return name + "." + strings.ToLower(strings.TrimSpace(p.SubAttr))
	}
	return name
}

// ValidateUserFilter validates that every attribute path and comparison type in
// expr is valid for a SCIM User resource, even when the result set is empty.
func ValidateUserFilter(expr scim.FilterExpr) *scim.ProtocolError {
	_, perr := EvaluateUserFilter(expr, scim.User{})
	return perr
}

// ValidateGroupFilter validates that every attribute path and comparison type in
// expr is valid for a SCIM Group resource, even when the result set is empty.
func ValidateGroupFilter(expr scim.FilterExpr) *scim.ProtocolError {
	_, perr := EvaluateGroupFilter(expr, scim.Group{})
	return perr
}

// EvaluateUserFilter evaluates an RFC 7644 filter AST against u.
func EvaluateUserFilter(expr scim.FilterExpr, u scim.User) (bool, *scim.ProtocolError) {
	if expr == nil {
		return true, nil
	}
	switch e := expr.(type) {
	case *scim.LogicalExpr:
		left, perr := EvaluateUserFilter(e.Left, u)
		if perr != nil {
			return false, perr
		}
		// Always validate the right subtree so invalid filters fail even on short-circuit.
		right, perr := EvaluateUserFilter(e.Right, u)
		if perr != nil {
			return false, perr
		}
		if e.Op == scim.LogicalAnd {
			return left && right, nil
		}
		return left || right, nil

	case *scim.NotExpr:
		inner, perr := EvaluateUserFilter(e.Expr, u)
		if perr != nil {
			return false, perr
		}
		return !inner, nil

	case *scim.CompareExpr:
		return evalUserCompare(e, u)

	case *scim.ValuePathExpr:
		return evalUserValuePath(e, u)

	default:
		return false, invalidFilterErr("unsupported filter expression")
	}
}

func evalUserCompare(e *scim.CompareExpr, u scim.User) (bool, *scim.ProtocolError) {
	if e.Path.URI != "" && !strings.EqualFold(e.Path.URI, scim.SchemaCoreUser) {
		return false, invalidFilterErr(fmt.Sprintf("unsupported schema URI %q for User filter", e.Path.URI))
	}
	attr := canonicalAttrPath(e.Path)
	caseExact := scim.AttrCaseExact("user", attr)

	switch attr {
	case "id":
		return compareString(u.ID, e.Op, e.Value, caseExact)
	case "externalid":
		return compareString(u.ExternalID, e.Op, e.Value, caseExact)
	case "username":
		return compareString(u.UserName, e.Op, e.Value, caseExact)
	case "displayname":
		return compareString(u.DisplayName, e.Op, e.Value, caseExact)
	case "title":
		return compareString(u.Title, e.Op, e.Value, caseExact)
	case "name.formatted":
		val := u.DisplayName
		if u.Name != nil && u.Name.Formatted != "" {
			val = u.Name.Formatted
		}
		return compareString(val, e.Op, e.Value, caseExact)
	case "name.givenname":
		var val string
		if u.Name != nil {
			val = u.Name.GivenName
		}
		return compareString(val, e.Op, e.Value, caseExact)
	case "name.familyname":
		var val string
		if u.Name != nil {
			val = u.Name.FamilyName
		}
		return compareString(val, e.Op, e.Value, caseExact)
	case "active":
		return compareBool(u.Active, e.Op, e.Value)
	case "emails":
		if e.Op == scim.OpPr {
			return len(u.Emails) > 0, nil
		}
		return compareMultiEmail(u.Emails, "value", e.Op, e.Value)
	case "emails.value":
		return compareMultiEmail(u.Emails, "value", e.Op, e.Value)
	case "emails.type":
		return compareMultiEmail(u.Emails, "type", e.Op, e.Value)
	case "emails.display":
		return compareMultiEmail(u.Emails, "display", e.Op, e.Value)
	case "emails.primary":
		return compareMultiEmailBool(u.Emails, e.Op, e.Value)
	case "groups":
		if e.Op == scim.OpPr {
			return len(u.Groups) > 0, nil
		}
		return compareMultiMember("user", "groups", u.Groups, "value", e.Op, e.Value)
	case "groups.value":
		return compareMultiMember("user", "groups", u.Groups, "value", e.Op, e.Value)
	case "groups.display":
		return compareMultiMember("user", "groups", u.Groups, "display", e.Op, e.Value)
	case "groups.type":
		return compareMultiMember("user", "groups", u.Groups, "type", e.Op, e.Value)
	case "groups.$ref":
		return compareMultiMember("user", "groups", u.Groups, "$ref", e.Op, e.Value)
	case "meta.resourcetype":
		var val string
		if u.Meta != nil {
			val = u.Meta.ResourceType
		}
		return compareString(val, e.Op, e.Value, false)
	case "meta.created":
		var val string
		if u.Meta != nil {
			val = u.Meta.Created
		}
		return compareTimestamp(val, e.Op, e.Value)
	case "meta.lastmodified":
		var val string
		if u.Meta != nil {
			val = u.Meta.LastModified
		}
		return compareTimestamp(val, e.Op, e.Value)
	case "meta.location":
		var val string
		if u.Meta != nil {
			val = u.Meta.Location
		}
		return compareString(val, e.Op, e.Value, true)
	default:
		return false, invalidFilterErr(fmt.Sprintf("unsupported User filter attribute %q", e.Path.String()))
	}
}

func evalUserValuePath(e *scim.ValuePathExpr, u scim.User) (bool, *scim.ProtocolError) {
	if e.Path.URI != "" && !strings.EqualFold(e.Path.URI, scim.SchemaCoreUser) {
		return false, invalidFilterErr(fmt.Sprintf("unsupported schema URI %q for User filter", e.Path.URI))
	}
	switch strings.ToLower(strings.TrimSpace(e.Path.Name)) {
	case "emails":
		// Always validate inner filter & tail even when u.Emails is empty.
		if _, perr := evalEmailSubFilter(e.Filter, scim.Email{}); perr != nil {
			return false, perr
		}
		if e.SubAttr != "" {
			if _, perr := evalEmailFieldCompare(scim.Email{}, e.SubAttr, e.Op, e.Value); perr != nil {
				return false, perr
			}
		}
		for _, em := range u.Emails {
			matched, perr := evalEmailSubFilter(e.Filter, em)
			if perr != nil {
				return false, perr
			}
			if !matched {
				continue
			}
			if e.SubAttr == "" {
				return true, nil
			}
			tailOK, perr := evalEmailFieldCompare(em, e.SubAttr, e.Op, e.Value)
			if perr != nil {
				return false, perr
			}
			if tailOK {
				return true, nil
			}
		}
		return false, nil

	case "groups":
		if _, perr := evalMemberSubFilter("user", "groups", e.Filter, scim.Member{}); perr != nil {
			return false, perr
		}
		if e.SubAttr != "" {
			if _, perr := evalMemberFieldCompare("user", "groups", scim.Member{}, e.SubAttr, e.Op, e.Value); perr != nil {
				return false, perr
			}
		}
		for _, gm := range u.Groups {
			matched, perr := evalMemberSubFilter("user", "groups", e.Filter, gm)
			if perr != nil {
				return false, perr
			}
			if !matched {
				continue
			}
			if e.SubAttr == "" {
				return true, nil
			}
			tailOK, perr := evalMemberFieldCompare("user", "groups", gm, e.SubAttr, e.Op, e.Value)
			if perr != nil {
				return false, perr
			}
			if tailOK {
				return true, nil
			}
		}
		return false, nil

	default:
		return false, invalidFilterErr(fmt.Sprintf("attribute %q does not support valuePath filtering on User", e.Path.String()))
	}
}

func evalEmailSubFilter(expr scim.FilterExpr, em scim.Email) (bool, *scim.ProtocolError) {
	switch e := expr.(type) {
	case *scim.LogicalExpr:
		left, perr := evalEmailSubFilter(e.Left, em)
		if perr != nil {
			return false, perr
		}
		right, perr := evalEmailSubFilter(e.Right, em)
		if perr != nil {
			return false, perr
		}
		if e.Op == scim.LogicalAnd {
			return left && right, nil
		}
		return left || right, nil
	case *scim.NotExpr:
		inner, perr := evalEmailSubFilter(e.Expr, em)
		if perr != nil {
			return false, perr
		}
		return !inner, nil
	case *scim.CompareExpr:
		if e.Path.URI != "" || e.Path.SubAttr != "" {
			return false, invalidFilterErr(fmt.Sprintf("unsupported emails sub-attribute %q", e.Path.String()))
		}
		return evalEmailFieldCompare(em, e.Path.Name, e.Op, e.Value)
	default:
		return false, invalidFilterErr("unsupported emails value filter expression")
	}
}

func evalEmailFieldCompare(em scim.Email, field string, op scim.CompareOp, val scim.FilterValue) (bool, *scim.ProtocolError) {
	switch strings.ToLower(strings.TrimSpace(field)) {
	case "value":
		return compareString(em.Value, op, val, false)
	case "type":
		return compareString(em.Type, op, val, false)
	case "display":
		return compareString(em.Display, op, val, false)
	case "primary":
		p := em.Primary
		return compareBool(&p, op, val)
	default:
		return false, invalidFilterErr(fmt.Sprintf("unsupported emails sub-attribute %q", field))
	}
}

// EvaluateGroupFilter evaluates an RFC 7644 filter AST against g.
func EvaluateGroupFilter(expr scim.FilterExpr, g scim.Group) (bool, *scim.ProtocolError) {
	if expr == nil {
		return true, nil
	}
	switch e := expr.(type) {
	case *scim.LogicalExpr:
		left, perr := EvaluateGroupFilter(e.Left, g)
		if perr != nil {
			return false, perr
		}
		right, perr := EvaluateGroupFilter(e.Right, g)
		if perr != nil {
			return false, perr
		}
		if e.Op == scim.LogicalAnd {
			return left && right, nil
		}
		return left || right, nil

	case *scim.NotExpr:
		inner, perr := EvaluateGroupFilter(e.Expr, g)
		if perr != nil {
			return false, perr
		}
		return !inner, nil

	case *scim.CompareExpr:
		return evalGroupCompare(e, g)

	case *scim.ValuePathExpr:
		return evalGroupValuePath(e, g)

	default:
		return false, invalidFilterErr("unsupported filter expression")
	}
}

func evalGroupCompare(e *scim.CompareExpr, g scim.Group) (bool, *scim.ProtocolError) {
	if e.Path.URI != "" && !strings.EqualFold(e.Path.URI, scim.SchemaCoreGroup) {
		return false, invalidFilterErr(fmt.Sprintf("unsupported schema URI %q for Group filter", e.Path.URI))
	}
	attr := canonicalAttrPath(e.Path)
	caseExact := scim.AttrCaseExact("group", attr)

	switch attr {
	case "id":
		return compareString(g.ID, e.Op, e.Value, caseExact)
	case "externalid":
		return compareString(g.ExternalID, e.Op, e.Value, caseExact)
	case "displayname":
		return compareString(g.DisplayName, e.Op, e.Value, caseExact)
	case "members":
		if e.Op == scim.OpPr {
			return len(g.Members) > 0, nil
		}
		return compareMultiMember("group", "members", g.Members, "value", e.Op, e.Value)
	case "members.value":
		return compareMultiMember("group", "members", g.Members, "value", e.Op, e.Value)
	case "members.display":
		return compareMultiMember("group", "members", g.Members, "display", e.Op, e.Value)
	case "members.type":
		return compareMultiMember("group", "members", g.Members, "type", e.Op, e.Value)
	case "members.$ref":
		return compareMultiMember("group", "members", g.Members, "$ref", e.Op, e.Value)
	case "meta.resourcetype":
		var val string
		if g.Meta != nil {
			val = g.Meta.ResourceType
		}
		return compareString(val, e.Op, e.Value, false)
	case "meta.created":
		var val string
		if g.Meta != nil {
			val = g.Meta.Created
		}
		return compareTimestamp(val, e.Op, e.Value)
	case "meta.lastmodified":
		var val string
		if g.Meta != nil {
			val = g.Meta.LastModified
		}
		return compareTimestamp(val, e.Op, e.Value)
	case "meta.location":
		var val string
		if g.Meta != nil {
			val = g.Meta.Location
		}
		return compareString(val, e.Op, e.Value, true)
	default:
		return false, invalidFilterErr(fmt.Sprintf("unsupported Group filter attribute %q", e.Path.String()))
	}
}

func evalGroupValuePath(e *scim.ValuePathExpr, g scim.Group) (bool, *scim.ProtocolError) {
	if e.Path.URI != "" && !strings.EqualFold(e.Path.URI, scim.SchemaCoreGroup) {
		return false, invalidFilterErr(fmt.Sprintf("unsupported schema URI %q for Group filter", e.Path.URI))
	}
	if !strings.EqualFold(strings.TrimSpace(e.Path.Name), "members") {
		return false, invalidFilterErr(fmt.Sprintf("attribute %q does not support valuePath filtering on Group", e.Path.String()))
	}
	if _, perr := evalMemberSubFilter("group", "members", e.Filter, scim.Member{}); perr != nil {
		return false, perr
	}
	if e.SubAttr != "" {
		if _, perr := evalMemberFieldCompare("group", "members", scim.Member{}, e.SubAttr, e.Op, e.Value); perr != nil {
			return false, perr
		}
	}
	for _, m := range g.Members {
		matched, perr := evalMemberSubFilter("group", "members", e.Filter, m)
		if perr != nil {
			return false, perr
		}
		if !matched {
			continue
		}
		if e.SubAttr == "" {
			return true, nil
		}
		tailOK, perr := evalMemberFieldCompare("group", "members", m, e.SubAttr, e.Op, e.Value)
		if perr != nil {
			return false, perr
		}
		if tailOK {
			return true, nil
		}
	}
	return false, nil
}

func evalMemberSubFilter(resourceType, parent string, expr scim.FilterExpr, m scim.Member) (bool, *scim.ProtocolError) {
	switch e := expr.(type) {
	case *scim.LogicalExpr:
		left, perr := evalMemberSubFilter(resourceType, parent, e.Left, m)
		if perr != nil {
			return false, perr
		}
		right, perr := evalMemberSubFilter(resourceType, parent, e.Right, m)
		if perr != nil {
			return false, perr
		}
		if e.Op == scim.LogicalAnd {
			return left && right, nil
		}
		return left || right, nil
	case *scim.NotExpr:
		inner, perr := evalMemberSubFilter(resourceType, parent, e.Expr, m)
		if perr != nil {
			return false, perr
		}
		return !inner, nil
	case *scim.CompareExpr:
		if e.Path.URI != "" || e.Path.SubAttr != "" {
			return false, invalidFilterErr(fmt.Sprintf("unsupported %s sub-attribute %q", parent, e.Path.String()))
		}
		return evalMemberFieldCompare(resourceType, parent, m, e.Path.Name, e.Op, e.Value)
	default:
		return false, invalidFilterErr(fmt.Sprintf("unsupported %s value filter expression", parent))
	}
}

func evalMemberFieldCompare(resourceType, parent string, m scim.Member, field string, op scim.CompareOp, val scim.FilterValue) (bool, *scim.ProtocolError) {
	sub := strings.ToLower(strings.TrimSpace(field))
	caseExact := scim.AttrCaseExact(resourceType, parent+"."+sub)
	switch sub {
	case "value":
		return compareString(m.Value, op, val, caseExact)
	case "display":
		return compareString(m.Display, op, val, caseExact)
	case "type":
		return compareString(m.Type, op, val, caseExact)
	case "$ref":
		return compareString(m.Ref, op, val, caseExact)
	default:
		return false, invalidFilterErr(fmt.Sprintf("unsupported %s sub-attribute %q", parent, field))
	}
}

func compareMultiEmail(emails []scim.Email, field string, op scim.CompareOp, val scim.FilterValue) (bool, *scim.ProtocolError) {
	if _, perr := evalEmailFieldCompare(scim.Email{}, field, op, val); perr != nil {
		return false, perr
	}
	if op == scim.OpNe {
		for _, em := range emails {
			eq, perr := evalEmailFieldCompare(em, field, scim.OpEq, val)
			if perr != nil {
				return false, perr
			}
			if eq {
				return false, nil
			}
		}
		return true, nil
	}
	for _, em := range emails {
		ok, perr := evalEmailFieldCompare(em, field, op, val)
		if perr != nil {
			return false, perr
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func compareMultiEmailBool(emails []scim.Email, op scim.CompareOp, val scim.FilterValue) (bool, *scim.ProtocolError) {
	f := false
	if _, perr := compareBool(&f, op, val); perr != nil {
		return false, perr
	}
	if op == scim.OpNe {
		for _, em := range emails {
			p := em.Primary
			eq, perr := compareBool(&p, scim.OpEq, val)
			if perr != nil {
				return false, perr
			}
			if eq {
				return false, nil
			}
		}
		return true, nil
	}
	for _, em := range emails {
		p := em.Primary
		ok, perr := compareBool(&p, op, val)
		if perr != nil {
			return false, perr
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func compareMultiMember(resourceType, parent string, members []scim.Member, field string, op scim.CompareOp, val scim.FilterValue) (bool, *scim.ProtocolError) {
	if _, perr := evalMemberFieldCompare(resourceType, parent, scim.Member{}, field, op, val); perr != nil {
		return false, perr
	}
	if op == scim.OpNe {
		for _, m := range members {
			eq, perr := evalMemberFieldCompare(resourceType, parent, m, field, scim.OpEq, val)
			if perr != nil {
				return false, perr
			}
			if eq {
				return false, nil
			}
		}
		return true, nil
	}
	for _, m := range members {
		ok, perr := evalMemberFieldCompare(resourceType, parent, m, field, op, val)
		if perr != nil {
			return false, perr
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func compareString(actual string, op scim.CompareOp, val scim.FilterValue, caseExact bool) (bool, *scim.ProtocolError) {
	if op == scim.OpPr {
		return actual != "", nil
	}
	if val.Kind == scim.ValueNull {
		switch op {
		case scim.OpEq:
			return actual == "", nil
		case scim.OpNe:
			return actual != "", nil
		default:
			return false, invalidFilterErr(fmt.Sprintf("operator %q does not support null value", op))
		}
	}
	if val.Kind != scim.ValueString {
		return false, invalidFilterErr(fmt.Sprintf("string attribute requires string value for operator %q", op))
	}
	a, b := actual, val.String
	if !caseExact {
		a = strings.ToLower(a)
		b = strings.ToLower(b)
	}
	switch op {
	case scim.OpEq:
		return a == b, nil
	case scim.OpNe:
		return a != b, nil
	case scim.OpCo:
		return actual != "" && strings.Contains(a, b), nil
	case scim.OpSw:
		return actual != "" && strings.HasPrefix(a, b), nil
	case scim.OpEw:
		return actual != "" && strings.HasSuffix(a, b), nil
	case scim.OpGt:
		return actual != "" && a > b, nil
	case scim.OpGe:
		return actual != "" && a >= b, nil
	case scim.OpLt:
		return actual != "" && a < b, nil
	case scim.OpLe:
		return actual != "" && a <= b, nil
	default:
		return false, invalidFilterErr(fmt.Sprintf("unsupported comparison operator %q", op))
	}
}

func compareBool(actual *bool, op scim.CompareOp, val scim.FilterValue) (bool, *scim.ProtocolError) {
	if op == scim.OpPr {
		return actual != nil, nil
	}
	if val.Kind != scim.ValueBool {
		return false, invalidFilterErr("boolean attribute requires boolean filter literal")
	}
	switch op {
	case scim.OpEq:
		return actual != nil && *actual == val.Bool, nil
	case scim.OpNe:
		return actual == nil || *actual != val.Bool, nil
	default:
		return false, invalidFilterErr(fmt.Sprintf("operator %q is not supported for boolean attributes", op))
	}
}

func compareTimestamp(actual string, op scim.CompareOp, val scim.FilterValue) (bool, *scim.ProtocolError) {
	if op == scim.OpPr {
		return actual != "", nil
	}
	if val.Kind != scim.ValueString {
		return false, invalidFilterErr("timestamp attribute requires RFC3339 string literal")
	}
	target, err := time.Parse(time.RFC3339, val.String)
	if err != nil {
		return false, invalidFilterErr("timestamp filter value must be RFC3339 formatted")
	}
	if actual == "" {
		return op == scim.OpNe, nil
	}
	cur, err := time.Parse(time.RFC3339, actual)
	if err != nil {
		return false, nil
	}
	switch op {
	case scim.OpEq:
		return cur.Equal(target), nil
	case scim.OpNe:
		return !cur.Equal(target), nil
	case scim.OpGt:
		return cur.After(target), nil
	case scim.OpGe:
		return cur.After(target) || cur.Equal(target), nil
	case scim.OpLt:
		return cur.Before(target), nil
	case scim.OpLe:
		return cur.Before(target) || cur.Equal(target), nil
	default:
		return false, invalidFilterErr(fmt.Sprintf("operator %q is not supported for timestamp attributes", op))
	}
}
