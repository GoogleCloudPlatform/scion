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

package celengine

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
)

type declaredObjectType struct {
	name       string
	celType    *types.Type
	fields     map[string]*types.FieldType
	fieldNames []string
}

type objectTypeProvider struct {
	base     types.Provider
	declared map[string]*declaredObjectType
}

type objectTypeAdapter struct {
	base     types.Adapter
	declared map[string]*declaredObjectType
}

func newObjectTypeRegistry(decls []ObjectTypeDecl) (*objectTypeProvider, *objectTypeAdapter, map[string]struct{}, error) {
	base, err := types.NewRegistry()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("celengine: create base type registry: %w", err)
	}

	declared := make(map[string]*declaredObjectType, len(decls))
	nameSet := make(map[string]struct{}, len(decls))

	// First pass: validate type names and build declared set so cross-references
	// between declared object types validate regardless of declaration order.
	for _, d := range decls {
		name := strings.TrimSpace(d.Name)
		if name == "" {
			return nil, nil, nil, errors.New("celengine: ObjectTypeDecl.Name must not be empty")
		}
		if name != d.Name {
			return nil, nil, nil, fmt.Errorf("celengine: ObjectTypeDecl.Name %q must not have leading/trailing whitespace", d.Name)
		}
		if _, dup := nameSet[name]; dup {
			return nil, nil, nil, fmt.Errorf("celengine: duplicate ObjectTypeDecl.Name %q", name)
		}
		nameSet[name] = struct{}{}
	}

	// Second pass: validate field names and types and build cel-go descriptors.
	for _, d := range decls {
		fields := make(map[string]*types.FieldType, len(d.Fields))
		fieldNames := make([]string, 0, len(d.Fields))
		for fieldName, fieldType := range d.Fields {
			if strings.TrimSpace(fieldName) == "" {
				return nil, nil, nil, fmt.Errorf("celengine: object type %q has empty field name", d.Name)
			}
			if err := validateObjectTypeRefs(fieldType, nameSet); err != nil {
				return nil, nil, nil, fmt.Errorf("celengine: object type %q field %q: %w", d.Name, fieldName, err)
			}
			ct, err := fieldType.toCELType()
			if err != nil {
				return nil, nil, nil, fmt.Errorf("celengine: object type %q field %q: %w", d.Name, fieldName, err)
			}
			fn := fieldName
			fields[fn] = &types.FieldType{
				Type: ct,
			}
			fieldNames = append(fieldNames, fn)
		}
		slices.Sort(fieldNames)
		declared[d.Name] = &declaredObjectType{
			name:       d.Name,
			celType:    types.NewObjectType(d.Name),
			fields:     fields,
			fieldNames: fieldNames,
		}
	}

	prov := &objectTypeProvider{base: base, declared: declared}
	adap := &objectTypeAdapter{base: base, declared: declared}
	return prov, adap, nameSet, nil
}

func validateObjectTypeRefs(t Type, declared map[string]struct{}) error {
	if !t.Valid() {
		return fmt.Errorf("invalid type %s", t.String())
	}
	switch t.kind {
	case typeObject:
		if _, ok := declared[t.objectName]; !ok {
			return fmt.Errorf("undeclared object type %q", t.objectName)
		}
		return nil
	case typeList:
		return validateObjectTypeRefs(*t.elem, declared)
	case typeMap:
		if err := validateObjectTypeRefs(*t.key, declared); err != nil {
			return err
		}
		return validateObjectTypeRefs(*t.val, declared)
	default:
		return nil
	}
}

func cloneObjectTypeDecls(src []ObjectTypeDecl) []ObjectTypeDecl {
	if len(src) == 0 {
		return nil
	}
	dst := make([]ObjectTypeDecl, len(src))
	for i, d := range src {
		dst[i] = ObjectTypeDecl{
			Name:   d.Name,
			Fields: maps.Clone(d.Fields),
		}
	}
	return dst
}

// --- types.Provider implementation ---

