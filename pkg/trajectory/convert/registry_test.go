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

package convert_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

type stubConverter struct {
	harness string
	pv      string
	atifVer string
}

func (s *stubConverter) Harness() string           { return s.harness }
func (s *stubConverter) ParserVersion() string     { return s.pv }
func (s *stubConverter) ATIFSchemaVersion() string { return s.atifVer }
func (s *stubConverter) Convert(_ context.Context, _ convert.Input, _ func(convert.Record) error) error {
	return nil
}

func TestRegistryMultiVersion(t *testing.T) {
	c1 := &stubConverter{harness: "test-multi", pv: "test-multi-1", atifVer: telemetrycontract.ATIFSchemaVersionV18}
	c2 := &stubConverter{harness: "test-multi", pv: "test-multi-2", atifVer: telemetrycontract.ATIFSchemaVersionV20}

	t.Cleanup(convert.RegisterTemporary(c1))
	t.Cleanup(convert.RegisterTemporary(c2))

	// Lookup with empty parserVersion returns the default ATIF-v1.8 converter.
	got, ok := convert.Lookup("test-multi", "")
	if !ok || got.ParserVersion() != "test-multi-1" {
		t.Fatalf("Lookup(test-multi, \"\") = (%v, %v), want test-multi-1", got, ok)
	}

	// Lookup with exact parserVersion returns the matching converter for both v1.8 and v2.0.
	got1, ok := convert.Lookup("test-multi", "test-multi-1")
	if !ok || got1.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV18 {
		t.Fatalf("Lookup(test-multi, test-multi-1) = (%v, %v), want ATIF-v1.8", got1, ok)
	}
	got2, ok := convert.Lookup("test-multi", "test-multi-2")
	if !ok || got2.ATIFSchemaVersion() != telemetrycontract.ATIFSchemaVersionV20 {
		t.Fatalf("Lookup(test-multi, test-multi-2) = (%v, %v), want ATIF-v2.0", got2, ok)
	}
	if _, ok := convert.Lookup("test-multi", "test-multi-99"); ok {
		t.Fatal("Lookup for unregistered parserVersion should return false")
	}

	// LookupForATIFVersion selects the converter for each schema version.
	gotV18, ok := convert.LookupForATIFVersion("test-multi", telemetrycontract.ATIFSchemaVersionV18)
	if !ok || gotV18.ParserVersion() != "test-multi-1" {
		t.Fatalf("LookupForATIFVersion(v1.8) = (%v, %v), want test-multi-1", gotV18, ok)
	}
	gotV20, ok := convert.LookupForATIFVersion("test-multi", telemetrycontract.ATIFSchemaVersionV20)
	if !ok || gotV20.ParserVersion() != "test-multi-2" {
		t.Fatalf("LookupForATIFVersion(v2.0) = (%v, %v), want test-multi-2", gotV20, ok)
	}
	gotDefault, ok := convert.LookupForATIFVersion("test-multi", "")
	if !ok || gotDefault.ParserVersion() != "test-multi-1" {
		t.Fatalf("LookupForATIFVersion(\"\") = (%v, %v), want test-multi-1", gotDefault, ok)
	}

	// SupportedParserVersionsForATIF returns only converters matching the requested version.
	v18Map := convert.SupportedParserVersionsForATIF(telemetrycontract.ATIFSchemaVersionV18)
	if !reflect.DeepEqual(v18Map["test-multi"], []string{"test-multi-1"}) {
		t.Fatalf("SupportedParserVersionsForATIF(v1.8)[test-multi] = %v, want [test-multi-1]", v18Map["test-multi"])
	}
	v20Map := convert.SupportedParserVersionsForATIF(telemetrycontract.ATIFSchemaVersionV20)
	if !reflect.DeepEqual(v20Map["test-multi"], []string{"test-multi-2"}) {
		t.Fatalf("SupportedParserVersionsForATIF(v2.0)[test-multi] = %v, want [test-multi-2]", v20Map["test-multi"])
	}
}

func TestMarshalAndValidateV2Records(t *testing.T) {
	stepLine, err := convert.MarshalRecord(convert.Record{
		Type:         convert.RecordTypeATIFV2Step,
		SessionID:    "sess-1",
		TrajectoryID: "traj-1",
		ATIFV2Step: &atifv2.Step{
			StepID:  1,
			Source:  "agent",
			Content: []atifv2.ContentPart{atifv2.TextPart("hello v2")},
		},
	})
	if err != nil {
		t.Fatalf("MarshalRecord(atif_v2_step): %v", err)
	}
	if err := convert.ValidateRecordLineV2(convert.RecordTypeATIFV2Step, stepLine, "claude", 0); err != nil {
		t.Fatalf("ValidateRecordLineV2(atif_v2_step): %v", err)
	}

	ver := "2.1.0"
	metaLine, err := convert.MarshalRecord(convert.Record{
		Type: convert.RecordTypeSessionMeta,
		SessionMetaV2: &convert.SessionMetaV2{
			SessionID:          "sess-1",
			TrajectoryID:       "traj-1",
			NativeRelativePath: ".claude/projects/-workspace/sess-1.jsonl",
			Agent: atifv2.AgentMetadata{
				Name:    "claude-code",
				Version: &ver,
			},
		},
	})
	if err != nil {
		t.Fatalf("MarshalRecord(session_meta v2): %v", err)
	}
	if err := convert.ValidateRecordLineV2(convert.RecordTypeSessionMeta, metaLine, "claude", 0); err != nil {
		t.Fatalf("ValidateRecordLineV2(session_meta v2): %v", err)
	}
}
