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

package opsettings

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// HomeStorageSectionName is the name of the operational settings section
// holding the live Hub-level agent home storage override.
const HomeStorageSectionName = "home_storage"

// HomeStorageSettings holds the live Hub-level agent home storage override
// pushed per dispatch to Kubernetes Runtime Brokers via HubAgentDefaults.
// DB-only (runtime state), no settings.yaml representation. Absent row or
// empty fields inherit the broker's configured server.project_storage.homes
// and homes_options.
//
// Existing agents keep their recorded home-storage.json (no migration);
// changes apply to newly created Kubernetes agents only (with timing/skeleton
// options applied on next start for recorded NFS agents).
type HomeStorageSettings struct {
	// Homes is "" (inherit broker config), "local", or "nfs".
	Homes string `json:"homes,omitempty"`
	// HomesOptions holds optional operational knobs for NFS homes.
	HomesOptions *HomeStorageOptions `json:"homes_options,omitempty"`
}

// HomeStorageOptions holds operational knobs for persistent NFS agent homes.
// Zero/empty fields inherit the broker's settings.yaml or compiled defaults.
type HomeStorageOptions struct {
	// Leaf is "" (inherit/default "pod"), "pod", or "broker".
	Leaf string `json:"leaf,omitempty"`
	// StopGraceSeconds is the pod termination grace period in seconds (0 = inherit/default 30).
	StopGraceSeconds int `json:"stop_grace_seconds,omitempty"`
	// TerminationWaitSeconds is how long a start waits beyond grace for a previous pod (0 = inherit/default 15).
	TerminationWaitSeconds int `json:"termination_wait_seconds,omitempty"`
	// SkeletonMaxBytes caps the image home skeleton copied into a new home (0 = inherit/default 256 MiB).
	SkeletonMaxBytes int64 `json:"skeleton_max_bytes,omitempty"`
}

// IsEmpty reports whether no home storage override is configured.
func (s HomeStorageSettings) IsEmpty() bool {
	if s.Homes != "" {
		return false
	}
	if s.HomesOptions == nil {
		return true
	}
	return *s.HomesOptions == (HomeStorageOptions{})
}

// Equal reports whether s and other represent the same effective override
// (treating nil HomesOptions and an all-zero HomesOptions as equivalent).
func (s HomeStorageSettings) Equal(other HomeStorageSettings) bool {
	if s.Homes != other.Homes {
		return false
	}
	var a, b HomeStorageOptions
	if s.HomesOptions != nil {
		a = *s.HomesOptions
	}
	if other.HomesOptions != nil {
		b = *other.HomesOptions
	}
	return a == b
}

// ToV1HomeStorageConfig converts s into a config.V1HomeStorageConfig for reuse
// with config validators and HomeStorageWindowWarnings. Returns nil when empty.
func (s HomeStorageSettings) ToV1HomeStorageConfig() *config.V1HomeStorageConfig {
	if s.IsEmpty() {
		return nil
	}
	out := &config.V1HomeStorageConfig{
		Backend: s.Homes,
	}
	if o := s.HomesOptions; o != nil {
		out.Leaf = o.Leaf
		out.StopGraceSeconds = o.StopGraceSeconds
		out.TerminationWaitSeconds = o.TerminationWaitSeconds
		out.SkeletonMaxBytes = o.SkeletonMaxBytes
	}
	return out
}

// ToAPI converts s into the wire HubHomeStorageOverride form, returning nil
// when no override is configured.
func (s HomeStorageSettings) ToAPI() *api.HubHomeStorageOverride {
	if s.IsEmpty() {
		return nil
	}
	out := &api.HubHomeStorageOverride{
		Homes: s.Homes,
	}
	if o := s.HomesOptions; o != nil {
		out.Leaf = o.Leaf
		out.StopGraceSeconds = o.StopGraceSeconds
		out.TerminationWaitSeconds = o.TerminationWaitSeconds
		out.SkeletonMaxBytes = o.SkeletonMaxBytes
	}
	return out
}

// ParseHomeStorageDoc parses and validates a stored home_storage document.
// Unknown fields, invalid enum values, and negative numeric bounds are errors.
func ParseHomeStorageDoc(raw json.RawMessage) (HomeStorageSettings, error) {
	var doc HomeStorageSettings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return HomeStorageSettings{}, fmt.Errorf("home_storage settings: %w", err)
	}
	if dec.More() {
		return HomeStorageSettings{}, fmt.Errorf("home_storage settings: trailing data")
	}
	if doc.HomesOptions != nil && *doc.HomesOptions == (HomeStorageOptions{}) {
		doc.HomesOptions = nil
	}
	if cfg := doc.ToV1HomeStorageConfig(); cfg != nil {
		if err := cfg.Validate(); err != nil {
			return HomeStorageSettings{}, fmt.Errorf("home_storage settings: %w", err)
		}
	}
	return doc, nil
}

// homeStorageSchema is the hand-written JSON schema of the home_storage
// section (runtime state, no $defs in settings-v1.schema.json).
func homeStorageSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"homes": map[string]interface{}{
				"type": "string",
				"enum": []interface{}{"", config.HomeStorageBackendLocal, config.HomeStorageBackendNFS},
			},
			"homes_options": map[string]interface{}{
				"type": []interface{}{"object", "null"},
				"properties": map[string]interface{}{
					"leaf": map[string]interface{}{
						"type": "string",
						"enum": []interface{}{"", config.HomeStorageLeafPod, config.HomeStorageLeafBroker},
					},
					"stop_grace_seconds":       map[string]interface{}{"type": "integer", "minimum": 0},
					"termination_wait_seconds": map[string]interface{}{"type": "integer", "minimum": 0},
					"skeleton_max_bytes":       map[string]interface{}{"type": "integer", "minimum": 0},
				},
				"additionalProperties": false,
			},
		},
		"additionalProperties": false,
	}
}
