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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

var (
	triggerChatAllowedFieldsOnce sync.Once
	triggerChatAllowedFields     map[string]map[string]struct{}
)

func allowedFieldsForTriggerChatType(shortName string) map[string]struct{} {
	triggerChatAllowedFieldsOnce.Do(func() {
		ts := TypeSet(ScopeTriggerChat)
		m := make(map[string]map[string]struct{}, len(ts))
		for _, decl := range ts {
			fields := make(map[string]struct{}, len(decl.Fields))
			for fname := range decl.Fields {
				fields[fname] = struct{}{}
			}
			m[decl.Name] = fields
		}
		triggerChatAllowedFields = m
	})
	return triggerChatAllowedFields[ScopedTypeName(ScopeTriggerChat, shortName)]
}

func validateAllowedSnapshotFields(shortTypeName string, raw map[string]any) error {
	allowed := allowedFieldsForTriggerChatType(shortTypeName)
	for k := range raw {
		if _, ok := allowed[k]; !ok {
			return fmt.Errorf("rulefacts: unexpected field %q in %s", k, ScopedTypeName(ScopeTriggerChat, shortTypeName))
		}
	}
	return nil
}

// ErrTriggerChatSnapshotTooLarge is returned (wrapped by *SnapshotTooLargeError)
// when a serialized trigger_chat snapshot exceeds the caller-supplied maxBytes
// budget (triggers-arch O4 FINAL ruling).
var ErrTriggerChatSnapshotTooLarge = errors.New("rulefacts: trigger_chat snapshot exceeds maxBytes")

// SnapshotTooLargeError reports the serialized byte size and cap when a
// trigger_chat snapshot exceeds maxBytes. It never includes message body text.
type SnapshotTooLargeError struct {
	Size     int
	MaxBytes int
}

func (e *SnapshotTooLargeError) Error() string {
	return fmt.Sprintf("rulefacts: trigger_chat snapshot size %d exceeds maximum %d bytes", e.Size, e.MaxBytes)
}

func (e *SnapshotTooLargeError) Unwrap() error {
	return ErrTriggerChatSnapshotTooLarge
}

// MarshalTriggerChatSnapshot serializes ProjectObjects(f, ScopeTriggerChat)
// into a JSON snapshot bounded by maxBytes (when maxBytes > 0), suitable for
// persistence in trigger_events.facts ([D1]: only trigger_chat-visible fields
// are ever serialized; unprojected Facts are never persisted). Uses
// SetEscapeHTML(false) to avoid 6x HTML-entity expansion of '<', '>', '&'.
func MarshalTriggerChatSnapshot(f Facts, maxBytes int) ([]byte, error) {
	projected := ProjectObjects(f, ScopeTriggerChat)
	if len(projected) == 0 {
		return nil, errors.New("rulefacts: empty trigger_chat projection")
	}
	wire := make(map[string]any, len(projected))
	for k, v := range projected {
		if obj, ok := v.(*Object); ok && obj != nil {
			wire[k] = obj.ObjectFields()
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(wire); err != nil {
		return nil, fmt.Errorf("rulefacts: marshal trigger_chat snapshot: %w", err)
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if maxBytes > 0 && len(raw) > maxBytes {
		return nil, &SnapshotTooLargeError{Size: len(raw), MaxBytes: maxBytes}
	}
	return raw, nil
}

// ValidateTriggerChatSnapshot validates data against the ScopeTriggerChat
// schema and maxBytes cap (failing closed on any undeclared or invisible field
// at any nesting depth [D1]) and returns canonical JSON bytes for the validated
// projected snapshot.
func ValidateTriggerChatSnapshot(data []byte, maxBytes int) ([]byte, error) {
	objs, err := UnmarshalTriggerChatSnapshot(data, maxBytes)
	if err != nil {
		return nil, err
	}
	wire := make(map[string]any, len(objs))
	for k, obj := range objs {
		if obj != nil {
			wire[k] = obj.ObjectFields()
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(wire); err != nil {
		return nil, fmt.Errorf("rulefacts: marshal validated trigger_chat snapshot: %w", err)
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if maxBytes > 0 && len(raw) > maxBytes {
		return nil, &SnapshotTooLargeError{Size: len(raw), MaxBytes: maxBytes}
	}
	return raw, nil
}

// UnmarshalTriggerChatSnapshot decodes a persisted trigger_events.facts JSON
// snapshot into typed *Object values ("message", and optional "actor"/"target")
// matching TypeSet(ScopeTriggerChat). When maxBytes > 0, snapshots exceeding
// maxBytes fail closed with *SnapshotTooLargeError. Only declared fields are
// reconstructed; unknown keys at any nesting depth fail closed with an error.
func UnmarshalTriggerChatSnapshot(data []byte, maxBytes int) (map[string]*Object, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("rulefacts: empty trigger_chat snapshot")
	}
	if maxBytes > 0 && len(trimmed) > maxBytes {
		return nil, &SnapshotTooLargeError{Size: len(trimmed), MaxBytes: maxBytes}
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("rulefacts: decode trigger_chat snapshot: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("rulefacts: trailing data in trigger_chat snapshot")
	}
	if raw == nil {
		return nil, errors.New("rulefacts: null trigger_chat snapshot")
	}

	out := make(map[string]*Object, 3)
	for k, v := range raw {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("rulefacts: snapshot key %q must be an object", k)
		}
		switch k {
		case "message":
			msgObj, err := hydrateTriggerChatMessage(m)
			if err != nil {
				return nil, err
			}
			out["message"] = msgObj
		case "actor", "target":
			endObj, err := hydrateTriggerChatEnd(m)
			if err != nil {
				return nil, err
			}
			out[k] = endObj
		default:
			return nil, fmt.Errorf("rulefacts: unexpected top-level snapshot key %q", k)
		}
	}
	if _, hasMsg := out["message"]; !hasMsg {
		return nil, errors.New("rulefacts: trigger_chat snapshot missing required message object")
	}
	return out, nil
}

func hydrateTriggerChatEnd(raw map[string]any) (*Object, error) {
	if err := validateAllowedSnapshotFields("End", raw); err != nil {
		return nil, err
	}
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "created_by":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: end.created_by must be an object")
			}
			if err := validateAllowedSnapshotFields("PrincipalRef", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "PrincipalRef"), normalizeSnapshotScalarMap(m))
		case "attributes":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: end.attributes must be an object")
			}
			if err := validateAllowedSnapshotFields("EndAttributes", m); err != nil {
				return nil, err
			}
			attrFields := make(map[string]any, len(m))
			for ak, av := range m {
				if ak == "labels" {
					if lm, ok := av.(map[string]any); ok {
						labels := make(map[string]string, len(lm))
						for lk, lv := range lm {
							if s, ok := lv.(string); ok {
								labels[lk] = s
							}
						}
						attrFields[ak] = labels
					}
				} else {
					attrFields[ak] = normalizeSnapshotValue(av)
				}
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EndAttributes"), attrFields)
		default:
			fields[k] = normalizeSnapshotValue(v)
		}
	}
	return NewObject(ScopedTypeName(ScopeTriggerChat, "End"), fields), nil
}

func hydrateTriggerChatMessage(raw map[string]any) (*Object, error) {
	if err := validateAllowedSnapshotFields("Message", raw); err != nil {
		return nil, err
	}
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "created_at":
			ts, err := parseSnapshotTimestamp(v)
			if err != nil {
				return nil, fmt.Errorf("rulefacts: message.created_at: %w", err)
			}
			fields[k] = ts
		case "context":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.context must be an object")
			}
			ctxObj, err := hydrateTriggerChatMessageContext(m)
			if err != nil {
				return nil, err
			}
			fields[k] = ctxObj
		case "event":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.event must be an object")
			}
			evObj, err := hydrateTriggerChatEvent(m)
			if err != nil {
				return nil, err
			}
			fields[k] = evObj
		case "interaction":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.interaction must be an object")
			}
			if err := validateAllowedSnapshotFields("Interaction", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Interaction"), normalizeSnapshotScalarMap(m))
		case "system":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.system must be an object")
			}
			if err := validateAllowedSnapshotFields("SystemInfo", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "SystemInfo"), normalizeSnapshotScalarMap(m))
		case "reaction":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.reaction must be an object")
			}
			if err := validateAllowedSnapshotFields("Reaction", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Reaction"), normalizeSnapshotScalarMap(m))
		case "addressee":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.addressee must be an object")
			}
			if err := validateAllowedSnapshotFields("Addressee", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Addressee"), normalizeSnapshotScalarMap(m))
		default:
			fields[k] = normalizeSnapshotValue(v)
		}
	}
	return NewObject(ScopedTypeName(ScopeTriggerChat, "Message"), fields), nil
}

