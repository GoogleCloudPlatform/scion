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

package update

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

func TestCompare(t *testing.T) {
	tests := []struct {
		current, target string
		want            Class
	}{
		// nightly, by date
		{"nightly-20261023", "nightly-20261023", ClassSame},
		{"nightly-20261022", "nightly-20261023", ClassUpgrade},
		{"nightly-20261023", "nightly-20261022", ClassDowngrade},
		{"nightly-20260930", "nightly-20261001", ClassUpgrade}, // month boundary
		{"nightly-20261231", "nightly-20270101", ClassUpgrade}, // year boundary
		// same-day suffix: string order would call ".1" older than ".10"
		// and "nightly-20261023.1" newer than "nightly-20261024".
		{"nightly-20261023", "nightly-20261023.1", ClassUpgrade},
		{"nightly-20261023.2", "nightly-20261023.10", ClassUpgrade},
		{"nightly-20261023.1", "nightly-20261024", ClassUpgrade},
		{"nightly-20261023.1", "nightly-20261023", ClassDowngrade},
		// preview / stable, semver
		{"v0.3.0-preview.3", "v0.3.0-preview.4", ClassUpgrade},
		{"v0.3.0-preview.4", "v0.3.0-preview.3", ClassDowngrade},
		{"v0.3.0-preview.4", "v0.3.0-preview.4", ClassSame},
		{"v0.3.0-preview.9", "v0.3.0-preview.10", ClassUpgrade},
		{"v1.0.0", "v1.1.0", ClassUpgrade},
		{"v1.1.0", "v1.0.0", ClassDowngrade},
		{"1.0.0", "v1.0.0", ClassSame},
		// cross-channel with a nightly on both sides is impossible; with a
		// preview/stable side there is no date in the string.
		{"nightly-20261023", "v0.3.0-preview.4", ClassUnknown},
		{"v0.3.0-preview.4", "nightly-20261023", ClassUnknown},
		{"v0.3.0-preview.4", "v1.0.0", ClassUnknown},
		// git build (no version) without a date
		{"", "nightly-20261023", ClassUnknown},
		// invalid targets
		{"nightly-20261023", "", ClassUnknown},
		{"nightly-20261023", "dev", ClassUnknown},
		{"nightly-20261023", "nightly-latest", ClassUnknown},
		{"nightly-20261023", "nightly-20261399", ClassUnknown},
		{"nightly-20261023", "nightly-../../x", ClassUnknown},
		{"v1.0.0", "v1.0.1+build", ClassUnknown},
	}
	for _, tt := range tests {
		if got := Compare(tt.current, tt.target); got != tt.want {
			t.Errorf("Compare(%q, %q) = %q, want %q", tt.current, tt.target, got, tt.want)
		}
	}
}