func (p *objectTypeProvider) EnumValue(enumName string) ref.Val {
	return p.base.EnumValue(enumName)
}

func (p *objectTypeProvider) FindIdent(identName string) (ref.Val, bool) {
	return p.base.FindIdent(identName)
}

func (p *objectTypeProvider) FindStructType(structType string) (*types.Type, bool) {
	if dt, ok := p.declared[structType]; ok {
		return types.NewTypeTypeWithParam(dt.celType), true
	}
	return p.base.FindStructType(structType)
}

func (p *objectTypeProvider) FindStructFieldNames(structType string) ([]string, bool) {
	if dt, ok := p.declared[structType]; ok {
		return slices.Clone(dt.fieldNames), true
	}
	return p.base.FindStructFieldNames(structType)
}

func (p *objectTypeProvider) FindStructFieldType(structType, fieldName string) (*types.FieldType, bool) {
	if dt, ok := p.declared[structType]; ok {
		ft, found := dt.fields[fieldName]
		return ft, found
	}
	return p.base.FindStructFieldType(structType, fieldName)
}

func (p *objectTypeProvider) NewValue(structType string, fields map[string]ref.Val) ref.Val {
	if _, ok := p.declared[structType]; ok {
		return types.NewErr("object type %q cannot be constructed", structType)
	}
	return p.base.NewValue(structType, fields)
}

// --- types.Adapter implementation ---

func (a *objectTypeAdapter) NativeToValue(value any) ref.Val {
	if value == nil {
		return types.NullValue
	}
	if v, ok := value.(ref.Val); ok {
		return v
	}
	if ov, ok := value.(ObjectValue); ok {
		if isNilObjectValue(ov) {
			return types.NullValue
		}
		typeName := ov.ObjectTypeName()
		dt := a.declared[typeName]
		celType := types.NewObjectType(typeName)
		if dt != nil {
			celType = dt.celType
		}
		return &celObjectVal{
			typeName: typeName,
			celType:  celType,
			declared: dt,
			obj:      ov,
			adapter:  a,
		}
	}
	// Preserve this adapter on dynamic maps and lists so nested ObjectValues
	// (e.g. event.actor inside map(string, dyn)) adapt through objectTypeAdapter.
	if m, ok := value.(map[string]any); ok {
		return types.NewDynamicMap(a, m)
	}
	if s, ok := value.([]any); ok {
		return types.NewDynamicList(a, s)
	}
	return a.base.NativeToValue(value)
}

