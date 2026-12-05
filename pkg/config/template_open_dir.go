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

package config

import (
	"io/fs"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
)

// OpenDir opens the template directory as an *agenthome.Home for callers
// (such as pkg/agent skill installation) that copy into an agent home.
// Every component from the trusted directory the template was found from
// down is opened without following a symbolic link.
func (t *Template) OpenDir() (*agenthome.Home, error) {
	clean := filepath.Clean(t.Path)
	if t.Path == "" || clean == "." || clean == string(filepath.Separator) {
		return nil, fs.ErrNotExist
	}
	if t.root != "" && filepath.Join(t.root, t.rel) == clean {
		return agenthome.OpenBelow(t.root, t.rel)
	}
	return agenthome.OpenBelow(filepath.Dir(clean), filepath.Base(clean))
}
