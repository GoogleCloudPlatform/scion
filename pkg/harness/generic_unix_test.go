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

//go:build unix

package harness

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestGenericInjectSystemPromptRefusesSymlink(t *testing.T) {
	home := t.TempDir()
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(home, ".scion")); err != nil {
		t.Fatal(err)
	}
	g := &Generic{}
	if err := g.InjectSystemPrompt(home, []byte("prompt")); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("InjectSystemPrompt err = %v; want scionfs.ErrSymlink", err)
	}
	if entries, _ := os.ReadDir(outsideDir); len(entries) != 0 {
		t.Fatalf("InjectSystemPrompt wrote into symlinked dir: %v", entries)
	}
}

func TestReadStagedAuthCandidatesRefusesSymlinkAndHardLink(t *testing.T) {
	const payload = `{"envVars":["ANTHROPIC_API_KEY"]}`

	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			inputsDir := filepath.Join(home, ".scion", "harness", "inputs")
			if err := os.MkdirAll(inputsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "auth-candidates.json")
			if err := os.WriteFile(outside, []byte(payload), 0o600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(inputsDir, "auth-candidates.json")
			if kind == "symlink" {
				if err := os.Symlink(outside, target); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Link(outside, target); err != nil {
					t.Fatal(err)
				}
			}

			_, err := readStagedAuthCandidates(home)
			want := scionfs.ErrSymlink
			if kind == "hardlink" {
				want = scionfs.ErrHardLinked
			}
			if !errors.Is(err, want) {
				t.Fatalf("readStagedAuthCandidates (%s) err = %v; want %v", kind, err, want)
			}
		})
	}
}
