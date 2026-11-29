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

package claude

import (
	"bytes"
	"encoding/json"
	"math"
)

// flexString unmarshals a JSON string and silently ignores any other valid
// JSON type (number, bool, array, object, null) so loosely typed native fields
// never turn a valid transcript line into a parse error.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	*f = flexString(s)
	return nil
}

// flexBool unmarshals a JSON boolean and silently ignores any other valid JSON
// type.
type flexBool bool

func (f *flexBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("true")) {
		*f = true
	} else if bytes.Equal(trimmed, []byte("false")) {
		*f = false
	}
	return nil
}

// flexFloat64Ptr unmarshals a finite JSON number into *float64 and ignores
// non-numeric JSON types.
type flexFloat64Ptr struct {
	val *float64
}

func (f *flexFloat64Ptr) UnmarshalJSON(data []byte) error {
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
	f.val = &v
	return nil
}

// flexInt64Ptr unmarshals an integer JSON number into *int64 and ignores
// non-integer or non-numeric JSON types.
type flexInt64Ptr struct {
	val *int64
}

func (f *flexInt64Ptr) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return nil
	}
	var v int64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return nil
	}
	f.val = &v
	return nil
}

// decodeJSONObjectIfObject decodes raw into dst only when raw is a JSON object
// (`{...}`). Non-object valid JSON values (string, array, number, bool, null)
// are ignored cleanly without returning an error.
func decodeJSONObjectIfObject(raw json.RawMessage, dst any) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	return json.Unmarshal(trimmed, dst) == nil
}

// decodeJSONArrayIfArray decodes raw into dst only when raw is a JSON array
// (`[...]`). Non-array valid JSON values are ignored cleanly.
func decodeJSONArrayIfArray(raw json.RawMessage, dst any) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	return json.Unmarshal(trimmed, dst) == nil
}
