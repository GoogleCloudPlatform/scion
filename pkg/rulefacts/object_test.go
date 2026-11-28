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

package rulefacts_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

func newPolicyA2AEndEngine(t *testing.T) *celengine.Engine {
	t.Helper()
	types := rulefacts.TypeSet(rulefacts.ScopePolicyA2A)
	require.NotEmpty(t, types)

	env := celengine.Environment{
		Name:    "test_r3a_policy_a2a_end",
		Version: 1,
		Types:   types,
		Variables: []celengine.Variable{
			{Name: "sender", Type: celengine.Object(rulefacts.ScopedTypeName(rulefacts.ScopePolicyA2A, "End"))},
			{Name: "recipient", Type: celengine.Object(rulefacts.ScopedTypeName(rulefacts.ScopePolicyA2A, "End"))},
		},
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	return eng
}

func TestTypeSet_PolicyA2A_End(t *testing.T) {
	decls := rulefacts.TypeSet(rulefacts.ScopePolicyA2A)
	require.Len(t, decls, 3)

	byName := make(map[string]celengine.ObjectTypeDecl, len(decls))
	for _, d := range decls {
		assert.True(t, strings.HasPrefix(d.Name, "policy_a2a."), "every generated type must carry the <scope>. prefix, got %q", d.Name)
		byName[d.Name] = d
	}

	endDecl, ok := byName["policy_a2a.End"]
	require.True(t, ok, "expected policy_a2a.End")
	assert.Equal(t, map[string]celengine.Type{
		"kind":         celengine.String(),
		"id":           celengine.String(),
		"slug":         celengine.String(),
		"project_id":   celengine.String(),
		"created_by":   celengine.Object("policy_a2a.PrincipalRef"),
		"root_user_id": celengine.String(),
		"attributes":   celengine.Object("policy_a2a.EndAttributes"),
	}, endDecl.Fields)

	refDecl, ok := byName["policy_a2a.PrincipalRef"]
	require.True(t, ok, "expected policy_a2a.PrincipalRef")
	assert.Equal(t, map[string]celengine.Type{
		"kind": celengine.String(),
		"id":   celengine.String(),
	}, refDecl.Fields)

	attrsDecl, ok := byName["policy_a2a.EndAttributes"]
	require.True(t, ok, "expected policy_a2a.EndAttributes")
	assert.Equal(t, map[string]celengine.Type{
		"name":             celengine.String(),
		"template":         celengine.String(),
		"template_lookup":  celengine.String(),
		"template_id":      celengine.String(),
		"template_version": celengine.String(),
		"labels":           celengine.Map(celengine.String(), celengine.String()),
	}, attrsDecl.Fields)

	// R3-a scope guard: only ScopePolicyA2A is populated in the vertical slice.
	assert.Nil(t, rulefacts.TypeSet(rulefacts.ScopePolicyOut))
	assert.Nil(t, rulefacts.TypeSet(rulefacts.ScopePolicyIn))
	assert.Nil(t, rulefacts.TypeSet(rulefacts.ScopeTriggerChat))
	assert.Nil(t, rulefacts.TypeSet(rulefacts.ScopeLegacyPolicyV1))
}

func TestVerticalSlice_R3a_PolicyA2A_End(t *testing.T) {
	eng := newPolicyA2AEndEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	sender := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID:            "agent-1",
			Slug:          "dev-worker",
			Name:          "Dev Worker",
			ProjectID:     "proj-1",
			CreatedByKind: "user",
			CreatedByID:   "user-1",
			RootUserID:    "user-1",
			Labels:        map[string]string{"role": "developer"},
		},
		&rulefacts.AppliedConfigInput{
			TemplateID:   "tmpl-1",
			TemplateHash: "sha256:abc",
		},
		func() (string, rulefacts.TemplateLookupStatus) {
			return "developer", rulefacts.TemplateLookupOK
		},
	)
	recipient := rulefacts.End{
		Kind:      rulefacts.EndKindUser,
		ID:        "user-2",
		Slug:      "alice",
		ProjectID: "proj-1",
		Attributes: rulefacts.EndAttributes{
			Name: "Alice",
		},
	}

	expr := `sender.kind == "agent" && sender.id == "agent-1" && sender.slug == "dev-worker" && sender.created_by.id == "user-1" && sender.root_user_id == "user-1" && sender.attributes.template == "developer" && sender.attributes.template_lookup == "ok" && sender.attributes.labels["role"] == "developer" && has(sender.attributes.template) && !has(recipient.created_by) && !has(recipient.root_user_id) && !has(recipient.attributes.template)`
	prog, err := eng.Compile(expr, boolKind)
	require.NoError(t, err)

	res, _, err := prog.Eval(context.Background(), map[string]any{
		"sender":    rulefacts.EndObject(rulefacts.ScopePolicyA2A, sender),
		"recipient": rulefacts.EndObject(rulefacts.ScopePolicyA2A, recipient),
	})
	require.NoError(t, err)
	matched, err := res.Bool()
	require.NoError(t, err)
	assert.True(t, matched)

	// Plain typo on End fails at compile time with 400-class error.
	_, err = eng.Compile(`sender.nonexistent == "x"`, boolKind)
	require.Error(t, err)
	var ce *celengine.CompileError
	require.True(t, errors.As(err, &ce))
	assert.Equal(t, celengine.CategoryType, ce.Category)
	assert.Contains(t, ce.Message, "undefined field 'nonexistent'")
}