func isNilObjectValue(ov ObjectValue) bool {
	if ov == nil {
		return true
	}
	rv := reflect.ValueOf(ov)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

func isAbsentRawValue(raw any) bool {
	if raw == nil {
		return true
	}
	if ov, ok := raw.(ObjectValue); ok && isNilObjectValue(ov) {
		return true
	}
	rv := reflect.ValueOf(raw)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// --- celObjectVal: ref.Val + traits.Indexer + traits.FieldTester ---

type celObjectVal struct {
	typeName string
	celType  *types.Type
	declared *declaredObjectType
	obj      ObjectValue
	adapter  *objectTypeAdapter
}

var (
	_ ref.Val            = (*celObjectVal)(nil)
	_ traits.Indexer     = (*celObjectVal)(nil)
	_ traits.FieldTester = (*celObjectVal)(nil)
)

func (v *celObjectVal) Type() ref.Type {
	return v.celType
}

// visibleFields returns a map view of present, non-nil, DECLARED fields only
// (recursively filtering nested declared objects). Undeclared fields and
// objects whose type name is not declared in this environment (v.declared == nil)
// fail closed and expose nothing.
func (v *celObjectVal) visibleFields() map[string]any {
	if v.declared == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(v.declared.fieldNames))
	for _, fn := range v.declared.fieldNames {
		raw, present := v.obj.ObjectField(fn)
		if !present || isAbsentRawValue(raw) {
			continue
		}
		out[fn] = v.visibleFieldValue(raw)
	}
	return out
}

func (v *celObjectVal) visibleFieldValue(raw any) any {
	if ov, ok := raw.(ObjectValue); ok && !isNilObjectValue(ov) {
		if adapted, ok := v.adapter.NativeToValue(ov).(*celObjectVal); ok {
			return adapted.visibleFields()
		}
	}
	return raw
}

func (v *celObjectVal) Value() any {
	return v.visibleFields()
}

// Equal compares two declared object values field-by-field over declared fields
// only. Fail-closed equality (I4 / #10022): when either operand is an undeclared
// object type (declared == nil), Equal returns false even for self-comparison,
// so `x != x` evaluates to true for undeclared objects.
func (v *celObjectVal) Equal(other ref.Val) ref.Val {
	o, ok := other.(*celObjectVal)
	if !ok {
		return types.False
	}
	if v.declared == nil || o.declared == nil {
		return types.False
	}
	if v.typeName != o.typeName {
		return types.False
	}
	for _, fn := range v.declared.fieldNames {
		lRaw, lPres := v.obj.ObjectField(fn)
		rRaw, rPres := o.obj.ObjectField(fn)
		lHas := lPres && !isAbsentRawValue(lRaw)
		rHas := rPres && !isAbsentRawValue(rRaw)
		if lHas != rHas {
			return types.False
		}
		if !lHas {
			continue
		}
		lv := v.adapter.NativeToValue(lRaw)
		rv := o.adapter.NativeToValue(rRaw)
		eq := lv.Equal(rv)
		if eq != types.True {
			return eq
		}
	}
	return types.True
}

var (
	mapStringAnyType = reflect.TypeOf(map[string]any(nil))
	anyInterfaceType = reflect.TypeOf((*any)(nil)).Elem()
)

func (v *celObjectVal) ConvertToNative(typeDesc reflect.Type) (any, error) {
	if typeDesc == mapStringAnyType || typeDesc == anyInterfaceType {
		return v.visibleFields(), nil
	}
	return nil, fmt.Errorf("unsupported native conversion from %s to %v", v.typeName, typeDesc)
}

func (v *celObjectVal) ConvertToType(typeValue ref.Type) ref.Val {
	switch typeValue {
	case types.TypeType:
		return v.celType
	case v.celType:
		return v
	default:
		return types.NewErr("type conversion error from '%s' to '%s'", v.typeName, typeValue.TypeName())
	}
}

// IsSet implements traits.FieldTester for CEL has() macro evaluation.
// Returns true iff the object's type is declared in this environment, the field
// is declared on that type, AND the field is present with a non-nil value at
// runtime. Objects whose type name is undeclared fail closed (false).
func (v *celObjectVal) IsSet(field ref.Val) ref.Val {
	name, ok := field.(types.String)
	if !ok {
		return types.ValOrErr(field, "no such field: %v", field)
	}
	if v.declared == nil {
		return types.False
	}
	fn := string(name)
	if _, declared := v.declared.fields[fn]; !declared {
		return types.False
	}
	raw, present := v.obj.ObjectField(fn)
	if !present || isAbsentRawValue(raw) {
		return types.False
	}
	return types.True
}

// Get implements traits.Indexer for CEL field selection.
// Present non-nil fields on a declared object type return their adapted value;
// absent, nil, undeclared fields, or objects whose type name is undeclared in
// this environment return a "no such field" error classified as
// ReasonMissingInput — never a zero value or null.
func (v *celObjectVal) Get(index ref.Val) ref.Val {
	name, ok := index.(types.String)
	if !ok {
		return types.ValOrErr(index, "no such field: %v", index)
	}
	fn := string(name)
	if v.declared == nil {
		return types.NewErr("no such field: %s", fn)
	}
	if _, declared := v.declared.fields[fn]; !declared {
		return types.NewErr("no such field: %s", fn)
	}
	raw, present := v.obj.ObjectField(fn)
	if !present || isAbsentRawValue(raw) {
		return types.NewErr("no such field: %s", fn)
	}
	return v.adapter.NativeToValue(raw)
}