func hydrateTriggerChatMessageContext(raw map[string]any) (*Object, error) {
	if err := validateAllowedSnapshotFields("MessageContext", raw); err != nil {
		return nil, err
	}
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("rulefacts: message.context.%s must be an object", k)
		}
		switch k {
		case "conversation":
			if err := validateAllowedSnapshotFields("Conversation", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Conversation"), normalizeSnapshotScalarMap(m))
		case "mentions":
			if err := validateAllowedSnapshotFields("Mentions", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Mentions"), normalizeSnapshotScalarMap(m))
		case "delivery":
			if err := validateAllowedSnapshotFields("Delivery", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Delivery"), normalizeSnapshotScalarMap(m))
		}
	}
	return NewObject(ScopedTypeName(ScopeTriggerChat, "MessageContext"), fields), nil
}

func hydrateTriggerChatEvent(raw map[string]any) (*Object, error) {
	if err := validateAllowedSnapshotFields("Event", raw); err != nil {
		return nil, err
	}
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "source":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.event.source must be an object")
			}
			if err := validateAllowedSnapshotFields("EventSource", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EventSource"), normalizeSnapshotScalarMap(m))
		case "trigger":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.event.trigger must be an object")
			}
			if err := validateAllowedSnapshotFields("EventTrigger", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EventTrigger"), normalizeSnapshotScalarMap(m))
		case "schedule":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.event.schedule must be an object")
			}
			if err := validateAllowedSnapshotFields("EventSchedule", m); err != nil {
				return nil, err
			}
			sf := normalizeSnapshotScalarMap(m)
			if rawFireAt, ok := m["fire_at"]; ok {
				if ts, err := parseSnapshotTimestamp(rawFireAt); err == nil {
					sf["fire_at"] = ts
				}
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EventSchedule"), sf)
		case "external":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.event.external must be an object")
			}
			if err := validateAllowedSnapshotFields("EventExternal", m); err != nil {
				return nil, err
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EventExternal"), normalizeSnapshotScalarMap(m))
		default:
			fields[k] = normalizeSnapshotValue(v)
		}
	}
	return NewObject(ScopedTypeName(ScopeTriggerChat, "Event"), fields), nil
}

func normalizeSnapshotScalarMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeSnapshotValue(v)
	}
	return out
}

func normalizeSnapshotValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if i, err := x.Int64(); err == nil {
				return i
			}
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return s
	case []any:
		// All list fields in trigger_chat are []string.
		out := make([]string, 0, len(x))
		for _, elem := range x {
			if s, ok := elem.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return v
	}
}

func parseSnapshotTimestamp(v any) (time.Time, error) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("expected RFC3339 timestamp string, got %T", v)
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), nil
	}
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, err
	}
	return ts.UTC(), nil
}