// TestObject_AbsentIsError_NeverZero pins R3 design §3.3 (G3 / constraint 5)
// on rulefacts.Object / EndObject: lookup failure or absent optional fields
// yield has() == false and missing_input on direct read, NEVER a zero value.
func TestObject_AbsentIsError_NeverZero(t *testing.T) {
	eng := newPolicyA2AEndEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	failedLookupEnd := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID:        "agent-2",
			Slug:      "worker-2",
			Name:      "Worker 2",
			ProjectID: "proj-1",
		},
		&rulefacts.AppliedConfigInput{TemplateID: "tmpl-2"},
		func() (string, rulefacts.TemplateLookupStatus) {
			return "", rulefacts.TemplateLookupError
		},
	)
	act := map[string]any{
		"sender": rulefacts.EndObject(rulefacts.ScopePolicyA2A, failedLookupEnd),
	}

	// has() must be false on every absent field.
	for _, expr := range []string{
		`has(sender.attributes.template)`,
		`has(sender.created_by)`,
		`has(sender.created_by) && has(sender.created_by.id)`,
		`has(sender.root_user_id)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.NoError(t, err, expr)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.False(t, b, "expected has() == false for %s", expr)
	}

	// Direct read of any absent field must return ReasonMissingInput, never "".
	for _, expr := range []string{
		`sender.attributes.template == ""`,
		`sender.created_by.id == ""`,
		`sender.root_user_id == ""`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.Error(t, err, "expected missing_input error for %s", expr)
		assert.Nil(t, res)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}
}

// TestInvisibleField_ErrorNamesScope pins R3 design §3.2 co-reviewer delta:
// when a compile error targets a path that exists in rulefacts.Schema but is
// statically invisible in the rule's scope, FormatCompileError produces
// "<path> is not visible in <scope> (<reason>)", while a plain typo keeps the
// bare undefined-field wording.
func TestInvisibleField_ErrorNamesScope(t *testing.T) {
	// Build a policy_out typed environment where message.event omits subject
	// (statically invisible in policy_out) and recipient is not declared.
	env := celengine.Environment{
		Name:    "test_policy_out_scope_errors",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{
				Name: "policy_out.Event",
				Fields: map[string]celengine.Type{
					"type": celengine.String(),
				},
			},
			{
				Name: "policy_out.Message",
				Fields: map[string]celengine.Type{
					"body":  celengine.String(),
					"event": celengine.Object("policy_out.Event"),
				},
			},
			{
				Name: "policy_out.End",
				Fields: map[string]celengine.Type{
					"id":   celengine.String(),
					"slug": celengine.String(),
				},
			},
		},
		Variables: []celengine.Variable{
			{Name: "message", Type: celengine.Object("policy_out.Message")},
			{Name: "sender", Type: celengine.Object("policy_out.End")},
		},
		Macros: celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	// 1. Statically invisible nested path in policy_out.
	_, rawErr := eng.Compile(`message.event.subject == "deploy"`, boolKind)
	require.Error(t, rawErr)
	formatted := rulefacts.FormatCompileError(rulefacts.ScopePolicyOut, rawErr)
	var ce *celengine.CompileError
	require.True(t, errors.As(formatted, &ce))
	assert.Equal(t, celengine.CategoryType, ce.Category)
	assert.GreaterOrEqual(t, ce.Line, 1)
	assert.GreaterOrEqual(t, ce.Column, 1)
	assert.Equal(t, "message.event.subject is not visible in policy_out (opposite-end/third-party rule)", ce.Message)

	// 2. Opposite-end root invisible in policy_out.
	_, rawErr = eng.Compile(`recipient.slug == "worker"`, boolKind)
	require.Error(t, rawErr)
	formatted = rulefacts.FormatCompileError(rulefacts.ScopePolicyOut, rawErr)
	require.True(t, errors.As(formatted, &ce))
	assert.Equal(t, celengine.CategoryUnknownVariable, ce.Category)
	assert.Equal(t, "recipient is not visible in policy_out (opposite-end rule)", ce.Message)

	// 3. Post-persist-only field invisible in policy_out.
	_, rawErr = eng.Compile(`message.id == "msg-1"`, boolKind)
	require.Error(t, rawErr)
	formatted = rulefacts.FormatCompileError(rulefacts.ScopePolicyOut, rawErr)
	require.True(t, errors.As(formatted, &ce))
	assert.Equal(t, "message.id is not visible in policy_out (post-persist only)", ce.Message)

	// 4. Plain typo keeps bare undefined-field wording.
	_, rawErr = eng.Compile(`sender.bogus == "x"`, boolKind)
	require.Error(t, rawErr)
	formatted = rulefacts.FormatCompileError(rulefacts.ScopePolicyOut, rawErr)
	require.True(t, errors.As(formatted, &ce))
	assert.Contains(t, ce.Message, "undefined field 'bogus'")
	assert.NotContains(t, ce.Message, "is not visible in")
}

func TestLegacyEnvsUnchanged(t *testing.T) {
	legacyVars := rulefacts.Declarations(rulefacts.ScopeLegacyPolicyV1, rulefacts.NamingLegacyPolicyV1)
	require.NotEmpty(t, legacyVars)
	for _, v := range legacyVars {
		assert.False(t, strings.HasPrefix(v.Type.String(), "object("),
			"legacy variable %q must remain frozen as map/scalar, got %s", v.Name, v.Type.String())
	}

	// R3-a must not alter R1 map-based Declarations for policy_a2a either.
	a2aVars := rulefacts.Declarations(rulefacts.ScopePolicyA2A, rulefacts.NamingPolicy)
	require.NotEmpty(t, a2aVars)
	for _, v := range a2aVars {
		assert.Equal(t, "map(string, dyn)", v.Type.String(),
			"R3-a must leave Declarations unchanged as map(string, dyn) for %q", v.Name)
	}
}

// TestObject_NilFieldIsAbsent pins R1: NewObject treats both untyped nil and
// typed-nil *Object values as absent so Has/has() return false and reads yield
// ReasonMissingInput — never null.
func TestObject_NilFieldIsAbsent(t *testing.T) {
	eng := newPolicyA2AEndEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	obj := rulefacts.NewObject("policy_a2a.End", map[string]any{
		"id":           "x",
		"root_user_id": nil,
		"created_by":   (*rulefacts.Object)(nil),
	})

	assert.False(t, obj.Has("root_user_id"))
	assert.False(t, obj.Has("created_by"))
	_, ok := obj.Get("root_user_id")
	assert.False(t, ok)
	_, ok = obj.Get("created_by")
	assert.False(t, ok)

	act := map[string]any{"sender": obj}
	for _, expr := range []string{
		`has(sender.root_user_id)`,
		`has(sender.created_by)`,
		`has(sender.created_by) && has(sender.created_by.id)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.NoError(t, err, expr)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.False(t, b, "nil field must yield has()==false for %s", expr)
	}

	for _, expr := range []string{
		`sender.root_user_id == ""`,
		`string(sender.root_user_id) == "null"`,
		`sender.created_by.id == ""`,
		`has(sender.created_by.id)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.Error(t, err, "nil field must yield missing_input for %s", expr)
		assert.Nil(t, res)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}
}

// TestObject_Immutability pins O5: nested *Object values are returned directly
// without deep-cloning, while mutating input or returned maps/slices cannot
// mutate the Object.
func TestObject_Immutability(t *testing.T) {
	labels := map[string]string{"role": "developer"}
	attrs := rulefacts.NewObject("policy_a2a.EndAttributes", map[string]any{
		"name":   "Dev Worker",
		"labels": labels,
	})
	end := rulefacts.NewObject("policy_a2a.End", map[string]any{
		"id":         "agent-1",
		"attributes": attrs,
	})

	// 1. Mutating the input map passed to NewObject must not affect the Object.
	labels["role"] = "mutated-input"
	gotAttrsAny, ok := end.Get("attributes")
	require.True(t, ok)
	gotAttrs, ok := gotAttrsAny.(*rulefacts.Object)
	require.True(t, ok)

	// 2. Get returns the same immutable *Object pointer without deep-cloning.
	gotAttrsAgain, ok := end.Get("attributes")
	require.True(t, ok)
	assert.Same(t, gotAttrs, gotAttrsAgain, "nested *Object should be returned without cloning")

	// 3. Mutating a map returned by Get must not affect the Object.
	gotLabelsAny, ok := gotAttrs.Get("labels")
	require.True(t, ok)
	gotLabels, ok := gotLabelsAny.(map[string]string)
	require.True(t, ok)
	assert.Equal(t, "developer", gotLabels["role"])
	gotLabels["role"] = "mutated-return"

	gotLabelsAgainAny, ok := gotAttrs.Get("labels")
	require.True(t, ok)
	assert.Equal(t, "developer", gotLabelsAgainAny.(map[string]string)["role"])
}

// TestTypeSet_StructuralEqualityCheck pins O7: typeSetForFields succeeds when
// two paths share a scoped type name with identical visible fields, and fails
// when two paths with the same scoped type name have conflicting field sets.
func TestTypeSet_StructuralEqualityCheck(t *testing.T) {
	// Identical definitions across sender and recipient in policy_a2a succeed.
	decls, err := rulefacts.ExportTypeSetForFields(rulefacts.ScopePolicyA2A, rulefacts.Schema.Fields, []string{"sender", "recipient"})
	require.NoError(t, err)
	require.Len(t, decls, 3)

	// Conflicting definitions for the same scoped type name must error.
	conflicting := []rulefacts.Field{
		{Path: "a", Type: rulefacts.TypeObject("Dup"), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: rulefacts.ScopeBitPolicyA2A, Since: 1},
		{Path: "a.x", Type: rulefacts.TypeString(), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: rulefacts.ScopeBitPolicyA2A, Since: 1},
		{Path: "b", Type: rulefacts.TypeObject("Dup"), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: rulefacts.ScopeBitPolicyA2A, Since: 1},
		{Path: "b.x", Type: rulefacts.TypeString(), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: rulefacts.ScopeBitPolicyA2A, Since: 1},
		{Path: "b.y", Type: rulefacts.TypeInt(), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: rulefacts.ScopeBitPolicyA2A, Since: 1},
	}
	_, err = rulefacts.ExportTypeSetForFields(rulefacts.ScopePolicyA2A, conflicting, []string{"a", "b"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicting field sets")
}

// TestDynErasure_UndeclaredRootStillCompileError pins O4 (R3 design §1 G1, §6):
// CEL dyn() erasure only affects field selects on declared roots; an undeclared
// root (recipient in policy_out, sender in policy_in) is still a compile error.
func TestDynErasure_UndeclaredRootStillCompileError(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	outEnv := celengine.Environment{
		Name:    "test_dyn_policy_out",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{Name: "policy_out.End", Fields: map[string]celengine.Type{"id": celengine.String()}},
		},
		Variables: []celengine.Variable{
			{Name: "sender", Type: celengine.Object("policy_out.End")},
		},
		Macros: celengine.MacrosStandard,
	}
	outEng, err := celengine.New(outEnv, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)

	_, err = outEng.Compile(`dyn(recipient).id == ""`, boolKind)
	require.Error(t, err)
	formatted := rulefacts.FormatCompileError(rulefacts.ScopePolicyOut, err)
	var ce *celengine.CompileError
	require.ErrorAs(t, formatted, &ce)
	assert.Equal(t, celengine.CategoryUnknownVariable, ce.Category)
	assert.Equal(t, "recipient is not visible in policy_out (opposite-end rule)", ce.Message)

	inEnv := celengine.Environment{
		Name:    "test_dyn_policy_in",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{Name: "policy_in.End", Fields: map[string]celengine.Type{"id": celengine.String()}},
		},
		Variables: []celengine.Variable{
			{Name: "recipient", Type: celengine.Object("policy_in.End")},
		},
		Macros: celengine.MacrosStandard,
	}
	inEng, err := celengine.New(inEnv, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)

	_, err = inEng.Compile(`dyn(sender).bogus == ""`, boolKind)
	require.Error(t, err)
	formatted = rulefacts.FormatCompileError(rulefacts.ScopePolicyIn, err)
	require.ErrorAs(t, formatted, &ce)
	assert.Equal(t, celengine.CategoryUnknownVariable, ce.Category)
	assert.Equal(t, "sender is not visible in policy_in (opposite-end rule)", ce.Message)
}

// TestObject_GetUndeclaredIsAbsent pins R3 design §6: Object.Get on an
// undeclared name returns (nil, false) directly.
func TestObject_GetUndeclaredIsAbsent(t *testing.T) {
	sender := rulefacts.EndObject(rulefacts.ScopePolicyA2A, rulefacts.End{
		Kind: rulefacts.EndKindAgent,
		ID:   "agent-1",
		Slug: "worker-1",
	})

	v, ok := sender.Get("bogus")
	assert.False(t, ok)
	assert.Nil(t, v)
}

// TestDynErasure_FailsClosedAtRuntime pins O4 (R3 design §1 G1, §6): when an
// author opts into dyn() or heterogeneous list erasure on a declared root,
// undeclared or scope-invisible field selects fail closed at runtime with
// missing_input (and has() returns false), never returning a value or zero value.
func TestDynErasure_FailsClosedAtRuntime(t *testing.T) {
	eng := newPolicyA2AEndEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	sender := rulefacts.EndObject(rulefacts.ScopePolicyA2A, rulefacts.End{
		Kind: rulefacts.EndKindAgent,
		ID:   "agent-1",
		Slug: "worker-1",
	})

	act := map[string]any{"sender": sender}

	// has(dyn(sender).bogus) -> false.
	prog, err := eng.Compile(`has(dyn(sender).bogus)`, boolKind)
	require.NoError(t, err)
	res, _, err := prog.Eval(context.Background(), act)
	require.NoError(t, err)
	b, err := res.Bool()
	require.NoError(t, err)
	assert.False(t, b)

	// dyn(sender).bogus == "" and [sender, 1][0].bogus == "" -> missing_input.
	for _, expr := range []string{
		`dyn(sender).bogus == ""`,
		`[sender, 1][0].bogus == ""`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.Error(t, err, expr)
		assert.Nil(t, res)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}

	// dyn(message.event).subject in policy_out -> missing_input (even if an
	// untrusted object carried an undeclared "subject" field).
	outEnv := celengine.Environment{
		Name:    "test_dyn_policy_out_event",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{Name: "policy_out.Event", Fields: map[string]celengine.Type{"type": celengine.String()}},
			{Name: "policy_out.Message", Fields: map[string]celengine.Type{"event": celengine.Object("policy_out.Event")}},
		},
		Variables: []celengine.Variable{
			{Name: "message", Type: celengine.Object("policy_out.Message")},
		},
		Macros: celengine.MacrosStandard,
	}
	outEng, err := celengine.New(outEnv, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)

	msgObj := rulefacts.NewObject("policy_out.Message", map[string]any{
		"event": rulefacts.NewObject("policy_out.Event", map[string]any{
			"type":    "trigger.fired",
			"subject": "secret-undeclared",
		}),
	})
	prog, err = outEng.Compile(`dyn(message.event).subject == ""`, boolKind)
	require.NoError(t, err)
	res, _, err = prog.Eval(context.Background(), map[string]any{"message": msgObj})
	require.Error(t, err)
	assert.Nil(t, res)
	var evalErr *celengine.EvalError
	require.ErrorAs(t, err, &evalErr)
	assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason)
}
