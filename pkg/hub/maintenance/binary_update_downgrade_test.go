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

package maintenance

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

// fakeDBSnapshotter is a DBSnapshotter that records its calls (into calls,
// when set, so they interleave with a fakeInstaller's).
type fakeDBSnapshotter struct {
	unsupported string // reason; "" = supported
	err         error
	calls       *[]string
	froms       []string
}

const fakeSnapshotDir = "/srv/scion/snapshots"

func (f *fakeDBSnapshotter) SnapshotStatus() DBSnapshotStatus {
	if f.unsupported != "" {
		return DBSnapshotStatus{Reason: f.unsupported}
	}
	return DBSnapshotStatus{Supported: true, Dir: fakeSnapshotDir}
}

func (f *fakeDBSnapshotter) Snapshot(_ context.Context, from string, _ io.Writer) (string, error) {
	if f.calls != nil {
		*f.calls = append(*f.calls, "snapshot")
	}
	f.froms = append(f.froms, from)
	if f.err != nil {
		return "", f.err
	}
	return fakeSnapshotDir + "/hub-" + snapshotVersionLabel(from) + "-20261029T070000Z.db", nil
}

// runHooked runs e with a before-restart hook and returns what it got.
func runHooked(e *BinaryUpdateExecutor, params map[string]string) (*PendingRestart, string, error) {
	var hooked *PendingRestart
	var log bytes.Buffer
	err := e.RunWithBeforeRestart(context.Background(), &log, params,
		func(_ context.Context, p PendingRestart) error {
			hooked = &p
			return nil
		})
	return hooked, log.String(), err
}

func TestBinaryUpdate_DowngradeUnsupportedDriver(t *testing.T) {
	e := NewBinaryUpdateExecutor(BinaryUpdateOptions{CurrentVersion: "nightly-20261023",
		Snapshotter: &fakeDBSnapshotter{unsupported: "PostgreSQL database"}})
	for _, params := range []map[string]string{
		{"target_version": "nightly-20261020"},
		{"target_version": "nightly-20261020", "confirm_downgrade": "nightly-20261020"},
	} {
		err := e.ValidateParams(params)
		wantCode(t, err, CodeDowngradeUnsupportedDriver)
		if !strings.Contains(err.Error(), "PostgreSQL") {
			t.Fatalf("message = %q", err)
		}
	}
	// An upgrade is not affected.
	if err := e.ValidateParams(map[string]string{"target_version": "nightly-20261024"}); err != nil {
		t.Fatal(err)
	}
	// No snapshotter at all counts as unsupported.
	wantCode(t, NewBinaryUpdateExecutor(BinaryUpdateOptions{CurrentVersion: "nightly-20261023"}).
		ValidateParams(map[string]string{"target_version": "nightly-20261020", "confirm_downgrade": "nightly-20261020"}),
		CodeDowngradeUnsupportedDriver)

}

func TestBinaryUpdate_CheckTarget(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.addRelease("nightly-20261023", "2026-10-23T04:00:00Z", "nightly-20261023")
	gh.addRelease("nightly-20261024", "2026-10-24T04:00:00Z", "nightly-20261024")
	gh.addRelease("v0.3.0-preview.4", "2026-10-22T18:00:00Z", "v0.3.0-preview.4")
	gh.addRelease("v0.3.0-preview.1", "2026-10-01T18:00:00Z", "v0.3.0-preview.1")
	inst := &fakeInstaller{}
	e := newTestExecutor(gh, inst, "nightly-20261023")
	e.snapshots = &fakeDBSnapshotter{}
	ctx := context.Background()

	tests := []struct {
		name   string
		params map[string]string
		code   string
	}{
		{"upgrade", map[string]string{"target_version": "nightly-20261024"}, ""},
		{"cross-channel older, unconfirmed", map[string]string{"target_version": "v0.3.0-preview.4"}, CodeDowngradeRequiresConfirmation},
		{"cross-channel older, confirmed", map[string]string{"target_version": "v0.3.0-preview.4", "confirm_downgrade": "v0.3.0-preview.4"}, ""},
		{"latest resolving older, unconfirmed", map[string]string{"target_version": "latest:preview"}, CodeDowngradeRequiresConfirmation},
		{"latest resolving older, confirmed", map[string]string{"target_version": "latest:preview", "confirm_downgrade": "v0.3.0-preview.4"}, ""},
		{"cross-channel below the floor", map[string]string{"target_version": "v0.3.0-preview.1", "confirm_downgrade": "v0.3.0-preview.1"}, CodeBelowDowngradeFloor},
		{"same", map[string]string{"target_version": "nightly-20261023"}, CodeAlreadyRunning},
		{"unknown param", map[string]string{"target_version": "nightly-20261024", "download_url": "x"}, CodeUnknownParam},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := e.CheckTarget(ctx, tt.params)
			if tt.code == "" {
				if err != nil {
					t.Fatalf("CheckTarget: %v", err)
				}
				return
			}
			wantCode(t, err, tt.code)
		})
	}
	if len(inst.calls) != 0 || gh.requested("/"+BinaryAssetName()) {
		t.Fatalf("CheckTarget ran the installer (%v) or downloaded", inst.calls)
	}

	t.Run("an unreachable GitHub is not a refusal", func(t *testing.T) {
		err := e.CheckTarget(ctx, map[string]string{"target_version": "nightly-20261030"})
		if err == nil {
			t.Fatal("want a lookup error")
		}
		if _, ok := IsRequestError(err); ok {
			t.Fatalf("err = %v is a request error; a lookup failure must not refuse the request", err)
		}
	})
}

func TestDowngradeDetails(t *testing.T) {
	st := DBSnapshotStatus{Supported: true, Dir: "/opt/scion/snapshots"}
	d := DowngradeDetails("nightly-20261023", "v0.3.0-preview.4", update.ClassSwitchOlder, "nightly-20261009", st)
	risks, ok := d["risks"].([]string)
	if !ok {
		t.Fatalf("risks = %#v", d["risks"])
	}
	all := strings.Join(risks, "\n")
	for _, want := range []string{
		"v0.3.0-preview.4 (preview channel) was published before the running version nightly-20261023",
		"not migrated down",
		"Harness bundles",
		"settings.yaml",
		"plugin",
		"/opt/scion/snapshots",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("risks lack %q:\n%s", want, all)
		}
	}
	if d["snapshotPath"] != "/opt/scion/snapshots" || d["current"] != "nightly-20261023" || d["class"] != "switch-older" {
		t.Fatalf("details = %#v", d)
	}
	if g := DowngradeDetails("", "nightly-20261020", update.ClassSwitchOlder, "nightly-20261009", st); g["current"] != "(git build)" {
		t.Fatalf("git build current = %v", g["current"])
	}
}

func TestUpdateBinaryParamsAllowConfirmDowngrade(t *testing.T) {
	if !slices.Contains(UpdateBinaryParams, ParamConfirmDowngrade) || ParamConfirmDowngrade != "confirm_downgrade" {
		t.Fatalf("UpdateBinaryParams = %v", UpdateBinaryParams)
	}
	if err := CheckAllowedParams(map[string]string{"target_version": "", "confirm_downgrade": ""}, UpdateBinaryParams); err != nil {
		t.Fatal(err)
	}
	wantCode(t, CheckAllowedParams(map[string]string{"target_version": "", "force": ""}, UpdateBinaryParams), CodeUnknownParam)
}
