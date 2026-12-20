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

package avatars

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

//go:embed pocket_bots_manifest.json
var pocketBotsManifestRaw []byte

var (
	builtinPocketBotsOnce      sync.Once
	builtinPocketBotsManifest  *api.AvatarPackManifest
	builtinPocketBotsCanonical []byte
	builtinPocketBotsHash      string
)

func loadBuiltinPocketBots() {
	builtinPocketBotsOnce.Do(func() {
		m, canonical, hash, issues := ParseAndValidateManifest(pocketBotsManifestRaw, ValidateManifestOptions{
			AllowBuiltinPackID: true,
		})
		if len(issues) > 0 || m == nil {
			panic(fmt.Sprintf("avatars: embedded pocket_bots_manifest.json failed validation: %+v", issues))
		}
		builtinPocketBotsManifest = m
		builtinPocketBotsCanonical = canonical
		builtinPocketBotsHash = hash
	})
}

// BuiltinPocketBotsManifest returns a deep copy of the built-in Pocket Bots
// declarative manifest so callers can export or inspect it safely.
func BuiltinPocketBotsManifest() *api.AvatarPackManifest {
	loadBuiltinPocketBots()
	var cp api.AvatarPackManifest
	_ = json.Unmarshal(builtinPocketBotsCanonical, &cp)
	return &cp
}

// BuiltinPocketBotsCanonicalJSON returns the canonical JSON bytes and SHA-256
// hash of the built-in Pocket Bots manifest.
func BuiltinPocketBotsCanonicalJSON() ([]byte, string) {
	loadBuiltinPocketBots()
	out := make([]byte, len(builtinPocketBotsCanonical))
	copy(out, builtinPocketBotsCanonical)
	return out, builtinPocketBotsHash
}
