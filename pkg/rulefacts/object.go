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

// EnvTypeName returns the canonical environment-namespaced CEL object type name
// "<envNamespace>.<Object>" (R4 Amendment A2 §A2.2).
func EnvTypeName(envNamespace, objectName string) string {
	return envNamespace + "." + objectName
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
// fields are stored; untyped nil values and typed-nil pointers, maps, and slices
// (such as (*Object)(nil), map[string]string(nil), []string(nil)) are treated as
// absent and omitted.
//
// Producer contract (RN2): an empty non-nil map or slice (e.g. map[string]string{},
// []string{}) is PRESENT (has() == true, size() == 0); a nil map or slice is
// ABSENT (has() == false, direct read yields missing_input).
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
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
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
// omitted rather than defaulted to zero values. Empty non-nil labels maps are
// present per RN2.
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

// MessageObject projects m into a typed *Object of type "<scope>.Message" (with
// nested "<scope>.Event", "<scope>.EventSource", "<scope>.EventTrigger",
// "<scope>.EventSchedule", "<scope>.EventExternal", "<scope>.Interaction", and
// "<scope>.SystemInfo" when present), respecting scope visibility and strict
// absence semantics.
func MessageObject(scope Scope, m MessageFacts, visibleEnd *End) *Object {
	return NewObject(ScopedTypeName(scope, "Message"), messageObjectFields(scope, m, visibleEnd))
}

func messageObjectFields(scope Scope, m MessageFacts, visibleEnd *End) map[string]any {
	raw := projectMessage(m, scope, visibleEnd)
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "event":
			if em, ok := v.(map[string]any); ok {
				fields[k] = eventObjectFromMap(scope, em)
			}
		case "interaction":
			if im, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "Interaction"), im)
			}
		case "system":
			if sm, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "SystemInfo"), sm)
			}
		case "reaction":
			if rm, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "Reaction"), rm)
			}
		case "addressee":
			if am, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "Addressee"), am)
			}
		default:
			fields[k] = v
		}
	}
	return fields
}

func eventObjectFromMap(scope Scope, raw map[string]any) *Object {
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "source":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "EventSource"), m)
			}
		case "trigger":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "EventTrigger"), m)
			}
		case "schedule":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "EventSchedule"), m)
			}
		case "external":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(scope, "EventExternal"), m)
			}
		default:
			fields[k] = v
		}
	}
	return NewObject(ScopedTypeName(scope, "Event"), fields)
}

// ConversationObject projects c into a typed *Object of type
// "<scope>.Conversation", respecting scope visibility (D1, A3, third-party
// participant lists) and strict absence semantics.
func ConversationObject(scope Scope, c ConversationFacts) *Object {
	return NewObject(ScopedTypeName(scope, "Conversation"), projectConversation(c, scope))
}

// MentionsObject projects m into a typed *Object of type "<scope>.Mentions",
// respecting scope visibility (third-party identity lists) and strict absence
// semantics.
func MentionsObject(scope Scope, m MentionsFacts) *Object {
	return NewObject(ScopedTypeName(scope, "Mentions"), projectMentions(m, scope))
}

// DeliveryObject projects d into a typed *Object of type "<scope>.Delivery",
// respecting scope visibility (A2 delivery.cross_project) and strict absence
// semantics.
func DeliveryObject(scope Scope, d DeliveryFacts) *Object {
	return NewObject(ScopedTypeName(scope, "Delivery"), projectDelivery(d, scope))
}

