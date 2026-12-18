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
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestParseHomeStorageDoc(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    HomeStorageSettings
		wantErr bool
	}{
		{
			name: "empty object",
			raw:  `{}`,
			want: HomeStorageSettings{},
		},
		{
			name: "local backend",
			raw:  `{"homes":"local"}`,
			want: HomeStorageSettings{Homes: "local"},
		},
		{
			name: "nfs with options",
			raw:  `{"homes":"nfs","homes_options":{"leaf":"broker","stop_grace_seconds":45,"termination_wait_seconds":20,"skeleton_max_bytes":1048576}}`,
			want: HomeStorageSettings{
				Homes: "nfs",
				HomesOptions: &HomeStorageOptions{
					Leaf:                   "broker",
					StopGraceSeconds:       45,
					TerminationWaitSeconds: 20,
					SkeletonMaxBytes:       1048576,
				},
			},
		},
		{
			name: "empty homes_options normalized to nil",
			raw:  `{"homes":"","homes_options":{}}`,
			want: HomeStorageSettings{},
		},
		{
			name:    "invalid homes backend",
			raw:     `{"homes":"gcs"}`,
			wantErr: true,
		},
		{
			name:    "invalid leaf",
			raw:     `{"homes":"nfs","homes_options":{"leaf":"host"}}`,
			wantErr: true,
		},
		{
			name:    "negative stop_grace_seconds",
			raw:     `{"homes":"nfs","homes_options":{"stop_grace_seconds":-1}}`,
			wantErr: true,
		},
		{
			name:    "negative termination_wait_seconds",
			raw:     `{"homes":"nfs","homes_options":{"termination_wait_seconds":-5}}`,
			wantErr: true,
		},
		{
			name:    "negative skeleton_max_bytes",
			raw:     `{"homes":"nfs","homes_options":{"skeleton_max_bytes":-10}}`,
			wantErr: true,
		},
		{
			name:    "unknown top-level field",
			raw:     `{"homes":"nfs","pv_name":"pvc-1"}`,
			wantErr: true,
		},
		{
			name:    "unknown nested field",
			raw:     `{"homes":"nfs","homes_options":{"mount_root":"/mnt"}}`,
			wantErr: true,
		},
		{
			name:    "trailing json",
			raw:     `{}{}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseHomeStorageDoc(json.RawMessage(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseHomeStorageDoc(%s) = %+v, nil; want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseHomeStorageDoc(%s) unexpected error: %v", tc.raw, err)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("ParseHomeStorageDoc(%s) = %+v; want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestHomeStorageSettings_SchemaAndAPI(t *testing.T) {
	sec := SectionByName(HomeStorageSectionName)
	if sec == nil {
		t.Fatalf("section %q not registered", HomeStorageSectionName)
	}
	if len(sec.KoanfPaths) != 0 {
		t.Fatalf("section %q should be DB-only (no KoanfPaths), got %v", HomeStorageSectionName, sec.KoanfPaths)
	}

	// Valid document passes schema + semantic validation.
	validDoc := json.RawMessage(`{"homes":"nfs","homes_options":{"leaf":"pod","stop_grace_seconds":30,"termination_wait_seconds":15,"skeleton_max_bytes":268435456}}`)
	if errs := Validate(HomeStorageSectionName, validDoc); len(errs) != 0 {
		t.Fatalf("Validate(valid) returned errors: %v", errs)
	}

	// Invalid enum fails schema validation.
	badDoc := json.RawMessage(`{"homes":"bad"}`)
	if errs := Validate(HomeStorageSectionName, badDoc); len(errs) == 0 {
		t.Fatalf("Validate(bad) succeeded; want error")
	}

	// Empty returns nil API wire form.
	if got := (HomeStorageSettings{}).ToAPI(); got != nil {
		t.Fatalf("empty.ToAPI() = %+v; want nil", got)
	}

	// Populated converts cleanly to API wire form and triggers window warning at >= 90s.
	s := HomeStorageSettings{
		Homes: config.HomeStorageBackendNFS,
		HomesOptions: &HomeStorageOptions{
			Leaf:                   config.HomeStorageLeafBroker,
			StopGraceSeconds:       60,
			TerminationWaitSeconds: 30,
			SkeletonMaxBytes:       128 << 20,
		},
	}
	wire := s.ToAPI()
	if wire == nil || wire.Homes != "nfs" || wire.Leaf != "broker" ||
		wire.StopGraceSeconds != 60 || wire.TerminationWaitSeconds != 30 || wire.SkeletonMaxBytes != 128<<20 {
		t.Fatalf("ToAPI() = %+v", wire)
	}
	if warnings := config.HomeStorageWindowWarnings(s.ToV1HomeStorageConfig()); len(warnings) == 0 {
		t.Fatalf("expected window warning for 60+30 >= 90s")
	}
}
