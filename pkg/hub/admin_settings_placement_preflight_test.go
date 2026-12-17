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

package hub

import (
	"context"
	"strings"
	"testing"
)

// The server-config GET carries the placement pre-upgrade report of the
// stored runtimes and profiles: counts per category and the sections to
// A PUT that sends the read-only report back (an echo of a GET body) has
// it dropped: the report is never a setting and never refuses the save.
func TestPlacementPreflightEchoIsDropped(t *testing.T) {
	tempSettingsHome(t)
	srv, _, ops := newTestDBServer(t)
	rr := putServerConfigDB(t, srv, ops, `{"default_model": "m1", "placement_preflight": {"settings_counts": {"settings_malformed_placement": 3}, "agents_scanned": 9}}`)
	if rr.Code != 200 {
		t.Fatalf("echo with the report: %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "placement_preflight") {
		t.Fatalf("the report is reported as a saved or rejected key: %s", rr.Body.String())
	}
	if got := dropTopLevelMember([]byte(`{"Placement_Preflight": {}, "a": 1}`), placementPreflightKey); string(got) != `{"a":1}` {
		t.Fatalf("drop = %s", got)
	}
}

// A failure anywhere in the report never fails the GET: the report then
// says both halves are incomplete.
func TestPlacementPreflightFailureIsIncomplete(t *testing.T) {
	srv := &Server{}
	view := srv.placementPreflight(context.Background(), nil)
	if view == nil || !view.SettingsIncomplete || !view.AgentRecordsUnreadable {
		t.Fatalf("view = %+v", view)
	}
}

// Without operational settings or a store the report and its inputs fail
// closed by an explicit check: configured runtimes are unknown (nil, every
// entry counts), and the co-located agent rows cannot be listed.
func TestPlacementPreflightNilInputsFailClosed(t *testing.T) {
	if placementConfiguredRuntimes(nil) != nil {
		t.Fatal("nil operational settings must give unknown configured runtimes")
	}
	srv := &Server{}
	if _, _, err := srv.colocatedAgentRows(context.Background(), "broker-1"); err == nil {
		t.Fatal("no store must be an error, not an empty listing")
	}
}
