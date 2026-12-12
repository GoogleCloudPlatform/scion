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

package runtime

import (
	"errors"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestParseSbxSpec(t *testing.T) {
	args := []string{
		"run", "-d", "-i",
		"--name", "proj--agent",
		"--workdir", "/workspace",
		"-e", "A=1", "-e", "BARE",
		"-v", "/h/home:/home/scion",
		"-v", "/h/ws:/workspace",
		"-v", "/h/ws/.scion:/workspace/.scion:ro",
		"--mount", "type=tmpfs,destination=/workspace/.scion/agents",
		"--label", "scion.agent=true", "--label", "scion.run_id=r1",
		"img:tag", "sh", "-c", "tmux new-session",
	}
	spec, err := parseSbxSpec(args)
	if err != nil {
		t.Fatal(err)
	}
	want := &sbxSpec{
		Name:    "proj--agent",
		Image:   "img:tag",
		Workdir: "/workspace",
		Env:     []string{"A=1", "BARE"},
		Mounts: []sbxMount{
			{Source: "/h/home", Target: "/home/scion"},
			{Source: "/h/ws", Target: "/workspace"},
			{Source: "/h/ws/.scion", Target: "/workspace/.scion", ReadOnly: true},
		},
		Masks:   []string{"/workspace/.scion/agents"},
		Labels:  map[string]string{"scion.agent": "true", "scion.run_id": "r1"},
		Command: "tmux new-session",
	}
	if !reflect.DeepEqual(spec, want) {
		t.Errorf("parseSbxSpec =\n%+v\nwant\n%+v", spec, want)
	}
}

func TestParseSbxSpec_RefusesWhatASandboxCannotHonour(t *testing.T) {
	base := func(extra ...string) []string {
		a := []string{"run", "-d", "-i", "--name", "proj--agent"}
		a = append(a, extra...)
		return append(a, "img", "sh", "-c", "x")
	}
	cases := map[string][]string{
		"network mode":  base("--network", "host"),
		"extra host":    base("--add-host", "a:host-gateway"),
		"fuse cap":      base("--cap-add", "SYS_ADMIN"),
		"fuse device":   base("--device", "/dev/fuse"),
		"named volume":  base("-v", "myvol:/data"),
		"bind mount":    base("--mount", "type=bind,source=/a,destination=/b"),
		"unknown flag":  base("--privileged", "true"),
		"relative dest": base("-v", "/a:data"),
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseSbxSpec(args)
			if !errors.Is(err, errSbxUnsupported) {
				t.Fatalf("parseSbxSpec = %v, want errSbxUnsupported", err)
			}
			var lf *LaunchFailure
			if !errors.As(err, &lf) {
				t.Fatalf("error is not a typed launch failure: %v", err)
			}
			if name == "named volume" && lf.Code != api.LaunchCodeUnsupportedVolumeType {
				t.Errorf("named volume code = %q", lf.Code)
			}
		})
	}
}

func TestValidSbxName(t *testing.T) {
	for name, want := range map[string]bool{
		"proj--agent":            true,
		"a.b-c":                  true,
		"a":                      false,
		"default":                false,
		"-lead":                  false,
		"trail-":                 false,
		"under_score":            false,
		"a..b":                   false,
		string(make([]byte, 64)): false,
	} {
		if got := validSbxName(name); got != want {
			t.Errorf("validSbxName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestTmpfsMountTarget(t *testing.T) {
	if got, ok := tmpfsMountTarget("type=tmpfs,destination=/a/b/"); !ok || got != "/a/b" {
		t.Errorf("tmpfsMountTarget = %q, %v", got, ok)
	}
	if _, ok := tmpfsMountTarget("type=tmpfs,destination=/a,tmpfs-size=1"); ok {
		t.Error("an unknown tmpfs option must be refused")
	}
}