func TestCompareRefs_CrossChannelByDate(t *testing.T) {
	day := func(s string) time.Time {
		d, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	tests := []struct {
		name            string
		current, target Ref
		want            Class
	}{
		{
			name:    "nightly to newer preview",
			current: Ref{Version: "nightly-20261020", Date: day("2026-10-20T04:00:00Z")},
			target:  Ref{Version: "v0.3.0-preview.4", Date: day("2026-10-22T18:00:00Z")},
			want:    ClassSwitchNewer,
		},
		{
			name:    "nightly to older preview",
			current: Ref{Version: "nightly-20261023", Date: day("2026-10-23T04:00:00Z")},
			target:  Ref{Version: "v0.3.0-preview.4", Date: day("2026-10-22T18:00:00Z")},
			want:    ClassSwitchOlder,
		},
		{
			name:    "nightly tag date used when no publish date",
			current: Ref{Version: "nightly-20261023"},
			target:  Ref{Version: "v0.3.0-preview.4", Date: day("2026-10-24T01:00:00Z")},
			want:    ClassSwitchNewer,
		},
		{
			name:    "preview to nightly by tag date",
			current: Ref{Version: "v0.3.0-preview.4", Date: day("2026-10-22T18:00:00Z")},
			target:  Ref{Version: "nightly-20261024"},
			want:    ClassSwitchNewer,
		},
		{
			name:    "same publish instant is not newer",
			current: Ref{Version: "v0.3.0-preview.4", Date: day("2026-10-22T18:00:00Z")},
			target:  Ref{Version: "v1.0.0", Date: day("2026-10-22T18:00:00Z")},
			want:    ClassSwitchOlder,
		},
		{
			name:    "git build with build time",
			current: Ref{Version: "", Date: day("2026-10-21T00:00:00Z")},
			target:  Ref{Version: "nightly-20261023"},
			want:    ClassSwitchNewer,
		},
		{
			name:    "git build newer than target",
			current: Ref{Version: "", Date: day("2026-10-25T00:00:00Z")},
			target:  Ref{Version: "nightly-20261023"},
			want:    ClassSwitchOlder,
		},
		{
			name:    "same channel ignores dates",
			current: Ref{Version: "nightly-20261022", Date: day("2027-01-01T00:00:00Z")},
			target:  Ref{Version: "nightly-20261023", Date: day("2026-01-01T00:00:00Z")},
			want:    ClassUpgrade,
		},
		{
			name:    "missing target date",
			current: Ref{Version: "nightly-20261023"},
			target:  Ref{Version: "v0.3.0-preview.4"},
			want:    ClassUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CompareRefs(tt.current, tt.target); got != tt.want {
				t.Fatalf("CompareRefs = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClassIsDowngrade(t *testing.T) {
	for c, want := range map[Class]bool{
		ClassSame: false, ClassUpgrade: false, ClassSwitchNewer: false,
		ClassSwitchOlder: true, ClassDowngrade: true, ClassUnknown: false,
	} {
		if got := c.IsDowngrade(); got != want {
			t.Errorf("%q.IsDowngrade() = %v, want %v", c, got, want)
		}
	}
}

func TestIsReleaseTag(t *testing.T) {
	for tag, want := range map[string]bool{
		"nightly-20261023":   true,
		"nightly-20261023.1": true,
		"v0.3.0-preview.4":   true,
		"v1.0.0":             true,
		"1.0.0":              true,
		"":                   false,
		"dev":                false,
		"latest":             false,
		"nightly-2026102":    false,
		"nightly-20261023/x": false,
		"v1.0.0+meta":        false,
		"v1.0.0/../x":        false,
	} {
		if got := IsReleaseTag(tag); got != want {
			t.Errorf("IsReleaseTag(%q) = %v, want %v", tag, got, want)
		}
	}
}

func TestBelowFloor(t *testing.T) {
	const floor = "nightly-20261009"
	day := func(s string) time.Time {
		d, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	tests := []struct {
		name         string
		floor        string
		target       Ref
		below, known bool
	}{
		{"the floor itself", floor, Ref{Version: floor}, false, true},
		{"newer nightly", floor, Ref{Version: "nightly-20261010"}, false, true},
		{"older nightly", floor, Ref{Version: "nightly-20261008"}, true, true},
		{"same-day rebuild", floor, Ref{Version: "nightly-20261009.1"}, false, true},
		{"preview published after the floor", floor, Ref{Version: "v0.3.0-preview.4", Date: day("2026-10-22T10:00:00Z")}, false, true},
		{"preview published same day as nightly floor", "nightly-20261111", Ref{Version: "v0.4.0-preview.1", Date: day("2026-11-11T14:46:17Z")}, false, true},
		{"preview published before overshot nightly floor", "nightly-20261112", Ref{Version: "v0.4.0-preview.1", Date: day("2026-11-11T14:46:17Z")}, true, true},
		{"preview published before the floor", floor, Ref{Version: "v0.3.0-preview.1", Date: day("2026-10-01T10:00:00Z")}, true, true},
		{"preview without a date", floor, Ref{Version: "v0.3.0-preview.4"}, false, false},
		{"non-nightly floor against nightly target is unknown", "v0.4.0-preview.1", Ref{Version: "nightly-20261112"}, false, false},
		{"not a release tag", floor, Ref{Version: "dev"}, false, false},
		{"no floor", "", Ref{Version: "nightly-20200101"}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			below, known := BelowFloor(tt.floor, tt.target)
			if below != tt.below || known != tt.known {
				t.Fatalf("BelowFloor(%q, %+v) = %v, %v; want %v, %v", tt.floor, tt.target, below, known, tt.below, tt.known)
			}
		})
	}
}

// TestDowngradeFloorIsReleaseTag pins that the floor is a nightly release tag
// the comparison understands across every channel: a malformed floor or a
// non-nightly floor (which carries no embedded date) would make cross-channel
// targets "unknown" and so refused.
func TestDowngradeFloorIsReleaseTag(t *testing.T) {
	if !IsReleaseTag(version.DowngradeFloor) {
		t.Fatalf("version.DowngradeFloor %q is not a release tag", version.DowngradeFloor)
	}
	if _, _, ok := ParseNightly(version.DowngradeFloor); !ok {
		t.Fatalf("version.DowngradeFloor %q must be a nightly-YYYYMMDD tag so cross-channel BelowFloor comparisons have a floor date", version.DowngradeFloor)
	}
	if below, known := BelowFloor(version.DowngradeFloor, Ref{Version: version.DowngradeFloor}); below || !known {
		t.Fatalf("the floor must not be below itself: below=%v known=%v", below, known)
	}
}

// TestBelowFloor_CurrentFloorAgainstReleases checks the shipped
// version.DowngradeFloor against real release-catalog entries so a nightly
// floor is not dated later than the earliest preview or nightly release that
// contains the guarded migrations.
func TestBelowFloor_CurrentFloorAgainstReleases(t *testing.T) {
	day := func(s string) time.Time {
		d, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	tests := []struct {
		name         string
		target       Ref
		below, known bool
	}{
		{"nightly-20261226 contains guarded migrations", Ref{Version: "nightly-20261226", Date: day("2026-12-26T03:03:00Z")}, false, true},
		{"nightly-20261225 predates guarded migrations", Ref{Version: "nightly-20261225", Date: day("2026-12-25T03:03:00Z")}, true, true},
		{"nightly-20261222 predates guarded migrations", Ref{Version: "nightly-20261222", Date: day("2026-12-22T03:03:00Z")}, true, true},
		{"nightly-20261221 predates guarded migrations", Ref{Version: "nightly-20261221", Date: day("2026-12-21T03:03:00Z")}, true, true},
		{"nightly-20261220 predates guarded migrations", Ref{Version: "nightly-20261220", Date: day("2026-12-20T03:03:00Z")}, true, true},
		{"nightly-20261219 predates guarded migrations", Ref{Version: "nightly-20261219", Date: day("2026-12-19T03:03:00Z")}, true, true},
		{"nightly-20261214 predates guarded migrations", Ref{Version: "nightly-20261214", Date: day("2026-12-14T03:03:00Z")}, true, true},
		{"nightly-20261213 predates guarded migrations", Ref{Version: "nightly-20261213", Date: day("2026-12-13T03:03:00Z")}, true, true},
		{"nightly-20261207 predates guarded migrations", Ref{Version: "nightly-20261207", Date: day("2026-12-07T03:03:00Z")}, true, true},
		{"nightly-20261206 predates guarded migrations", Ref{Version: "nightly-20261206", Date: day("2026-12-06T03:03:00Z")}, true, true},
		{"nightly-20261205 predates guarded migrations", Ref{Version: "nightly-20261205", Date: day("2026-12-05T03:03:00Z")}, true, true},
		{"nightly-20261204 predates guarded migrations", Ref{Version: "nightly-20261204", Date: day("2026-12-04T03:03:00Z")}, true, true},
		{"nightly-20261203 predates guarded migrations", Ref{Version: "nightly-20261203", Date: day("2026-12-03T03:03:00Z")}, true, true},
		{"nightly-20261202 predates guarded migrations", Ref{Version: "nightly-20261202", Date: day("2026-12-02T03:03:00Z")}, true, true},
		{"nightly-20261201 predates guarded migrations", Ref{Version: "nightly-20261201", Date: day("2026-12-01T03:03:00Z")}, true, true},
		{"nightly-20261130 predates guarded migrations", Ref{Version: "nightly-20261130", Date: day("2026-11-30T03:03:00Z")}, true, true},
		{"nightly-20261129 predates guarded migrations", Ref{Version: "nightly-20261129", Date: day("2026-11-29T03:03:00Z")}, true, true},
		{"nightly-20261128 predates guarded migrations", Ref{Version: "nightly-20261128", Date: day("2026-11-28T03:03:00Z")}, true, true},
		{"nightly-20261127 predates guarded migrations", Ref{Version: "nightly-20261127", Date: day("2026-11-27T03:03:00Z")}, true, true},
		{"nightly-20261126 predates guarded migrations", Ref{Version: "nightly-20261126", Date: day("2026-11-26T03:03:00Z")}, true, true},
		{"nightly-20261125 predates guarded migrations", Ref{Version: "nightly-20261125", Date: day("2026-11-25T03:17:06Z")}, true, true},
		{"nightly-20261124 predates guarded migrations", Ref{Version: "nightly-20261124", Date: day("2026-11-24T03:03:00Z")}, true, true},
		{"nightly-20261123 predates guarded migrations", Ref{Version: "nightly-20261123", Date: day("2026-11-23T03:17:06Z")}, true, true},
		{"v0.4.0-preview.3 predates guarded migrations", Ref{Version: "v0.4.0-preview.3", Date: day("2026-11-20T15:18:38Z")}, true, true},
		{"nightly-20261120 predates guarded migrations", Ref{Version: "nightly-20261120", Date: day("2026-11-20T03:17:06Z")}, true, true},
		{"v0.4.0-preview.2 predates guarded migrations", Ref{Version: "v0.4.0-preview.2", Date: day("2026-11-13T15:17:33Z")}, true, true},
		{"v0.4.0-preview.1 predates guarded migrations", Ref{Version: "v0.4.0-preview.1", Date: day("2026-11-11T14:46:17Z")}, true, true},
		{"nightly-20261119 predates guarded migrations", Ref{Version: "nightly-20261119", Date: day("2026-11-19T03:17:18Z")}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			below, known := BelowFloor(version.DowngradeFloor, tt.target)
			if below != tt.below || known != tt.known {
				t.Fatalf("BelowFloor(%q, %+v) = %v, %v; want %v, %v", version.DowngradeFloor, tt.target, below, known, tt.below, tt.known)
			}
		})
	}
}
