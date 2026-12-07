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

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/extras/scion-chat-app/internal/identity"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestVerifyHubConnectivity_DoesNotLogSigningKey(t *testing.T) {
	signingKey := []byte("test-signing-key-material-012345")
	keyB64 := base64.StdEncoding.EncodeToString(signingKey)
	keyHex := hex.EncodeToString(signingKey)
	keyHash := sha256.Sum256(signingKey)
	wantSHA256Prefix := hex.EncodeToString(keyHash[:8])

	minter, err := identity.NewTokenMinter(signingKey)
	if err != nil {
		t.Fatalf("NewTokenMinter() error = %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"projects":[]}`))
	}))
	defer srv.Close()

	adminAuth := identity.NewMintingAuth(minter, "admin@example.com", "admin@example.com", "admin", 15*time.Minute)
	adminClient, err := hubclient.New(srv.URL, hubclient.WithAuthenticator(adminAuth))
	if err != nil {
		t.Fatalf("hubclient.New() error = %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	verifyHubConnectivity(context.Background(), logger, minter, signingKey, "admin@example.com", srv.URL, adminClient)

	logs := logBuf.String()

	for _, want := range []string{
		"hub-verify: signing key fingerprint",
		"key_len=32",
		"sha256_prefix=" + wantSHA256Prefix,
		"=== hub connectivity check: PASSED ===",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected startup connectivity logs to contain %q", want)
		}
	}

	forbidden := []struct {
		desc   string
		substr string
	}{
		{"key_b64_sample field", "key_b64_sample"},
		{"base64 key prefix (8 chars)", keyB64[:8]},
		{"base64 key prefix (12 chars)", keyB64[:12]},
		{"full base64 key", keyB64},
		{"raw key prefix", string(signingKey[:8])},
		{"full raw key", string(signingKey)},
		{"hex key prefix", keyHex[:12]},
	}
	for _, f := range forbidden {
		if strings.Contains(logs, f.substr) {
			t.Errorf("startup connectivity logs must not contain %s", f.desc)
		}
	}
}
