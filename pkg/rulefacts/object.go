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

package rulefacts

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
)

// ScopedTypeName returns the canonical per-scope CEL object type name
// "<scope>.<Object>" (R3 design §3.1, §8.1).
func ScopedTypeName(scope Scope, objectName string) string {
	return string(scope) + "." + objectName
}

// Object is the immutable runtime value for a declared CEL object type: a
// typed, closed field set where ONLY present fields are stored. Absent fields
// are omitted so CEL has() evaluates to false and direct field reads fail with
// celengine.ReasonMissingInput — never a zero value (R3 design §3.3).
type Object struct {
	typeName string
	fields   map[string]any
}

var _ celengine.ObjectValue = (*Object)(nil)

// NewObject constructs an immutable declared-object runtime value. Only present
// fields are stored; untyped nil values and typed-nil pointers (such as
// (*Object)(nil)) are treated as absent and omitted.
func NewObject(typeName string, fields map[string]any) *Object {
	copied := make(map[string]any, len(fields))
	for k, v := range fields {
		if isNilFieldValue(v) {
			continue
		}
		copied[k] = cloneObjectFieldValue(v)
	}
	return &Object{
		typeName: typeName,
		fields:   copied,
	}
}

func isNilFieldValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// TypeName returns the declared CEL object type name (e.g. "policy_a2a.End").
func (o *Object) TypeName() string {
	if o == nil {
		return ""
	}
	return o.typeName
}

// Has reports whether field name is present on o.
func (o *Object) Has(name string) bool {
	if o == nil {
		return false
	}
	_, ok := o.fields[name]
	return ok
}

// Get returns the value of field name if present on o. Immutable nested
// *Object values are returned directly without deep-cloning; mutable Go maps
// and slices are copied so callers cannot mutate o through returned values.
func (o *Object) Get(name string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.fields[name]
	if !ok {
		return nil, false
	}
	return safeReturnFieldValue(v), true
}

// ObjectTypeName implements celengine.ObjectValue.
func (o *Object) ObjectTypeName() string {
	return o.TypeName()
}

// ObjectField implements celengine.ObjectValue. Returns the stored value
// directly without cloning (Object is immutable and CEL does not mutate
// maps or slices). Returned maps and slices are shared with o, and callers
// must not mutate them.
func (o *Object) ObjectField(name string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.fields[name]
	return v, ok
}

func safeReturnFieldValue(v any) any {
	switch x := v.(type) {
	case *Object:
		// *Object is immutable; return directly without deep-cloning its subtree.
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, mv := range x {
			out[k] = safeReturnFieldValue(mv)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		maps.Copy(out, x)
		return out
	case []string:
		return slices.Clone(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = safeReturnFieldValue(elem)
		}
		return out
	default:
		return v
	}
}

// ObjectFields implements celengine.ObjectValue, returning a map view of
// present fields (with nested *Object values recursively projected to maps)
// suitable for tracing and native conversion.
func (o *Object) ObjectFields() map[string]any {
	if o == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(o.fields))
	for k, v := range o.fields {
		out[k] = objectValueToMapView(v)
	}
	return out
}

func cloneObjectFieldValue(v any) any {
	switch x := v.(type) {
	case *Object:
		if x == nil {
			return nil
		}
		return NewObject(x.typeName, x.fields)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, mv := range x {
			out[k] = cloneObjectFieldValue(mv)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		maps.Copy(out, x)
		return out
	case []string:
		return slices.Clone(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = cloneObjectFieldValue(elem)
		}
		return out
	default:
		return v
	}
}

func objectValueToMapView(v any) any {
	switch x := v.(type) {
	case *Object:
		if x == nil {
			return nil
		}
		return x.ObjectFields()
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, mv := range x {
			out[k] = objectValueToMapView(mv)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		maps.Copy(out, x)
		return out
	case []string:
		return slices.Clone(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = objectValueToMapView(elem)
		}
		return out
	default:
		return v
	}
}

// EndObject projects e into a typed *Object of type "<scope>.End" (with nested
// "<scope>.EndAttributes" and optional "<scope>.PrincipalRef"), preserving
// strict absence semantics: absent fields (such as attributes.template when
// template_lookup != ok, created_by when nil, or root_user_id when empty) are
// omitted rather than defaulted to zero values.
func EndObject(scope Scope, e End) *Object {
	raw := projectEnd(e)
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "created_by":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "PrincipalRef"), m)
			}
		case "attributes":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "EndAttributes"), m)
			}
		default:
			fields[k] = v
		}
	}
	return NewObject(ScopedTypeName(scope, "End"), fields)
}

func (t CELType) toScopedCELType(scope Scope) celengine.Type {
	switch t.Kind {
	case CELKindObject:
		return celengine.Object(ScopedTypeName(scope, t.ObjectName))
	case CELKindList:
		if t.Elem == nil {
			return celengine.Type{}
		}
		return celengine.List(t.Elem.toScopedCELType(scope))
	case CELKindMap:
		if t.Key == nil || t.Val == nil {
			return celengine.Type{}
		}
		return celengine.Map(t.Key.toScopedCELType(scope), t.Val.toScopedCELType(scope))
	default:
		return t.ToCELType()
	}
}

// TypeSet derives per-scope declared CEL object types directly from Schema
// (R3 design §3.1). Every generated type is named "<scope>.<Object>" and
// contains only fields statically visible in scope (excluding content-only
// fields).
//
// R3-a vertical slice: emits the End object type (and its nested PrincipalRef
// and EndAttributes types) for ScopePolicyA2A. Remaining scopes and objects
// are added in R3-b.
func TypeSet(scope Scope) []celengine.ObjectTypeDecl {
	if scope != ScopePolicyA2A {
		return nil
	}
	return typeSetForRoots(scope, []string{"sender"})
}

