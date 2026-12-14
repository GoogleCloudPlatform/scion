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

package versionskew

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

const maxDigestManifestBytes = 1 << 20 // 1 MiB

// digestImageKeyPattern matches a valid single-segment OCI image name
// (e.g., "scion-claude", "scion-base"). It rejects empty keys, whitespace,
// tags, digests, registry paths, and uppercase characters.
var digestImageKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// DigestManifest is the deploy-time image digest pinning manifest loaded by
// the Hub from SCION_IMAGE_DIGESTS_FILE or server.hub.image_digests_file
// (ptone/scion#6858 Phase 4).
type DigestManifest struct {
	Version string            `json:"version"`
	Digests map[string]string `json:"digests"`
}

// LoadDigestManifest reads, parses, and validates a deploy-time image digest
// manifest from path.
func LoadDigestManifest(path string) (*DigestManifest, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("image digest manifest path is empty")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open image digest manifest %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxDigestManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read image digest manifest %q: %w", path, err)
	}
	if len(data) > maxDigestManifestBytes {
		return nil, fmt.Errorf("image digest manifest %q exceeds maximum size of %d bytes", path, maxDigestManifestBytes)
	}
	m, err := ParseDigestManifest(data)
	if err != nil {
		return nil, fmt.Errorf("parse image digest manifest %q: %w", path, err)
	}
	return m, nil
}

// ParseDigestManifest unmarshals and validates a JSON image digest manifest.
func ParseDigestManifest(data []byte) (*DigestManifest, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var m DigestManifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing data after JSON object")
	}
	if err := ValidateDigestManifest(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

// ValidateDigestManifest verifies that m has at least one digest entry, that
// every image key is a valid single-segment OCI image name, and that every
// digest matches ^sha256:[0-9a-f]{64}$.
func ValidateDigestManifest(m *DigestManifest) error {
	if m == nil {
		return fmt.Errorf("image digest manifest is nil")
	}
	if len(m.Digests) == 0 {
		return fmt.Errorf("image digest manifest contains no digests")
	}
	keys := make([]string, 0, len(m.Digests))
	for k := range m.Digests {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !digestImageKeyPattern.MatchString(k) {
			return fmt.Errorf("invalid image key %q: must be a lowercase image name (^[a-z0-9][a-z0-9._-]{0,127}$)", k)
		}
		d := m.Digests[k]
		if !config.IsValidImageDigest(d) {
			return fmt.Errorf("invalid digest %q for image %q: must match ^sha256:[0-9a-f]{64}$", d, k)
		}
	}
	return nil
}

// CloneDigests returns a shallow copy of the manifest's digest map, or nil
// when m is nil or empty.
func (m *DigestManifest) CloneDigests() map[string]string {
	if m == nil || len(m.Digests) == 0 {
		return nil
	}
	return maps.Clone(m.Digests)
}