// ProjectObjects projects typed Facts into a scope-bounded CEL activation map
// whose root values are typed *Object instances matching TypeSet(scope)
// (R3 design §3.3).
//
//   - For ScopePolicyOut, ScopePolicyIn, and ScopePolicyA2A, the returned map
//     binds policy roots ("message", "mentions", "delivery", optional
//     "conversation", and visible "sender"/"recipient") matching
//     Declarations(scope, NamingPolicy).
//   - For ScopeTriggerChat, the returned map is the inner `event` map matching
//     contract v1 §3.6 and Project(f, ScopeTriggerChat): typed "message" (with
//     nested "context" carrying "mentions", "delivery", and optional
//     "conversation") and optional "actor"/"target" objects; wrap as
//     map[string]any{"event": m} when evaluating against
//     Declarations(ScopeTriggerChat, NamingTrigger).
//   - For invalid scopes, returns nil.
func ProjectObjects(f Facts, scope Scope) map[string]any {
	switch scope {
	case ScopePolicyOut:
		return projectPolicyObjects(f, scope, f.Sender)
	case ScopePolicyIn:
		return projectPolicyObjects(f, scope, f.Recipient)
	case ScopePolicyA2A:
		return projectPolicyObjects(f, scope, nil)
	case ScopeTriggerChat:
		ctxFields := map[string]any{
			"mentions": MentionsObject(ScopeTriggerChat, f.Mentions),
			"delivery": DeliveryObject(ScopeTriggerChat, f.Delivery),
		}
		if f.Conversation != nil {
			ctxFields["conversation"] = ConversationObject(ScopeTriggerChat, *f.Conversation)
		}
		msgFields := messageObjectFields(ScopeTriggerChat, f.Message, nil)
		msgFields["context"] = NewObject(ScopedTypeName(ScopeTriggerChat, "MessageContext"), ctxFields)

		out := map[string]any{
			"message": NewObject(ScopedTypeName(ScopeTriggerChat, "Message"), msgFields),
		}
		if f.Sender != nil {
			out["actor"] = EndObject(ScopeTriggerChat, *f.Sender)
		}
		if f.Recipient != nil {
			out["target"] = EndObject(ScopeTriggerChat, *f.Recipient)
		}
		return out
	default:
		return nil
	}
}

