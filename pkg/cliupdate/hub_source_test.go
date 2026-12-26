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

package cliupdate

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHubSource_RefusesRedirects(t *testing.T) {
	t.Run("manifest 302 refused", func(t *testing.T) {
		var redirectTargetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectTargetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/api/v1/cli-releases/manifest", http.StatusFound)
		}))
		defer hub.Close()

		src := &HubSource{BaseURL: hub.URL, HTTPClient: hub.Client()}
		_, err := src.Resolve(context.Background(), ResolveRequest{GOOS: "linux", GOARCH: "amd64"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "source: hub")
		assert.Contains(t, err.Error(), "redirects are refused")
		assert.Contains(t, err.Error(), "scion update --source github")
		assert.Equal(t, int32(0), redirectTargetHits.Load(), "must never follow redirect")
	})

	t.Run("checksums and asset 302 refused", func(t *testing.T) {
		var redirectTargetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectTargetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/cli-releases/manifest":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"schema_version": 1,
					"hub_version":    "v0.12.0",
					"version":        "v0.12.0",
					"channel":        "stable",
					"origin":         "github_mirror",
					"checksums_url":  "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
					"assets": map[string]any{
						"linux/amd64": map[string]any{
							"filename": "scion-linux-amd64.tar.gz",
							"size":     100,
							"sha256":   strings.Repeat("a", 64),
							"url":      "/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
						},
					},
				})
			default:
				http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
			}
		}))
		defer hub.Close()

		src := &HubSource{BaseURL: hub.URL, HTTPClient: hub.Client()}
		rel, err := src.Resolve(context.Background(), ResolveRequest{GOOS: "linux", GOARCH: "amd64"})
		require.NoError(t, err)

		_, err = src.OpenChecksums(context.Background(), rel)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "redirects are refused")

		_, _, err = src.OpenAsset(context.Background(), rel)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "redirects are refused")
		assert.Equal(t, int32(0), redirectTargetHits.Load())
	})
}

func TestHubSource_RejectsInvalidManifestURLs(t *testing.T) {
	cases := []struct {
		name         string
		checksumsURL string
		assetURL     string
	}{
		{
			name:         "off-origin asset URL",
			checksumsURL: "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
			assetURL:     "https://evil.example.com/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
		},
		{
			name:         "off-origin checksums URL",
			checksumsURL: "https://evil.example.com/api/v1/cli-releases/v0.12.0/SHA256SUMS",
			assetURL:     "/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
		},
		{
			name:         "out-of-prefix path",
			checksumsURL: "/api/v1/other/SHA256SUMS",
			assetURL:     "/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
		},
		{
			name:         "path traversal",
			checksumsURL: "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
			assetURL:     "/api/v1/cli-releases/v0.12.0/assets/../../secret",
		},
		{
			name:         "query string in asset URL",
			checksumsURL: "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
			assetURL:     "/api/v1/cli-releases/v0.12.0/assets/linux/amd64?token=leak",
		},
		{
			name:         "userinfo in URL",
			checksumsURL: "http://user:pass@127.0.0.1/api/v1/cli-releases/v0.12.0/SHA256SUMS",
			assetURL:     "/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
		},
		{
			name:         "protocol-relative URL",
			checksumsURL: "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
			assetURL:     "//evil.example.com/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
		},
		{
			name:         "scheme change on same host",
			checksumsURL: "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
			assetURL:     "https://127.0.0.1/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
		},
		{
			name:         "wrong tag in asset URL",
			checksumsURL: "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
			assetURL:     "/api/v1/cli-releases/v0.11.0/assets/linux/amd64",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"schema_version": 1,
					"hub_version":    "v0.12.0",
					"version":        "v0.12.0",
					"channel":        "stable",
					"origin":         "github_mirror",
					"checksums_url":  tc.checksumsURL,
					"assets": map[string]any{
						"linux/amd64": map[string]any{
							"filename": "scion-linux-amd64.tar.gz",
							"size":     100,
							"sha256":   strings.Repeat("b", 64),
							"url":      tc.assetURL,
						},
					},
				})
			}))
			defer hub.Close()

			src := &HubSource{BaseURL: hub.URL, HTTPClient: hub.Client()}
			_, err := src.Resolve(context.Background(), ResolveRequest{GOOS: "linux", GOARCH: "amd64"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "source: hub")
		})
	}

	t.Run("unicode case-folding hostname rejected", func(t *testing.T) {
		for _, hostCase := range []struct {
			name string
			url  string
		}{
			{
				name: "latin small letter long s (U+017F)",
				url:  "https://hub.\u017fk.example.com/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
			},
			{
				name: "kelvin sign (U+212A)",
				url:  "https://hub.s\u212a.example.com/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
			},
		} {
			t.Run(hostCase.name, func(t *testing.T) {
				payload, err := json.Marshal(map[string]any{
					"schema_version": 1,
					"hub_version":    "v0.12.0",
					"version":        "v0.12.0",
					"channel":        "stable",
					"origin":         "github_mirror",
					"checksums_url":  "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
					"assets": map[string]any{
						"linux/amd64": map[string]any{
							"filename": "scion-linux-amd64.tar.gz",
							"size":     100,
							"sha256":   strings.Repeat("b", 64),
							"url":      hostCase.url,
						},
					},
				})
				require.NoError(t, err)

				client := &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = rec.Write(payload)
						return rec.Result(), nil
					}),
				}
				src := &HubSource{BaseURL: "https://hub.sk.example.com", HTTPClient: client}
				_, err = src.Resolve(context.Background(), ResolveRequest{GOOS: "linux", GOARCH: "amd64"})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "source: hub")
			})
		}
	})
}