func typeSetForRoots(scope Scope, roots []string) []celengine.ObjectTypeDecl {
	decls, err := typeSetForFields(scope, Schema.Fields, roots)
	if err != nil {
		panic(err)
	}
	return decls
}

func typeSetForFields(scope Scope, schemaFields []Field, roots []string) ([]celengine.ObjectTypeDecl, error) {
	if !scope.Valid() || scope == ScopeLegacyPolicyV1 {
		return nil, nil
	}

	// Collect each object path and its own visible direct child fields first,
	// then assert structural equality whenever two paths share a scoped type
	// name (R3 design §3.1: structural dedupe only, never silent unioning).
	pathToType := make(map[string]string)
	fieldsByPath := make(map[string]map[string]celengine.Type)
	var objectPaths []string

	matchesRoot := func(path string) bool {
		for _, r := range roots {
			if path == r || strings.HasPrefix(path, r+".") {
				return true
			}
		}
		return false
	}

	// First pass: register every visible object path and its scoped type name.
	for _, f := range schemaFields {
		if !matchesRoot(f.Path) {
			continue
		}
		if !f.Visible.Has(scope) || (f.Content != nil && f.Content.ContentOnly) {
			continue
		}
		if f.Type.Kind == CELKindObject {
			scopedName := ScopedTypeName(scope, f.Type.ObjectName)
			pathToType[f.Path] = scopedName
			fieldsByPath[f.Path] = make(map[string]celengine.Type)
			objectPaths = append(objectPaths, f.Path)
		}
	}

	// Second pass: attach each visible direct child field to its parent path.
	for _, f := range schemaFields {
		if !matchesRoot(f.Path) {
			continue
		}
		if !f.Visible.Has(scope) || (f.Content != nil && f.Content.ContentOnly) {
			continue
		}
		dot := strings.LastIndexByte(f.Path, '.')
		if dot < 0 {
			continue
		}
		parentPath := f.Path[:dot]
		fieldName := f.Path[dot+1:]
		if parentFields, ok := fieldsByPath[parentPath]; ok {
			parentFields[fieldName] = f.Type.toScopedCELType(scope)
		}
	}

	// Third pass: deduplicate by scoped type name ONLY when structurally equal.
	declsByName := make(map[string]map[string]celengine.Type, len(objectPaths))
	for _, path := range objectPaths {
		scopedName := pathToType[path]
		fields := fieldsByPath[path]
		if existing, dup := declsByName[scopedName]; dup {
			if !maps.EqualFunc(existing, fields, func(a, b celengine.Type) bool { return a.Equal(b) }) {
				return nil, fmt.Errorf("rulefacts: conflicting field sets for scoped type %q at path %q", scopedName, path)
			}
			continue
		}
		declsByName[scopedName] = fields
	}

	out := make([]celengine.ObjectTypeDecl, 0, len(declsByName))
	for name, fields := range declsByName {
		out = append(out, celengine.ObjectTypeDecl{
			Name:   name,
			Fields: fields,
		})
	}
	slices.SortFunc(out, func(a, b celengine.ObjectTypeDecl) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

// FormatCompileError enriches a celengine.CompileError when the failing path
// exists in Schema but is statically invisible in scope, producing the
// scope-naming 400-class error message "<path> is not visible in <scope> (<reason>)"
// (R3 design §3.2). Plain typos that do not exist in Schema keep their original
// undefined-field wording.
func FormatCompileError(scope Scope, err error) error {
	if err == nil || !scope.Valid() {
		return err
	}
	var ce *celengine.CompileError
	if !errors.As(err, &ce) || ce.Path == "" {
		return err
	}
	if f, ok := Schema.Lookup(ce.Path); ok {
		if !f.Visible.Has(scope) || (f.Content != nil && f.Content.ContentOnly) {
			cp := *ce
			cp.Message = fmt.Sprintf("%s is not visible in %s (%s)", ce.Path, scope, invisibleFieldReason(f, scope))
			return &cp
		}
		return err
	}
	// Handle dynamic label keys under *.attributes.labels.<k> when parent is invisible.
	for _, prefix := range []string{"sender.attributes.labels.", "recipient.attributes.labels."} {
		if strings.HasPrefix(ce.Path, prefix) && len(ce.Path) > len(prefix) && !strings.Contains(ce.Path[len(prefix):], ".") {
			parent := strings.TrimSuffix(prefix, ".")
			if pf, ok := Schema.Lookup(parent); ok && !pf.Visible.Has(scope) {
				cp := *ce
				cp.Message = fmt.Sprintf("%s is not visible in %s (%s)", ce.Path, scope, invisibleFieldReason(pf, scope))
				return &cp
			}
		}
	}
	return err
}

func invisibleFieldReason(f Field, scope Scope) string {
	if f.Content != nil && f.Content.ContentOnly {
		return "content-only field"
	}
	switch f.IdentityRefFor(scope) {
	case IdentityRefOppositeEnd:
		return "opposite-end rule"
	case IdentityRefThirdParty:
		return "third-party rule"
	case IdentityRefValueDependent:
		return "opposite-end/third-party rule"
	}
	if f.Visible == ScopeBitTriggerChat {
		return "post-persist only"
	}
	return "scope visibility rule"
}
