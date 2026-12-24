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

// Goal: Preserve read-only intent across agent and operator configuration.
// Why: Only an omitted read_only defaults to true on image mounts.
// Invariants: The Go bool remains authoritative; false must survive forwarding.
package api

import (
	"encoding/json"

	"gopkg.in/yaml.v3"
)

// Goal: Use VolumeMount's own field tags without invoking its codecs recursively.
// Why: A hand-maintained duplicate would drop future mount fields.
// Invariants: No changes to non-image encodings.
type volumeMountWire VolumeMount

// Goal: Default only omitted image read_only values, including case-folded JSON keys.
// Why: JSON null must never be interpreted as consent to a read-only mount.
// Invariants: A present false or null stays false for Validate to reject.
func (v *VolumeMount) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, (*volumeMountWire)(v)); err != nil || !v.IsOCIImage() {
		return err
	}
	var presence struct {
		ReadOnly json.RawMessage `json:"read_only"`
	}
	if err := json.Unmarshal(data, &presence); err != nil {
		return err
	}
	v.ReadOnly = presence.ReadOnly == nil || string(presence.ReadOnly) == "true"
	return nil
}

// Goal: Preserve explicit false through pre-validation JSON round trips.
// Why: omitempty would otherwise turn a writable request into a valid default.
// Invariants: Only invalid image mounts need the extra field.
func (v VolumeMount) MarshalJSON() ([]byte, error) {
	if !v.IsOCIImage() || v.ReadOnly {
		return json.Marshal(volumeMountWire(v))
	}
	return json.Marshal(struct {
		volumeMountWire
		ReadOnly bool `json:"read_only"`
	}{volumeMountWire: volumeMountWire(v)})
}

// Goal: Honor omitted image read_only in YAML, including merged mappings.
// Why: A bool alone cannot distinguish missing, null and explicit false.
// Invariants: Explicit null remains invalid even when decoding into an existing mount.
func (v *VolumeMount) UnmarshalYAML(node *yaml.Node) error {
	if err := node.Decode((*volumeMountWire)(v)); err != nil || !v.IsOCIImage() {
		return err
	}
	var fields map[string]yaml.Node
	if err := node.Decode(&fields); err != nil {
		return err
	}
	field, present := fields["read_only"]
	v.ReadOnly = !present || (field.ShortTag() != "!!null" && v.ReadOnly)
	return nil
}

// Goal: Preserve invalid writable image mounts across YAML conversion.
// Why: YAML forbids the field shadowing supported by encoding/json.
// Invariants: Valid and legacy mounts retain their ordinary YAML representation.
func (v VolumeMount) MarshalYAML() (any, error) {
	if !v.IsOCIImage() || v.ReadOnly {
		return volumeMountWire(v), nil
	}
	var node yaml.Node
	if err := node.Encode(volumeMountWire(v)); err != nil {
		return nil, err
	}
	node.Content = append(node.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "read_only"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"})
	return &node, nil
}