func TestHubSource_NoSilentFallbackAndErrorReporting(t *testing.T) {
	t.Run("experiment_disabled fails closed", func(t *testing.T) {
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "experiment_disabled",
					"message": "hub.cli_releases is not enabled",
				},
			})
		}))
		defer hub.Close()

		src := &HubSource{BaseURL: hub.URL, HTTPClient: hub.Client()}
		_, err := src.Resolve(context.Background(), ResolveRequest{GOOS: "linux", GOARCH: "amd64"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "source: hub")
		assert.Contains(t, err.Error(), "experiment_disabled")
		assert.Contains(t, err.Error(), "scion update --source github")
	})

	t.Run("missing platform asset fails closed", func(t *testing.T) {
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 1,
				"hub_version":    "v0.12.0",
				"version":        "v0.12.0",
				"channel":        "stable",
				"origin":         "admin_upload",
				"checksums_url":  "/api/v1/cli-releases/v0.12.0/SHA256SUMS",
				"assets":         map[string]any{},
			})
		}))
		defer hub.Close()

		src := &HubSource{BaseURL: hub.URL, HTTPClient: hub.Client()}
		_, err := src.Resolve(context.Background(), ResolveRequest{GOOS: "darwin", GOARCH: "arm64"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "source: hub")
		assert.Contains(t, err.Error(), "darwin/arm64")
		assert.Contains(t, err.Error(), "scion update --source github")
	})

	t.Run("NewSource fails closed for hub and custom_url", func(t *testing.T) {
		_, err := NewSource(&EffectiveConfig{Source: SourceHub})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "source: hub")
		assert.Contains(t, err.Error(), "--source github")

		_, err = NewSource(&EffectiveConfig{Source: SourceCustomURL})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "custom_url")
	})
}

