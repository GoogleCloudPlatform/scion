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

package kit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
)

// FlexString unmarshals a JSON string and silently ignores any other valid
// JSON type (number, bool, array, object, null) so loosely typed native fields
// never turn a valid transcript line into a parse error.
type FlexString string

// UnmarshalJSON implements json.Unmarshaler.
func (f *FlexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	*f = FlexString(s)
	return nil
}

// FlexBool unmarshals a JSON boolean and silently ignores any other valid JSON
// type (string, number, array, object, null).
type FlexBool bool

// UnmarshalJSON implements json.Unmarshaler.
func (f *FlexBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("true")) {
		*f = true
	} else if bytes.Equal(trimmed, []byte("false")) {
		*f = false
	}
	return nil
}

// FlexFloat64Ptr unmarshals a finite JSON number into Val (*float64) and
// silently ignores non-numeric or non-finite JSON values.
type FlexFloat64Ptr struct {
	Val *float64
}

// UnmarshalJSON implements json.Unmarshaler.
func (f *FlexFloat64Ptr) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return nil
	}
	var v float64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return nil
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	f.Val = &v
	return nil
}

// FlexInt64Ptr unmarshals an integer JSON number into Val (*int64) and
// silently ignores non-integer or non-numeric JSON values.
type FlexInt64Ptr struct {
	Val *int64
}

// UnmarshalJSON implements json.Unmarshaler.
func (f *FlexInt64Ptr) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return nil
	}
	var v int64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return nil
	}
	f.Val = &v
	return nil
}

// DecodeJSONObjectIfObject decodes raw into dst only when raw is a JSON object
// (`{...}`). Non-object valid JSON values (string, array, number, bool, null)
// are ignored cleanly without returning an error.
func DecodeJSONObjectIfObject(raw json.RawMessage, dst any) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	return json.Unmarshal(trimmed, dst) == nil
}

// DecodeJSONArrayIfArray decodes raw into dst only when raw is a JSON array
// (`[...]`). Non-array valid JSON values are ignored cleanly.
func DecodeJSONArrayIfArray(raw json.RawMessage, dst any) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	return json.Unmarshal(trimmed, dst) == nil
}

// HasNonNullJSON reports whether raw contains a JSON value other than empty,
// null, empty string (""), or false.
func HasNonNullJSON(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && !bytes.Equal(t, []byte("null")) && !bytes.Equal(t, []byte(`""`)) && !bytes.Equal(t, []byte("false"))
}

// StringField returns m[key] as a string, or "" if missing or non-string.
func StringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// StringifyValue returns v directly if it is a string, or its compact JSON
// encoding otherwise.
func StringifyValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
