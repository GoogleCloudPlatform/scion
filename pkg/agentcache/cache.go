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

// Package agentcache provides a simple cache for agent names used by shell completion.
// The cache stores agent names per project to ensure fast completions even when the
// Hub API is slow or unavailable.
package agentcache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

const (
	// cacheSubdir is the subdirectory within ~/.scion for agent name caches.
	cacheSubdir = "cache/agent-names"
)

// CacheEntry represents a cached list of agent names for a project.
type CacheEntry struct {
	// Agents is the list of agent names.
	Agents []string `json:"agents"`
	// UpdatedAt is when this cache entry was last updated.
	UpdatedAt time.Time `json:"updatedAt"`
}

// GenerateCacheKey creates a unique, filesystem-safe key for a project path.
func GenerateCacheKey(projectPath string) string {
	hash := sha256.Sum256([]byte(projectPath))
	return hex.EncodeToString(hash[:8]) // Use first 8 bytes for a shorter filename
}

func cacheOptions() scionfs.Options {
	return scionfs.Options{
		Policy: scionfs.PolicyPrivateState,
	}
}

// ReadCache reads the cached agent names for a given cache key.
// Returns nil and no error if the cache doesn't exist.
func ReadCache(cacheKey string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	dir, err := scionfs.OpenBelow(home, ".scion/"+cacheSubdir, cacheOptions())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil // Cache miss, not an error
		}
		return nil, err
	}
	defer func() { _ = dir.Close() }()

	data, err := dir.ReadFile(cacheKey + ".json")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil // Cache miss, not an error
		}
		return nil, err
	}

	var entry CacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		// Corrupted cache, treat as miss
		return nil, nil
	}

	return entry.Agents, nil
}

// WriteCache writes agent names to the cache for a given cache key.
func WriteCache(cacheKey string, agents []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	dir, err := scionfs.OpenCreate(home, ".scion/"+cacheSubdir, 0o755, cacheOptions())
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()

	entry := CacheEntry{
		Agents:    agents,
		UpdatedAt: time.Now(),
	}

	data, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}

	return dir.WriteFileAtomic(cacheKey+".json", data, 0o644)
}

// ClearCache removes all agent name caches without following symlinks.
func ClearCache() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	cacheRoot, err := scionfs.OpenBelow(home, ".scion/cache", cacheOptions())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = cacheRoot.Close() }()

	if err := cacheRoot.RemoveAll("agent-names"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
