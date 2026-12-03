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

package scim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
)

// MaxPatchOps caps the number of operations accepted in a single SCIM PATCH
// request to protect Hub handlers against oversized mutation batches.
const MaxPatchOps = 500

// PatchRequest represents an RFC 7644 §3.5.2 SCIM PATCH payload.
type PatchRequest struct {
	Schemas    []string         `json:"schemas"`
	Operations []PatchOperation `json:"Operations"`
}

// PatchOperation represents a single operation inside a SCIM PATCH request.
type PatchOperation struct {
	Op    string          `json:"op"`
	Path  string          `json:"path,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

// UserPatch is the normalized, IdP-agnostic result of applying all operations
// in a User SCIM PATCH request.
type UserPatch struct {
	Active            *bool
	UserName          *string
	ExternalID        *string
	ClearExternalID   bool
	DisplayName       *string
	ClearDisplayName  bool
	Title             *string
	ClearTitle        bool
	NameFormatted     *string
	NameGivenName     *string
	NameFamilyName    *string
	ClearName         bool
	Email             *string
	WorkEmail         *string
	PrimaryEmail      *string
	ClearWorkEmail    bool
	ClearPrimaryEmail bool
	Emails            []Email
	EmailsReplaced    bool
	ClearEmails       bool
}

// GroupMemberOpKind identifies an ordered Group membership mutation in a PATCH.
type GroupMemberOpKind string

const (
	MemberOpAdd     GroupMemberOpKind = "add"
	MemberOpRemove  GroupMemberOpKind = "remove"
	MemberOpReplace GroupMemberOpKind = "replace"
	MemberOpClear   GroupMemberOpKind = "clear"
)

// GroupMemberOp represents one ordered membership operation within a Group PATCH.
type GroupMemberOp struct {
	Kind      GroupMemberOpKind
	MemberIDs []string
}

// GroupPatch is the normalized, IdP-agnostic result of a Group SCIM PATCH
// request. MemberOps preserves the exact RFC 7644 §3.5.2 sequential order of
// membership operations.
type GroupPatch struct {
	DisplayName     *string
	ExternalID      *string
	ClearExternalID bool
	MemberOps       []GroupMemberOp
	ClearMembers    bool
	ReplaceMembers  []string
}

// memberSet maintains an ordered, deduplicated set of member IDs in linear
// time using lazy removal indexed by the latest active position in order.
type memberSet struct {
	order   []string
	present map[string]int
}

func (m *memberSet) reset(ids []string) {
	if len(ids) == 0 {
		m.order = nil
		m.present = nil
		return
	}
	m.order = make([]string, 0, len(ids))
	m.present = make(map[string]int, len(ids))
	for _, id := range ids {
		if _, ok := m.present[id]; !ok {
			m.present[id] = len(m.order)
			m.order = append(m.order, id)
		}
	}
}

func (m *memberSet) add(ids []string) {
	if len(ids) == 0 {
		return
	}
	if m.present == nil {
		m.present = make(map[string]int, len(ids))
	}
	for _, id := range ids {
		if _, ok := m.present[id]; !ok {
			m.present[id] = len(m.order)
			m.order = append(m.order, id)
		}
	}
}

func (m *memberSet) remove(ids []string) {
	if len(m.present) == 0 || len(ids) == 0 {
		return
	}
	for _, id := range ids {
		delete(m.present, id)
	}
}

func (m *memberSet) slice() []string {
	out := make([]string, 0, len(m.present))
	for i, id := range m.order {
		if idx, ok := m.present[id]; ok && idx == i {
			out = append(out, id)
		}
	}
	return out
}

// ApplyMembers replays MemberOps in exact RFC 7644 §3.5.2 order against current
// member IDs, returning a deduplicated slice preserving insertion order.
func (p GroupPatch) ApplyMembers(current []string) []string {
	var set memberSet
	set.reset(current)
	for _, op := range p.MemberOps {
		switch op.Kind {
		case MemberOpClear:
			set.reset(nil)
		case MemberOpReplace:
			set.reset(op.MemberIDs)
		case MemberOpRemove:
			set.remove(op.MemberIDs)
		case MemberOpAdd:
			set.add(op.MemberIDs)
		}
	}
	return set.slice()
}

// ParseBoolFlexible parses either a JSON boolean (true/false) or a Microsoft
// Entra ID stringified boolean ("True", "False", "true", "false").
func ParseBoolFlexible(raw json.RawMessage) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false, fmt.Errorf("empty or null boolean value")
	}
	var b bool
	if err := json.Unmarshal(trimmed, &b); err == nil {
		return b, nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		default:
			return false, fmt.Errorf("invalid boolean string %q", s)
		}
	}
	return false, fmt.Errorf("expected boolean or stringified boolean")
}

func consumePatchOp(opCount *int) *ProtocolError {
	*opCount++
	if *opCount > MaxPatchOps {
		return invalidValuef("effective PATCH operations exceed maximum of %d", MaxPatchOps)
	}
	return nil
}

// NormalizeUserPatch validates and normalizes a User SCIM PATCH request.
func NormalizeUserPatch(req PatchRequest) (UserPatch, *ProtocolError) {
	if perr := validatePatchEnvelope(req); perr != nil {
		return UserPatch{}, perr
	}
	var patch UserPatch
	opCount := 0
	for i, rawOp := range req.Operations {
		op, perr := normalizePatchOpName(rawOp.Op, i)
		if perr != nil {
			return UserPatch{}, perr
		}
		pathStr := strings.TrimSpace(rawOp.Path)
		if pathStr == "" {
			if op == "remove" {
				return UserPatch{}, &ProtocolError{
					Status:   http.StatusBadRequest,
					ScimType: ScimTypeNoTarget,
					Detail:   "remove operation requires a target path",
				}
			}
			obj, perr := decodeJSONObject(rawOp.Value, false, "pathless PATCH operation")
			if perr != nil {
				return UserPatch{}, perr
			}
			if perr := applyUserPathlessObject(&patch, op, obj, true, &opCount); perr != nil {
				return UserPatch{}, perr
			}
			continue
		}
		if strings.EqualFold(pathStr, SchemaCoreUser) {
			if op == "remove" {
				return UserPatch{}, mutabilityErrorf("core schema %q cannot be removed", pathStr)
			}
			obj, perr := decodeJSONObject(rawOp.Value, false, pathStr)
			if perr != nil {
				return UserPatch{}, perr
			}
			if perr := applyUserPathlessObject(&patch, op, obj, false, &opCount); perr != nil {
				return UserPatch{}, perr
			}
			continue
		}
		if isBareExtensionSchemaURI(pathStr) {
			if op == "remove" {
				if perr := consumePatchOp(&opCount); perr != nil {
					return UserPatch{}, perr
				}
				continue
			}
			if perr := validateExtensionObject(pathStr, rawOp.Value, &opCount); perr != nil {
				return UserPatch{}, perr
			}
			continue
		}
		if perr := consumePatchOp(&opCount); perr != nil {
			return UserPatch{}, perr
		}
		if perr := applyUserPatchTarget(&patch, op, pathStr, rawOp.Value); perr != nil {
			return UserPatch{}, perr
		}
	}
	return patch, nil
}

func applyUserPathlessObject(patch *UserPatch, op string, obj map[string]json.RawMessage, allowSchemaWrapper bool, opCount *int) *ProtocolError {
	if *opCount+len(obj) > MaxPatchOps {
		return invalidValuef("effective PATCH operations exceed maximum of %d", MaxPatchOps)
	}
	for _, k := range sortedMapKeys(obj) {
		key := strings.TrimSpace(k)
		val := obj[k]
		if allowSchemaWrapper && strings.EqualFold(key, SchemaCoreUser) {
			inner, perr := decodeJSONObject(val, false, key)
			if perr != nil {
				return perr
			}
			if perr := applyUserPathlessObject(patch, op, inner, false, opCount); perr != nil {
				return perr
			}
			continue
		}
		if allowSchemaWrapper && isBareExtensionSchemaURI(key) {
			if perr := validateExtensionObject(key, val, opCount); perr != nil {
				return perr
			}
			continue
		}
		if perr := consumePatchOp(opCount); perr != nil {
			return perr
		}
		if perr := applyUserPatchTarget(patch, op, key, val); perr != nil {
			return perr
		}
	}
	return nil
}

// NormalizeGroupPatch validates and normalizes a Group SCIM PATCH request.
func NormalizeGroupPatch(req PatchRequest) (GroupPatch, *ProtocolError) {
	if perr := validatePatchEnvelope(req); perr != nil {
		return GroupPatch{}, perr
	}
	var patch GroupPatch
	opCount := 0
	for i, rawOp := range req.Operations {
		op, perr := normalizePatchOpName(rawOp.Op, i)
		if perr != nil {
			return GroupPatch{}, perr
		}
		pathStr := strings.TrimSpace(rawOp.Path)
		if pathStr == "" {
			if op == "remove" {
				return GroupPatch{}, &ProtocolError{
					Status:   http.StatusBadRequest,
					ScimType: ScimTypeNoTarget,
					Detail:   "remove operation requires a target path",
				}
			}
			obj, perr := decodeJSONObject(rawOp.Value, false, "pathless PATCH operation")
			if perr != nil {
				return GroupPatch{}, perr
			}
			if perr := applyGroupPathlessObject(&patch, op, obj, true, &opCount); perr != nil {
				return GroupPatch{}, perr
			}
			continue
		}
		if strings.EqualFold(pathStr, SchemaCoreGroup) {
			if op == "remove" {
				return GroupPatch{}, mutabilityErrorf("core schema %q cannot be removed", pathStr)
			}
			obj, perr := decodeJSONObject(rawOp.Value, false, pathStr)
			if perr != nil {
				return GroupPatch{}, perr
			}
			if perr := applyGroupPathlessObject(&patch, op, obj, false, &opCount); perr != nil {
				return GroupPatch{}, perr
			}
			continue
		}
		if isBareExtensionSchemaURI(pathStr) {
			if op == "remove" {
				if perr := consumePatchOp(&opCount); perr != nil {
					return GroupPatch{}, perr
				}
				continue
			}
			if perr := validateExtensionObject(pathStr, rawOp.Value, &opCount); perr != nil {
				return GroupPatch{}, perr
			}
			continue
		}
		if perr := consumePatchOp(&opCount); perr != nil {
			return GroupPatch{}, perr
		}
		if perr := applyGroupPatchTarget(&patch, op, pathStr, rawOp.Value); perr != nil {
			return GroupPatch{}, perr
		}
	}
	syncGroupMemberSummary(&patch)
	return patch, nil
}

func applyGroupPathlessObject(patch *GroupPatch, op string, obj map[string]json.RawMessage, allowSchemaWrapper bool, opCount *int) *ProtocolError {
	if *opCount+len(obj) > MaxPatchOps {
		return invalidValuef("effective PATCH operations exceed maximum of %d", MaxPatchOps)
	}
	for _, k := range sortedMapKeys(obj) {
		key := strings.TrimSpace(k)
		val := obj[k]
		if allowSchemaWrapper && strings.EqualFold(key, SchemaCoreGroup) {
			inner, perr := decodeJSONObject(val, false, key)
			if perr != nil {
				return perr
			}
			if perr := applyGroupPathlessObject(patch, op, inner, false, opCount); perr != nil {
				return perr
			}
			continue
		}
		if allowSchemaWrapper && isBareExtensionSchemaURI(key) {
			if perr := validateExtensionObject(key, val, opCount); perr != nil {
				return perr
			}
			continue
		}
		if perr := consumePatchOp(opCount); perr != nil {
			return perr
		}
		if perr := applyGroupPatchTarget(patch, op, key, val); perr != nil {
			return perr
		}
	}
	return nil
}

func isExtensionSchemaURI(uri string) bool {
	if !isValidSchemaURI(uri) {
		return false
	}
	lower := strings.ToLower(uri)
	if strings.HasPrefix(lower, "urn:ietf:params:scim:schemas:core:") ||
		strings.HasPrefix(lower, "urn:ietf:params:scim:api:messages:") {
		return false
	}
	return strings.HasPrefix(lower, "urn:ietf:params:scim:schemas:extension:") ||
		strings.Contains(lower, ":schemas:extension:")
}

// isBareExtensionSchemaURI reports whether uri targets an extension schema
// object itself (e.g. "urn:ietf:params:scim:schemas:extension:enterprise:2.0:User"
// or "urn:ietf:params:scim:schemas:extension:custom:1.0") rather than an
// attribute path beneath an extension schema URN.
func isBareExtensionSchemaURI(uri string) bool {
	if !isExtensionSchemaURI(uri) {
		return false
	}
	lower := strings.ToLower(uri)
	const marker = ":schemas:extension:"
	idx := strings.Index(lower, marker)
	if idx < 0 {
		return false
	}
	tail := uri[idx+len(marker):]
	if tail == "" {
		return false
	}
	parts := strings.Split(tail, ":")
	if len(parts) == 1 {
		return true
	}
	last := parts[len(parts)-1]
	if isSchemaVersionSegment(last) {
		for _, prev := range parts[:len(parts)-1] {
			if isSchemaVersionSegment(prev) {
				return false
			}
		}
		return true
	}
	prev := parts[len(parts)-2]
	if (strings.EqualFold(last, "User") || strings.EqualFold(last, "Group")) && isSchemaVersionSegment(prev) {
		return true
	}
	return false
}

func isSchemaVersionSegment(seg string) bool {
	if seg == "" {
		return false
	}
	s := seg
	if (s[0] == 'v' || s[0] == 'V') && len(s) > 1 {
		s = s[1:]
	}
	if !isASCIIDigit(s[0]) || !isASCIIDigit(s[len(s)-1]) {
		return false
	}
	prevDot := false
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if prevDot {
				return false
			}
			prevDot = true
			continue
		}
		if !isASCIIDigit(c) {
			return false
		}
		prevDot = false
	}
	return true
}

func validateExtensionObject(schemaURI string, raw json.RawMessage, opCount *int) *ProtocolError {
	extObj, perr := decodeJSONObject(raw, true, schemaURI)
	if perr != nil {
		return perr
	}
	if len(extObj) == 0 {
		return consumePatchOp(opCount)
	}
	if *opCount+len(extObj) > MaxPatchOps {
		return invalidValuef("effective PATCH operations exceed maximum of %d", MaxPatchOps)
	}
	for _, k := range sortedMapKeys(extObj) {
		if perr := consumePatchOp(opCount); perr != nil {
			return perr
		}
		if _, err := parseAttrPath(strings.TrimSpace(k)); err != nil {
			return invalidPathf("invalid extension attribute %q under %q", k, schemaURI)
		}
		if !json.Valid(extObj[k]) {
			return invalidValuef("invalid JSON value for extension attribute %q", k)
		}
	}
	return nil
}

func validatePatchEnvelope(req PatchRequest) *ProtocolError {
	if !slices.Contains(req.Schemas, SchemaPatchOp) {
		return &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidValue,
			Detail:   fmt.Sprintf("schemas must include %q", SchemaPatchOp),
		}
	}
	if len(req.Operations) == 0 {
		return &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidValue,
			Detail:   "Operations must contain at least one operation",
		}
	}
	if len(req.Operations) > MaxPatchOps {
		return &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidValue,
			Detail:   fmt.Sprintf("Operations count %d exceeds maximum of %d", len(req.Operations), MaxPatchOps),
		}
	}
	return nil
}

func normalizePatchOpName(raw string, idx int) (string, *ProtocolError) {
	op := strings.ToLower(strings.TrimSpace(raw))
	switch op {
	case "add", "replace", "remove":
		return op, nil
	default:
		return "", &ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: ScimTypeInvalidValue,
			Detail:   fmt.Sprintf("Operations[%d]: unsupported op %q", idx, raw),
		}
	}
}

type parsedPatchPath struct {
	Attr        string // lowercase attribute name
	SubAttr     string // lowercase sub-attribute name (optional)
	Filter      FilterExpr
	HasFilt     bool
	IsExtension bool
}

func parsePatchPath(raw, expectedSchema string) (parsedPatchPath, *ProtocolError) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedPatchPath{}, invalidPath("patch path must not be empty")
	}

	isExtension := false
	// Strip optional schema URN prefix occurring before any '['.
	prefixSearch := s
	if bracketIdx := strings.IndexByte(s, '['); bracketIdx >= 0 {
		prefixSearch = s[:bracketIdx]
	}
	if colonIdx := strings.LastIndexByte(prefixSearch, ':'); colonIdx >= 0 {
		uri := s[:colonIdx]
		switch {
		case strings.EqualFold(uri, expectedSchema):
			s = s[colonIdx+1:]
		case isExtensionSchemaURI(uri):
			isExtension = true
			s = s[colonIdx+1:]
		default:
			return parsedPatchPath{}, invalidPathf("unsupported schema URI %q in patch path", uri)
		}
	}

	if openIdx := strings.IndexByte(s, '['); openIdx >= 0 {
		attr := s[:openIdx]
		if !isValidAttrName(attr) {
			return parsedPatchPath{}, invalidPathf("invalid attribute name in path %q", raw)
		}
		closeIdx, ok := findMatchingBracket(s, openIdx)
		if !ok {
			return parsedPatchPath{}, invalidPathf("unterminated value filter in path %q", raw)
		}
		inner := s[openIdx+1 : closeIdx]
		filterExpr, perr := parseValueFilter(inner)
		if perr != nil {
			return parsedPatchPath{}, invalidPathf("invalid value filter in path %q: %s", raw, perr.Detail)
		}
		after := s[closeIdx+1:]
		var subAttr string
		if after != "" {
			if !strings.HasPrefix(after, ".") {
				return parsedPatchPath{}, invalidPathf("unexpected trailing segment %q in path %q", after, raw)
			}
			subAttr = after[1:]
			if !isValidSubAttrName(subAttr) {
				return parsedPatchPath{}, invalidPathf("invalid sub-attribute %q in path %q", subAttr, raw)
			}
		}
		return parsedPatchPath{
			Attr:        strings.ToLower(attr),
			SubAttr:     strings.ToLower(subAttr),
			Filter:      filterExpr,
			HasFilt:     true,
			IsExtension: isExtension,
		}, nil
	}

	if strings.ContainsAny(s, "[]") {
		return parsedPatchPath{}, invalidPathf("unexpected bracket in path %q", raw)
	}
	ap, perr := parseAttrPath(s)
	if perr != nil {
		return parsedPatchPath{}, invalidPathf("invalid patch path %q", raw)
	}
	return parsedPatchPath{
		Attr:        strings.ToLower(ap.Name),
		SubAttr:     strings.ToLower(ap.SubAttr),
		IsExtension: isExtension,
	}, nil
}

// findMatchingBracket locates the closing ']' for the '[' at openIdx while
// ignoring brackets inside double-quoted JSON strings.
func findMatchingBracket(s string, openIdx int) (int, bool) {
	inString := false
	escaped := false
	depth := 0
	for i := openIdx; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return -1, false
}

func applyUserPatchTarget(patch *UserPatch, op, rawPath string, val json.RawMessage) *ProtocolError {
	pp, perr := parsePatchPath(rawPath, SchemaCoreUser)
	if perr != nil {
		return perr
	}
	if pp.IsExtension {
		return validateIgnoredExtensionValue(op, rawPath, val)
	}

	// Reject immutable / readOnly attributes regardless of op.
	switch pp.Attr {
	case "id", "meta", "groups":
		return mutabilityErrorf("attribute %q is immutable or readOnly", rawPath)
	}

	if pp.HasFilt {
		if pp.Attr == "emails" {
			return applyUserFilteredEmailPatch(patch, op, pp, val)
		}
		if isIgnoredUserMultiValuedAttr(pp.Attr) {
			return validateIgnoredUserMultiValuedPatch(op, pp, val)
		}
		return invalidPathf("value filter not supported on attribute %q", pp.Attr)
	}

	switch pp.Attr {
	case "active":
		if pp.SubAttr != "" {
			return invalidPathf("active does not have sub-attribute %q", pp.SubAttr)
		}
		if op == "remove" {
			return mutabilityError("attribute \"active\" cannot be removed")
		}
		b, err := ParseBoolFlexible(val)
		if err != nil {
			return invalidValuef("invalid boolean value for active: %v", err)
		}
		patch.Active = &b
		return nil

	case "username":
		if pp.SubAttr != "" {
			return invalidPathf("userName does not have sub-attribute %q", pp.SubAttr)
		}
		if op == "remove" {
			return mutabilityError("required attribute \"userName\" cannot be removed")
		}
		s, perr := decodeJSONString(val, "userName")
		if perr != nil {
			return perr
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return invalidValue("userName must not be empty")
		}
		patch.UserName = &s
		return nil

	case "externalid":
		if pp.SubAttr != "" {
			return invalidPathf("externalId does not have sub-attribute %q", pp.SubAttr)
		}
		if op == "remove" || isEmptyOrNullJSON(val) {
			if op != "remove" && len(bytes.TrimSpace(val)) == 0 {
				return invalidValue("externalId value is required")
			}
			patch.ExternalID = nil
			patch.ClearExternalID = true
			return nil
		}
		s, perr := decodeJSONString(val, "externalId")
		if perr != nil {
			return perr
		}
		if norm := NormalizeExternalID(s); norm != nil {
			patch.ExternalID = norm
			patch.ClearExternalID = false
		} else {
			patch.ExternalID = nil
			patch.ClearExternalID = true
		}
		return nil

	case "displayname":
		if pp.SubAttr != "" {
			return invalidPathf("displayName does not have sub-attribute %q", pp.SubAttr)
		}
		if op == "remove" {
			patch.DisplayName = nil
			patch.ClearDisplayName = true
			return nil
		}
		if isJSONNull(val) {
			patch.DisplayName = nil
			patch.ClearDisplayName = true
			return nil
		}
		s, perr := decodeJSONString(val, "displayName")
		if perr != nil {
			return perr
		}
		s = strings.TrimSpace(s)
		if s == "" {
			patch.DisplayName = nil
			patch.ClearDisplayName = true
		} else {
			patch.DisplayName = &s
			patch.ClearDisplayName = false
		}
		return nil

	case "title":
		if pp.SubAttr != "" {
			return invalidPathf("title does not have sub-attribute %q", pp.SubAttr)
		}
		if op == "remove" || isJSONNull(val) {
			patch.Title = nil
			patch.ClearTitle = true
			return nil
		}
		s, perr := decodeJSONString(val, "title")
		if perr != nil {
			return perr
		}
		s = strings.TrimSpace(s)
		if s == "" {
			patch.Title = nil
			patch.ClearTitle = true
		} else {
			patch.Title = &s
			patch.ClearTitle = false
		}
		return nil

	case "name":
		return applyUserNamePatch(patch, op, pp.SubAttr, val)

	case "emails":
		if pp.SubAttr != "" {
			return invalidPathf("emails sub-attribute %q requires a value filter", pp.SubAttr)
		}
		return applyUserEmailsPatch(patch, op, val)

	case "nickname", "profileurl", "usertype", "preferredlanguage", "locale", "timezone":
		if pp.SubAttr != "" {
			return invalidPathf("%s does not have sub-attribute %q", pp.Attr, pp.SubAttr)
		}
		if op == "remove" || isJSONNull(val) {
			return nil
		}
		_, perr := decodeJSONString(val, pp.Attr)
		return perr

	case "phonenumbers", "ims", "photos", "addresses", "entitlements", "roles", "x509certificates":
		if pp.SubAttr != "" {
			return invalidPathf("%s sub-attribute %q requires a value filter", pp.Attr, pp.SubAttr)
		}
		return validateIgnoredUserMultiValuedPatch(op, pp, val)

	default:
		return invalidPathf("unsupported User patch path %q", rawPath)
	}
}

func validateIgnoredExtensionValue(op, rawPath string, val json.RawMessage) *ProtocolError {
	if op == "remove" {
		return nil
	}
	trimmed := bytes.TrimSpace(val)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return invalidValuef("invalid or missing JSON value for extension path %q", rawPath)
	}
	return nil
}

func isIgnoredUserMultiValuedAttr(attr string) bool {
	switch attr {
	case "phonenumbers", "ims", "photos", "addresses", "entitlements", "roles", "x509certificates":
		return true
	default:
		return false
	}
}

func isAllowedIgnoredMultiSubAttr(attr, subAttr string) bool {
	if subAttr == "" {
		return true
	}
	if attr == "addresses" {
		switch subAttr {
		case "formatted", "streetaddress", "locality", "region", "postalcode", "country", "type", "primary", "display":
			return true
		default:
			return false
		}
	}
	switch subAttr {
	case "value", "display", "type", "primary":
		return true
	default:
		return false
	}
}

func validateIgnoredUserMultiValuedPatch(op string, pp parsedPatchPath, val json.RawMessage) *ProtocolError {
	if pp.HasFilt {
		if !isAllowedIgnoredMultiSubAttr(pp.Attr, pp.SubAttr) {
			return invalidPathf("unsupported %s sub-attribute %q", pp.Attr, pp.SubAttr)
		}
		if op == "remove" || isJSONNull(val) {
			return nil
		}
		switch pp.SubAttr {
		case "primary":
			if _, err := ParseBoolFlexible(val); err != nil {
				return invalidValuef("invalid boolean value for %s.primary: %v", pp.Attr, err)
			}
			return nil
		case "":
			trimmed := bytes.TrimSpace(val)
			if len(trimmed) == 0 || !json.Valid(trimmed) {
				return invalidValuef("invalid or missing value for %s", pp.Attr)
			}
			if trimmed[0] != '{' && trimmed[0] != '"' {
				return invalidValuef("value for %s must be an object or string", pp.Attr)
			}
			return nil
		default:
			_, perr := decodeJSONString(val, pp.Attr+"."+pp.SubAttr)
			return perr
		}
	}

	if op == "remove" || isJSONNull(val) {
		return nil
	}
	trimmed := bytes.TrimSpace(val)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return invalidValuef("invalid or missing value for %s", pp.Attr)
	}
	switch trimmed[0] {
	case '[':
		return nil
	case '{':
		if op == "add" {
			return nil
		}
		return invalidValuef("%s replace value must be a JSON array", pp.Attr)
	default:
		return invalidValuef("%s value must be a JSON array or object", pp.Attr)
	}
}

func applyUserNamePatch(patch *UserPatch, op, subAttr string, val json.RawMessage) *ProtocolError {
	if subAttr == "" {
		if op == "remove" || isJSONNull(val) {
			patch.ClearName = true
			patch.NameFormatted = nil
			patch.NameGivenName = nil
			patch.NameFamilyName = nil
			return nil
		}
		obj, perr := decodeJSONObject(val, true, "name")
		if perr != nil {
			return perr
		}
		// Per RFC 7644 §3.5.2.3, replace on a complex attribute merges only the
		// specified sub-attributes and leaves unspecified sub-attributes intact;
		// only op=="remove" or value:null sets ClearName=true.
		if len(obj) == 0 {
			return nil
		}
		for _, k := range sortedMapKeys(obj) {
			if perr := applyUserNameSubAttr(patch, op, strings.ToLower(strings.TrimSpace(k)), obj[k]); perr != nil {
				return perr
			}
		}
		return nil
	}
	return applyUserNameSubAttr(patch, op, subAttr, val)
}

func applyUserNameSubAttr(patch *UserPatch, op, subAttr string, val json.RawMessage) *ProtocolError {
	switch subAttr {
	case "formatted", "givenname", "familyname", "middlename", "honorificprefix", "honorificsuffix":
	default:
		return invalidPathf("unsupported name sub-attribute %q", subAttr)
	}

	var valueStr string
	if op == "remove" || isJSONNull(val) {
		valueStr = ""
	} else {
		s, perr := decodeJSONString(val, "name."+subAttr)
		if perr != nil {
			return perr
		}
		valueStr = strings.TrimSpace(s)
	}

	switch subAttr {
	case "formatted":
		patch.NameFormatted = &valueStr
	case "givenname":
		patch.NameGivenName = &valueStr
	case "familyname":
		patch.NameFamilyName = &valueStr
	}
	return nil
}

func recomputeUserPatchEmail(patch *UserPatch) {
	if patch.PrimaryEmail != nil {
		v := *patch.PrimaryEmail
		patch.Email = &v
		return
	}
	if patch.WorkEmail != nil {
		v := *patch.WorkEmail
		patch.Email = &v
		return
	}
	if primary := (User{Emails: patch.Emails}).PrimaryEmail(); primary != "" {
		patch.Email = &primary
		return
	}
	patch.Email = nil
}

func applyUserEmailsPatch(patch *UserPatch, op string, val json.RawMessage) *ProtocolError {
	if op == "remove" {
		patch.ClearEmails = true
		patch.Emails = nil
		patch.EmailsReplaced = false
		patch.Email = nil
		patch.WorkEmail = nil
		patch.PrimaryEmail = nil
		patch.ClearWorkEmail = false
		patch.ClearPrimaryEmail = false
		return nil
	}
	emails, perr := decodeEmails(val, op == "add")
	if perr != nil {
		return perr
	}
	if op == "replace" {
		patch.Emails = emails
		patch.EmailsReplaced = true
		patch.ClearEmails = len(emails) == 0
		patch.Email = nil
		patch.WorkEmail = nil
		patch.PrimaryEmail = nil
		patch.ClearWorkEmail = false
		patch.ClearPrimaryEmail = false
		if len(emails) == 0 {
			return nil
		}
	} else {
		if len(emails) == 0 {
			return nil
		}
		if patch.ClearEmails {
			patch.EmailsReplaced = true
			patch.ClearEmails = false
		}
		patch.Emails = append(patch.Emails, emails...)
	}

	// Keep the first primary:true and first type:"work" match (matching User.PrimaryEmail()).
	for _, e := range emails {
		if e.Primary && patch.PrimaryEmail == nil {
			v := e.Value
			patch.PrimaryEmail = &v
			patch.ClearPrimaryEmail = false
		}
		if strings.EqualFold(e.Type, "work") && patch.WorkEmail == nil {
			v := e.Value
			patch.WorkEmail = &v
			patch.ClearWorkEmail = false
		}
	}
	recomputeUserPatchEmail(patch)
	return nil
}

type emailFilterTarget int

const (
	emailFilterWork emailFilterTarget = iota + 1
	emailFilterPrimary
	emailFilterOther
)

func classifyEmailFilter(expr FilterExpr) (emailFilterTarget, *ProtocolError) {
	preds, perr := flattenAndCompares(expr, "unsupported emails value filter; expected type eq \"work\" or primary eq true")
	if perr != nil {
		return 0, perr
	}

	var hasType, hasPrimary, isPrimary bool
	var emailType string
	for _, cmp := range preds {
		if cmp.Op != OpEq || cmp.Path.URI != "" || cmp.Path.SubAttr != "" {
			return 0, invalidPath("unsupported emails value filter; expected equality predicates on type or primary")
		}
		switch strings.ToLower(cmp.Path.Name) {
		case "type":
			if cmp.Value.Kind != ValueString {
				return 0, invalidPath("emails type filter value must be a string")
			}
			t := strings.ToLower(strings.TrimSpace(cmp.Value.String))
			switch t {
			case "work", "home", "other":
			default:
				return 0, invalidPathf("unsupported emails type filter %q", cmp.Value.String)
			}
			if hasType && emailType != t {
				return 0, invalidPath("conflicting emails type predicates in value filter")
			}
			hasType = true
			emailType = t
		case "primary":
			var p bool
			switch cmp.Value.Kind {
			case ValueBool:
				p = cmp.Value.Bool
			case ValueString:
				switch strings.ToLower(strings.TrimSpace(cmp.Value.String)) {
				case "true":
					p = true
				case "false":
					p = false
				default:
					return 0, invalidPath("emails primary filter value must be boolean")
				}
			default:
				return 0, invalidPath("emails primary filter value must be boolean")
			}
			if hasPrimary && isPrimary != p {
				return 0, invalidPath("conflicting emails primary predicates in value filter")
			}
			hasPrimary = true
			isPrimary = p
		default:
			return 0, invalidPathf("unsupported emails filter attribute %q", cmp.Path.Name)
		}
	}

	if hasPrimary {
		if !isPrimary {
			return emailFilterOther, nil
		}
		return emailFilterPrimary, nil
	}
	if hasType && emailType == "work" {
		return emailFilterWork, nil
	}
	return emailFilterOther, nil
}

func flattenAndCompares(expr FilterExpr, errMsg string) ([]*CompareExpr, *ProtocolError) {
	switch e := expr.(type) {
	case *CompareExpr:
		return []*CompareExpr{e}, nil
	case *LogicalExpr:
		if e.Op != LogicalAnd {
			return nil, invalidPath(errMsg)
		}
		left, perr := flattenAndCompares(e.Left, errMsg)
		if perr != nil {
			return nil, perr
		}
		right, perr := flattenAndCompares(e.Right, errMsg)
		if perr != nil {
			return nil, perr
		}
		return append(left, right...), nil
	default:
		return nil, invalidPath(errMsg)
	}
}

type patchEmail struct {
	Value   string          `json:"value"`
	Display string          `json:"display,omitempty"`
	Type    string          `json:"type,omitempty"`
	Primary json.RawMessage `json:"primary,omitempty"`
}

func (pe patchEmail) toEmail() (Email, *ProtocolError) {
	var primary bool
	trimmed := bytes.TrimSpace(pe.Primary)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		b, err := ParseBoolFlexible(trimmed)
		if err != nil {
			return Email{}, invalidValuef("invalid boolean value for emails.primary: %v", err)
		}
		primary = b
	}
	return Email{
		Value:   pe.Value,
		Display: strings.TrimSpace(pe.Display),
		Type:    strings.TrimSpace(pe.Type),
		Primary: primary,
	}, nil
}

func pruneEmails(emails []Email, drop func(Email) bool) []Email {
	if len(emails) == 0 {
		return emails
	}
	kept := make([]Email, 0, len(emails))
	for _, e := range emails {
		if drop(e) {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

func firstPrimaryEmail(emails []Email) *string {
	for _, e := range emails {
		if e.Primary {
			v := e.Value
			return &v
		}
	}
	return nil
}

func firstWorkEmail(emails []Email) *string {
	for _, e := range emails {
		if strings.EqualFold(e.Type, "work") {
			v := e.Value
			return &v
		}
	}
	return nil
}

func applyUserFilteredEmailPatch(patch *UserPatch, op string, pp parsedPatchPath, val json.RawMessage) *ProtocolError {
	target, perr := classifyEmailFilter(pp.Filter)
	if perr != nil {
		return perr
	}
	switch pp.SubAttr {
	case "", "value":
		if op == "remove" {
			switch target {
			case emailFilterWork:
				patch.WorkEmail = nil
				patch.ClearWorkEmail = true
				prunedPrimary := false
				patch.Emails = pruneEmails(patch.Emails, func(e Email) bool {
					if !strings.EqualFold(e.Type, "work") {
						return false
					}
					if e.Primary && patch.PrimaryEmail != nil && e.Value == *patch.PrimaryEmail {
						prunedPrimary = true
					}
					return true
				})
				if prunedPrimary {
					patch.PrimaryEmail = firstPrimaryEmail(patch.Emails)
				}
			case emailFilterPrimary:
				patch.PrimaryEmail = nil
				patch.ClearPrimaryEmail = true
				prunedWork := false
				patch.Emails = pruneEmails(patch.Emails, func(e Email) bool {
					if !e.Primary {
						return false
					}
					if strings.EqualFold(e.Type, "work") && patch.WorkEmail != nil && e.Value == *patch.WorkEmail {
						prunedWork = true
					}
					return true
				})
				if prunedWork {
					patch.WorkEmail = firstWorkEmail(patch.Emails)
				}
			}
			recomputeUserPatchEmail(patch)
			return nil
		}
		var rawEmail string
		if pp.SubAttr == "value" {
			s, perr := decodeJSONString(val, "emails.value")
			if perr != nil {
				return perr
			}
			rawEmail = s
		} else {
			// Path without .value may carry either a single Email object or a bare string.
			trimmed := bytes.TrimSpace(val)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				var pe patchEmail
				if err := json.Unmarshal(trimmed, &pe); err != nil {
					return invalidValue("invalid email object in PATCH value")
				}
				e, perr := pe.toEmail()
				if perr != nil {
					return perr
				}
				rawEmail = e.Value
			} else {
				s, perr := decodeJSONString(val, "emails")
				if perr != nil {
					return perr
				}
				rawEmail = s
			}
		}
		norm, ok := normalizeValidEmail(rawEmail)
		if !ok {
			return invalidValuef("invalid email address %q", rawEmail)
		}
		switch target {
		case emailFilterWork:
			if patch.ClearEmails {
				patch.ClearEmails = false
				patch.EmailsReplaced = true
			}
			patch.ClearWorkEmail = false
			patch.WorkEmail = &norm
			recomputeUserPatchEmail(patch)
		case emailFilterPrimary:
			if patch.ClearEmails {
				patch.ClearEmails = false
				patch.EmailsReplaced = true
			}
			patch.ClearPrimaryEmail = false
			patch.PrimaryEmail = &norm
			recomputeUserPatchEmail(patch)
		case emailFilterOther:
			// Home, other, or primary=false emails never populate or overwrite
			// the user's primary corporate email.
		}
		return nil

	case "display", "type":
		if op == "remove" {
			return nil
		}
		_, perr := decodeJSONString(val, "emails."+pp.SubAttr)
		return perr

	case "primary":
		if op == "remove" {
			return nil
		}
		if _, err := ParseBoolFlexible(val); err != nil {
			return invalidValuef("invalid boolean value for emails.primary: %v", err)
		}
		return nil

	default:
		return invalidPathf("unsupported emails sub-attribute %q", pp.SubAttr)
	}
}

func decodeEmails(raw json.RawMessage, allowSingle bool) ([]Email, *ProtocolError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, invalidValue("emails value must not be empty or null")
	}
	var rawItems []patchEmail
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			return nil, invalidValue("emails must be an array of email objects")
		}
	case '{':
		if !allowSingle {
			return nil, invalidValue("emails replace value must be a JSON array")
		}
		var single patchEmail
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, invalidValue("invalid email object")
		}
		rawItems = []patchEmail{single}
	default:
		return nil, invalidValue("emails value must be an array of email objects")
	}

	out := make([]Email, 0, len(rawItems))
	for _, pe := range rawItems {
		e, perr := pe.toEmail()
		if perr != nil {
			return nil, perr
		}
		norm, ok := normalizeValidEmail(e.Value)
		if !ok {
			return nil, invalidValuef("invalid email address %q", e.Value)
		}
		e.Value = norm
		out = append(out, e)
	}
	return out, nil
}

func applyGroupPatchTarget(patch *GroupPatch, op, rawPath string, val json.RawMessage) *ProtocolError {
	pp, perr := parsePatchPath(rawPath, SchemaCoreGroup)
	if perr != nil {
		return perr
	}
	if pp.IsExtension {
		return validateIgnoredExtensionValue(op, rawPath, val)
	}

	switch pp.Attr {
	case "id", "meta":
		return mutabilityErrorf("attribute %q is immutable or readOnly", rawPath)
	}

	if pp.HasFilt {
		if pp.Attr != "members" || pp.SubAttr != "" {
			return invalidPathf("unsupported filtered Group patch path %q", rawPath)
		}
		if op != "remove" {
			return mutabilityError("filtered members path only supports remove operations")
		}
		ids, perr := extractMemberFilterIDs(pp.Filter)
		if perr != nil {
			return perr
		}
		recordGroupMemberRemove(patch, ids)
		return nil
	}

	switch pp.Attr {
	case "displayname":
		if pp.SubAttr != "" {
			return invalidPathf("displayName does not have sub-attribute %q", pp.SubAttr)
		}
		if op == "remove" {
			return mutabilityError("required attribute \"displayName\" cannot be removed")
		}
		s, perr := decodeJSONString(val, "displayName")
		if perr != nil {
			return perr
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return invalidValue("displayName must not be empty")
		}
		patch.DisplayName = &s
		return nil

	case "externalid":
		if pp.SubAttr != "" {
			return invalidPathf("externalId does not have sub-attribute %q", pp.SubAttr)
		}
		if op == "remove" || isEmptyOrNullJSON(val) {
			if op != "remove" && len(bytes.TrimSpace(val)) == 0 {
				return invalidValue("externalId value is required")
			}
			patch.ExternalID = nil
			patch.ClearExternalID = true
			return nil
		}
		s, perr := decodeJSONString(val, "externalId")
		if perr != nil {
			return perr
		}
		if norm := NormalizeExternalID(s); norm != nil {
			patch.ExternalID = norm
			patch.ClearExternalID = false
		} else {
			patch.ExternalID = nil
			patch.ClearExternalID = true
		}
		return nil

	case "members":
		if pp.SubAttr != "" {
			return invalidPathf("members does not accept direct sub-attribute %q", pp.SubAttr)
		}
		return applyGroupMembersPatch(patch, op, val)

	default:
		return invalidPathf("unsupported Group patch path %q", rawPath)
	}
}

func applyGroupMembersPatch(patch *GroupPatch, op string, val json.RawMessage) *ProtocolError {
	switch op {
	case "add":
		ids, perr := decodeGroupMemberIDs(val, true)
		if perr != nil {
			return perr
		}
		if len(ids) == 0 {
			return nil
		}
		patch.MemberOps = append(patch.MemberOps, GroupMemberOp{
			Kind:      MemberOpAdd,
			MemberIDs: ids,
		})
		return nil

	case "remove":
		if isEmptyOrNullJSON(val) {
			patch.MemberOps = append(patch.MemberOps, GroupMemberOp{Kind: MemberOpClear})
			return nil
		}
		ids, perr := decodeGroupMemberIDs(val, true)
		if perr != nil {
			return perr
		}
		if len(ids) == 0 {
			return nil
		}
		recordGroupMemberRemove(patch, ids)
		return nil

	case "replace":
		ids, perr := decodeGroupMemberIDs(val, false)
		if perr != nil {
			return perr
		}
		if ids == nil {
			ids = []string{}
		}
		patch.MemberOps = append(patch.MemberOps, GroupMemberOp{
			Kind:      MemberOpReplace,
			MemberIDs: ids,
		})
		return nil

	default:
		return invalidValuef("unsupported members op %q", op)
	}
}

func recordGroupMemberRemove(patch *GroupPatch, ids []string) {
	patch.MemberOps = append(patch.MemberOps, GroupMemberOp{
		Kind:      MemberOpRemove,
		MemberIDs: ids,
	})
}

func syncGroupMemberSummary(patch *GroupPatch) {
	hasReset := false
	hasExplicitReplace := false
	var set memberSet
	for _, op := range patch.MemberOps {
		switch op.Kind {
		case MemberOpClear:
			hasReset = true
			set.reset(nil)
		case MemberOpReplace:
			hasReset = true
			hasExplicitReplace = true
			set.reset(op.MemberIDs)
		case MemberOpRemove:
			if hasReset {
				set.remove(op.MemberIDs)
			}
		case MemberOpAdd:
			if hasReset {
				set.add(op.MemberIDs)
			}
		}
	}
	if !hasReset {
		patch.ClearMembers = false
		patch.ReplaceMembers = nil
		return
	}
	patch.ClearMembers = len(set.present) == 0
	if hasExplicitReplace || len(set.present) > 0 {
		patch.ReplaceMembers = set.slice()
	} else {
		patch.ReplaceMembers = nil
	}
}

func extractMemberFilterIDs(expr FilterExpr) ([]string, *ProtocolError) {
	if logical, ok := expr.(*LogicalExpr); ok && logical.Op == LogicalOr {
		left, perr := extractMemberFilterIDs(logical.Left)
		if perr != nil {
			return nil, perr
		}
		right, perr := extractMemberFilterIDs(logical.Right)
		if perr != nil {
			return nil, perr
		}
		return dedupeStrings(append(left, right...)), nil
	}
	id, perr := extractSingleMemberFilterID(expr)
	if perr != nil {
		return nil, perr
	}
	return []string{id}, nil
}

func extractSingleMemberFilterID(expr FilterExpr) (string, *ProtocolError) {
	preds, perr := flattenAndCompares(expr, "members filter must match value eq \"<user-id>\" (optionally paired with type eq \"User\")")
	if perr != nil {
		return "", perr
	}

	var memberID string
	hasValue := false
	for _, cmp := range preds {
		if cmp.Path.URI != "" || cmp.Path.SubAttr != "" || cmp.Op != OpEq {
			return "", invalidPath("members filter must use equality comparisons on value or type")
		}
		switch strings.ToLower(cmp.Path.Name) {
		case "value":
			if cmp.Value.Kind != ValueString {
				return "", invalidValue("members filter value must be a string")
			}
			id := strings.TrimSpace(cmp.Value.String)
			if id == "" {
				return "", invalidValue("members filter value must not be empty")
			}
			if hasValue && memberID != id {
				return "", invalidPath("conflicting members value predicates in filter")
			}
			memberID = id
			hasValue = true
		case "type":
			if cmp.Value.Kind != ValueString {
				return "", invalidValue("members filter type must be a string")
			}
			if !strings.EqualFold(strings.TrimSpace(cmp.Value.String), "User") {
				return "", invalidValuef("unsupported member type %q; only flat User memberships are supported", cmp.Value.String)
			}
		default:
			return "", invalidPathf("unsupported members filter attribute %q", cmp.Path.Name)
		}
	}
	if !hasValue {
		return "", invalidPath("members filter must include value eq \"<user-id>\"")
	}
	return memberID, nil
}

func decodeGroupMemberIDs(raw json.RawMessage, allowSingle bool) ([]string, *ProtocolError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, invalidValue("members value must not be empty or null")
	}
	var members []Member
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &members); err != nil {
			return nil, invalidValue("members must be an array of member objects")
		}
	case '{':
		if !allowSingle {
			return nil, invalidValue("members replace value must be a JSON array")
		}
		var single Member
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, invalidValue("invalid member object")
		}
		members = []Member{single}
	default:
		return nil, invalidValue("members value must be a member object or array of member objects")
	}

	ids := make([]string, 0, len(members))
	for _, m := range members {
		if typ := strings.TrimSpace(m.Type); typ != "" && !strings.EqualFold(typ, "User") {
			return nil, invalidValuef("unsupported member type %q; only flat User memberships are supported", m.Type)
		}
		val := strings.TrimSpace(m.Value)
		if val == "" {
			return nil, invalidValue("member value must not be empty")
		}
		ids = append(ids, val)
	}
	return dedupeStrings(ids), nil
}

func decodeJSONObject(raw json.RawMessage, allowEmpty bool, label string) (map[string]json.RawMessage, *ProtocolError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, invalidValuef("%s value must be a JSON object", label)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, invalidValuef("invalid JSON object for %s", label)
	}
	if !allowEmpty && len(obj) == 0 {
		return nil, invalidValuef("%s value must not be empty", label)
	}
	return obj, nil
}

func decodeJSONString(raw json.RawMessage, field string) (string, *ProtocolError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", invalidValuef("value is required for %s", field)
	}
	if trimmed[0] != '"' {
		return "", invalidValuef("value for %s must be a JSON string", field)
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", invalidValuef("value for %s must be a JSON string", field)
	}
	return s, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func isEmptyOrNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func sortedMapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func invalidPath(detail string) *ProtocolError {
	return &ProtocolError{Status: http.StatusBadRequest, ScimType: ScimTypeInvalidPath, Detail: detail}
}

func invalidPathf(format string, args ...any) *ProtocolError {
	return invalidPath(fmt.Sprintf(format, args...))
}

func invalidValue(detail string) *ProtocolError {
	return &ProtocolError{Status: http.StatusBadRequest, ScimType: ScimTypeInvalidValue, Detail: detail}
}

func invalidValuef(format string, args ...any) *ProtocolError {
	return invalidValue(fmt.Sprintf(format, args...))
}

func mutabilityError(detail string) *ProtocolError {
	return &ProtocolError{Status: http.StatusBadRequest, ScimType: ScimTypeMutability, Detail: detail}
}

func mutabilityErrorf(format string, args ...any) *ProtocolError {
	return mutabilityError(fmt.Sprintf(format, args...))
}