func projectPolicyObjects(f Facts, scope Scope, visibleEnd *End) map[string]any {
	vars := map[string]any{
		"message":  MessageObject(scope, f.Message, visibleEnd),
		"mentions": MentionsObject(scope, f.Mentions),
		"delivery": DeliveryObject(scope, f.Delivery),
	}
	if f.Conversation != nil {
		vars["conversation"] = ConversationObject(scope, *f.Conversation)
	}
	if (scope == ScopePolicyOut || scope == ScopePolicyA2A) && f.Sender != nil {
		vars["sender"] = EndObject(scope, *f.Sender)
	}
	if (scope == ScopePolicyIn || scope == ScopePolicyA2A) && f.Recipient != nil {
		vars["recipient"] = EndObject(scope, *f.Recipient)
	}
	return vars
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

var allSchemaRoots = []string{"message", "sender", "recipient", "conversation", "mentions", "delivery", "agent", "cause"}

// TypeSet derives per-scope declared CEL object types directly from Schema
// for all canonical scopes (policy_out, policy_in, policy_a2a, trigger_chat;
// R3 design §3.1). Every generated type is named "<scope>.<Object>" and
// contains only fields statically visible in scope (excluding content-only
// fields). For ScopeTriggerChat, trigger_chat.Message also carries the contract
// v1 §3.6 "context" field of type trigger_chat.MessageContext grouping
// conversation, mentions, and delivery. Returns nil for invalid scopes.
func TypeSet(scope Scope) []celengine.ObjectTypeDecl {
	if !scope.Valid() {
		return nil
	}
	decls := typeSetForRoots(scope, allSchemaRoots)
	if scope == ScopeTriggerChat {
		ctxTypeName := ScopedTypeName(ScopeTriggerChat, "MessageContext")
		msgTypeName := ScopedTypeName(ScopeTriggerChat, "Message")
		for i := range decls {
			if decls[i].Name == msgTypeName {
				decls[i].Fields["context"] = celengine.Object(ctxTypeName)
				break
			}
		}
		decls = append(decls, celengine.ObjectTypeDecl{
			Name: ctxTypeName,
			Fields: map[string]celengine.Type{
				"conversation": celengine.Object(ScopedTypeName(ScopeTriggerChat, "Conversation")),
				"mentions":     celengine.Object(ScopedTypeName(ScopeTriggerChat, "Mentions")),
				"delivery":     celengine.Object(ScopedTypeName(ScopeTriggerChat, "Delivery")),
			},
		})
		slices.SortFunc(decls, func(a, b celengine.ObjectTypeDecl) int {
			return cmp.Compare(a.Name, b.Name)
		})
	}
	return decls
}

func typeSetForRoots(scope Scope, roots []string) []celengine.ObjectTypeDecl {
	decls, err := typeSetForFields(scope, Schema.Fields, roots)
	if err != nil {
		panic(err)
	}
	return decls
}

func typeSetForFields(scope Scope, schemaFields []Field, roots []string) ([]celengine.ObjectTypeDecl, error) {
	if !scope.Valid() {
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
// (R3 design §3.2). For ScopeTriggerChat, it also recognizes NamingTrigger
// paths rooted at `event.` (event.message.context.*, event.message.*,
// event.actor.*, event.target.*). Plain typos that do not exist in Schema keep
// their original undefined-field wording.
func FormatCompileError(scope Scope, err error) error {
	if err == nil || !scope.Valid() {
		return err
	}
	var ce *celengine.CompileError
	if !errors.As(err, &ce) || ce.Path == "" {
		return err
	}
	lookupPath := canonicalSchemaPath(scope, ce.Path)
	if f, ok := Schema.Lookup(lookupPath); ok {
		if !f.Visible.Has(scope) || (f.Content != nil && f.Content.ContentOnly) {
			cp := *ce
			if f.Visible == ScopeBitTriggerAgent && scope != ScopeTriggerAgent {
				cp.Message = fmt.Sprintf("%s is only available on agent_lifecycle triggers (%s)", ce.Path, ScopeTriggerAgent)
			} else {
				cp.Message = fmt.Sprintf("%s is not visible in %s (%s)", ce.Path, scope, invisibleFieldReason(f, scope))
			}
			return &cp
		}
		return err
	}
	// Handle dynamic label keys under *.attributes.labels.<k> when parent is invisible.
	for _, prefix := range []string{"sender.attributes.labels.", "recipient.attributes.labels."} {
		if strings.HasPrefix(lookupPath, prefix) && len(lookupPath) > len(prefix) && !strings.Contains(lookupPath[len(prefix):], ".") {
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

// canonicalSchemaPath maps a consumer-facing CEL path (such as NamingTrigger's
// `event.message.context.conversation.*` in ScopeTriggerChat) to its canonical
// Schema path. Paths already in canonical form are returned unchanged.
func canonicalSchemaPath(scope Scope, path string) string {
	if scope != ScopeTriggerChat && scope != ScopeTriggerAgent {
		return path
	}
	switch {
	case path == "event.agent":
		return "agent"
	case strings.HasPrefix(path, "event.agent."):
		return "agent." + strings.TrimPrefix(path, "event.agent.")
	case path == "event.cause":
		return "cause"
	case strings.HasPrefix(path, "event.cause."):
		return "cause." + strings.TrimPrefix(path, "event.cause.")
	case strings.HasPrefix(path, "event.message.context.conversation."):
		return "conversation." + strings.TrimPrefix(path, "event.message.context.conversation.")
	case strings.HasPrefix(path, "event.message.context.mentions."):
		return "mentions." + strings.TrimPrefix(path, "event.message.context.mentions.")
	case strings.HasPrefix(path, "event.message.context.delivery."):
		return "delivery." + strings.TrimPrefix(path, "event.message.context.delivery.")
	case strings.HasPrefix(path, "event.message."):
		return "message." + strings.TrimPrefix(path, "event.message.")
	case strings.HasPrefix(path, "event.actor."):
		return "sender." + strings.TrimPrefix(path, "event.actor.")
	case strings.HasPrefix(path, "event.target."):
		return "recipient." + strings.TrimPrefix(path, "event.target.")
	default:
		return path
	}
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
