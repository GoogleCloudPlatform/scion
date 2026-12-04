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
	"time"
)

// MaxTriggerChatSnapshotBytes is the maximum serialized byte size of a stored
// trigger_events.facts snapshot (r4-typed-trigger-env-design.v1.md §3.4 [D1]).
const MaxTriggerChatSnapshotBytes = 16 * 1024

// MarshalTriggerChatSnapshot serializes ProjectObjects(f, ScopeTriggerChat)
// into a bounded JSON snapshot (<= MaxTriggerChatSnapshotBytes) suitable for
// persistence in trigger_events.facts ([D1]: only trigger_chat-visible fields
// are ever serialized; unprojected Facts are never persisted).
func MarshalTriggerChatSnapshot(f Facts) ([]byte, error) {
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
	raw, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("rulefacts: marshal trigger_chat snapshot: %w", err)
	}
	if len(raw) > MaxTriggerChatSnapshotBytes {
		return nil, fmt.Errorf("rulefacts: trigger_chat snapshot size %d exceeds maximum %d bytes", len(raw), MaxTriggerChatSnapshotBytes)
	}
	return raw, nil
}

// UnmarshalTriggerChatSnapshot decodes a persisted trigger_events.facts JSON
// snapshot into typed *Object values ("message", and optional "actor"/"target")
// matching TypeSet(ScopeTriggerChat). Only declared fields are reconstructed;
// unknown top-level keys or malformed JSON fail closed with an error.
func UnmarshalTriggerChatSnapshot(data []byte) (map[string]*Object, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("rulefacts: empty trigger_chat snapshot")
	}
	if len(trimmed) > MaxTriggerChatSnapshotBytes {
		return nil, fmt.Errorf("rulefacts: trigger_chat snapshot size %d exceeds maximum %d bytes", len(trimmed), MaxTriggerChatSnapshotBytes)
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
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "created_by":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: end.created_by must be an object")
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "PrincipalRef"), normalizeSnapshotScalarMap(m))
		case "attributes":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: end.attributes must be an object")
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
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Interaction"), normalizeSnapshotScalarMap(m))
		case "system":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.system must be an object")
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "SystemInfo"), normalizeSnapshotScalarMap(m))
		case "reaction":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("rulefacts: message.reaction must be an object")
			}
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Reaction"), normalizeSnapshotScalarMap(m))
		default:
			fields[k] = normalizeSnapshotValue(v)
		}
	}
	return NewObject(ScopedTypeName(ScopeTriggerChat, "Message"), fields), nil
}

func hydrateTriggerChatMessageContext(raw map[string]any) (*Object, error) {
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("rulefacts: message.context.%s must be an object", k)
		}
		switch k {
		case "conversation":
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Conversation"), normalizeSnapshotScalarMap(m))
		case "mentions":
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Mentions"), normalizeSnapshotScalarMap(m))
		case "delivery":
			fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "Delivery"), normalizeSnapshotScalarMap(m))
		}
	}
	return NewObject(ScopedTypeName(ScopeTriggerChat, "MessageContext"), fields), nil
}

func hydrateTriggerChatEvent(raw map[string]any) (*Object, error) {
	fields := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "source":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EventSource"), normalizeSnapshotScalarMap(m))
			}
		case "trigger":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EventTrigger"), normalizeSnapshotScalarMap(m))
			}
		case "schedule":
			if m, ok := v.(map[string]any); ok {
				sf := normalizeSnapshotScalarMap(m)
				if rawFireAt, ok := m["fire_at"]; ok {
					if ts, err := parseSnapshotTimestamp(rawFireAt); err == nil {
						sf["fire_at"] = ts
					}
				}
				fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EventSchedule"), sf)
			}
		case "external":
			if m, ok := v.(map[string]any); ok {
				fields[k] = NewObject(ScopedTypeName(ScopeTriggerChat, "EventExternal"), normalizeSnapshotScalarMap(m))
			}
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
