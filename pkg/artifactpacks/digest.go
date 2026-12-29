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

package artifactpacks

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sort"
)

// ComputeDigest computes the canonical SHA-256 content digest specified by
// design.md:
//   - canonical scion-build-pack.json bytes at key "scion-build-pack.json"
//   - exact bytes of all source/... files
//   - keys sorted bytewise
//   - SHA-256 of uint64_be(len(path)) || path || uint64_be(len(content)) || content
//   - lowercase hex output
func ComputeDigest(canonicalManifest []byte, sourceFiles map[string][]byte) string {
	paths := make([]string, 0, len(sourceFiles)+1)
	paths = append(paths, ManifestFilename)
	for p := range sourceFiles {
		if p == ManifestFilename {
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)

	h := sha256.New()
	var lenBuf [8]byte
	for _, p := range paths {
		var content []byte
		if p == ManifestFilename {
			content = canonicalManifest
		} else {
			content = sourceFiles[p]
		}
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(p)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(p))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(content)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(content)
	}
	return hex.EncodeToString(h.Sum(nil))
}