func TestHubSource_EndToEndUpdateAndDowngradeRefusal(t *testing.T) {
	makeFakeBinary := func(ver string) []byte {
		return []byte(fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  printf '{\"version\":\"%s\"}\\n'\n  exit 0\nfi\nexit 0\n", ver))
	}

	targetTag := "v0.12.1"
	goos, goarch := runtime.GOOS, runtime.GOARCH
	assetName, err := AssetNameFor(goos, goarch)
	require.NoError(t, err)

	var archiveBytes []byte
	var contentType string
	var verifier *Verifier
	if goos == "windows" {
		archiveBytes = buildZip(t, []struct {
			name string
			mode os.FileMode
			body []byte
		}{
			{
				name: BinaryNameFor(goos),
				mode: 0o755,
				body: makeFakeBinary(targetTag),
			},
		})
		contentType = "application/zip"
		verifier = &Verifier{
			SelfCheckFn: func(_ context.Context, binaryPath, expectedTag string) error {
				data, rerr := os.ReadFile(binaryPath)
				if rerr != nil {
					return rerr
				}
				if !bytes.Contains(data, []byte(expectedTag)) {
					return fmt.Errorf("binary %s missing expected tag %s", binaryPath, expectedTag)
				}
				return nil
			},
		}
	} else {
		archiveBytes = buildTarGz(t, []struct {
			hdr  tar.Header
			body []byte
		}{
			{
				hdr:  tar.Header{Name: BinaryNameFor(goos), Mode: 0o755},
				body: makeFakeBinary(targetTag),
			},
		})
		contentType = "application/gzip"
	}
	sumBytes := sha256.Sum256(archiveBytes)
	archiveSHA := hex.EncodeToString(sumBytes[:])
	sumsContent := fmt.Sprintf("%s  %s\n", archiveSHA, assetName)

	var seenAuth atomic.Value
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/v1/cli-releases/manifest":
			tag := r.URL.Query().Get("tag")
			if tag == "" {
				tag = targetTag
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 1,
				"hub_version":    tag,
				"version":        tag,
				"channel":        "stable",
				"published_at":   "2026-12-20T03:00:00Z",
				"origin":         "github_mirror",
				"checksums_url":  fmt.Sprintf("/api/v1/cli-releases/%s/SHA256SUMS", tag),
				"assets": map[string]any{
					goos + "/" + goarch: map[string]any{
						"filename": assetName,
						"size":     len(archiveBytes),
						"sha256":   archiveSHA,
						"url":      fmt.Sprintf("/api/v1/cli-releases/%s/assets/%s/%s", tag, goos, goarch),
					},
				},
			})
		case fmt.Sprintf("/api/v1/cli-releases/%s/SHA256SUMS", targetTag):
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(sumsContent))
		case fmt.Sprintf("/api/v1/cli-releases/%s/assets/%s/%s", targetTag, goos, goarch):
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	// Wrap client transport to inject a bearer token as hubclient does.
	authClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.Header.Set("Authorization", "Bearer test-hub-token")
			return hub.Client().Transport.RoundTrip(clone)
		}),
	}
	src := &HubSource{BaseURL: hub.URL, HTTPClient: authClient}

	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, BinaryNameFor(goos))
	require.NoError(t, os.WriteFile(binPath, makeFakeBinary("v0.12.0"), 0o755))
	updateDir := filepath.Join(tmpDir, "update")

	// 1. Upgrade from v0.12.0 -> v0.12.1 succeeds end-to-end.
	res, err := Run(context.Background(), UpdateOptions{
		CurrentVersion: "v0.12.0",
		Config:         &EffectiveConfig{Source: SourceHub, Channel: "stable", GitHubRepo: DefaultGitHubRepo},
		Source:         src,
		UpdateDir:      updateDir,
		TargetPath:     binPath,
		GOOS:           goos,
		GOARCH:         goarch,
		Yes:            true,
		Verifier:       verifier,
	})
	require.NoError(t, err)
	assert.True(t, res.Applied)
	assert.Equal(t, SourceHub, res.Source)
	assert.Equal(t, targetTag, res.TargetVersion)
	assert.Equal(t, archiveSHA, res.ArchiveSHA256)
	assert.Equal(t, "Bearer test-hub-token", seenAuth.Load())

	updatedBytes, err := os.ReadFile(binPath)
	require.NoError(t, err)
	assert.True(t, bytes.Contains(updatedBytes, []byte(targetTag)))

	// 2. Downgrade from v0.13.0 -> v0.12.1 MUST fail even when --yes is true.
	_, err = Run(context.Background(), UpdateOptions{
		CurrentVersion: "v0.13.0",
		Config:         &EffectiveConfig{Source: SourceHub, Channel: "stable", GitHubRepo: DefaultGitHubRepo},
		Source:         src,
		UpdateDir:      updateDir,
		TargetPath:     binPath,
		GOOS:           goos,
		GOARCH:         goarch,
		Yes:            true,
		AllowDowngrade: false,
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrDowngradeRefused), "expected ErrDowngradeRefused, got %v", err)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
