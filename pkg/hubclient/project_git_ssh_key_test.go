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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProjectGitSSHKeyClient(t *testing.T) {
	var lastMethod, lastPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/git/ssh-key":
			_ = json.NewEncoder(w).Encode(ProjectGitSSHKey{
				ProjectID:   "proj-1",
				PublicKey:   "ssh-ed25519 AAAA",
				Fingerprint: "SHA256:abc",
				KeyType:     "ssh-ed25519",
				Version:     1,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/git/ssh-key":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(ProjectGitSSHKey{
				ProjectID:   "proj-1",
				PublicKey:   "ssh-ed25519 AAAA",
				Fingerprint: "SHA256:abc",
				KeyType:     "ssh-ed25519",
				Version:     1,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/git/ssh-key":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/git/ssh-known-hosts":
			_ = json.NewEncoder(w).Encode(ProjectGitSSHKnownHosts{
				ProjectID:        "proj-1",
				Version:          2,
				KnownHosts:       "git.example.com ssh-ed25519 AAAA",
				KnownHostsSource: "pinned",
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/projects/proj-1/git/ssh-known-hosts":
			_ = json.NewEncoder(w).Encode(ProjectGitSSHKnownHosts{
				ProjectID:        "proj-1",
				Version:          2,
				KnownHosts:       "git.example.com ssh-ed25519 AAAA",
				KnownHostsSource: "pinned",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/git/ssh-known-hosts/scan":
			_ = json.NewEncoder(w).Encode(ScanProjectGitSSHKnownHostsResponse{
				Host:       "git.example.com",
				Port:       22,
				KnownHosts: "git.example.com ssh-ed25519 AAAA",
				Keys: []ScannedSSHHostKey{{
					KeyType:        "ssh-ed25519",
					Fingerprint:    "SHA256:hostfp",
					PublicKey:      "ssh-ed25519 AAAA",
					KnownHostsLine: "git.example.com ssh-ed25519 AAAA",
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	got, err := c.Projects().PutGitSSHKey(ctx, "proj-1", &PutProjectGitSSHKeyRequest{Generate: true})
	if err != nil || got.Version != 1 || lastMethod != http.MethodPut {
		t.Fatalf("PutGitSSHKey: got=%+v err=%v method=%s", got, err, lastMethod)
	}
	got, err = c.Projects().GetGitSSHKey(ctx, "proj-1")
	if err != nil || got.Fingerprint != "SHA256:abc" || lastMethod != http.MethodGet {
		t.Fatalf("GetGitSSHKey: got=%+v err=%v", got, err)
	}
	scan, err := c.Projects().ScanGitSSHKnownHosts(ctx, "proj-1", &ScanProjectGitSSHKnownHostsRequest{Host: "git.example.com", Port: 22})
	if err != nil || len(scan.Keys) != 1 || lastPath != "/api/v1/projects/proj-1/git/ssh-known-hosts/scan" {
		t.Fatalf("ScanGitSSHKnownHosts: scan=%+v err=%v path=%s", scan, err, lastPath)
	}
	kh, err := c.Projects().PutGitSSHKnownHosts(ctx, "proj-1", &PutProjectGitSSHKnownHostsRequest{
		KnownHosts:      scan.KnownHosts,
		Source:          "scanned",
		ExpectedVersion: 1,
	})
	if err != nil || kh.Version != 2 {
		t.Fatalf("PutGitSSHKnownHosts: kh=%+v err=%v", kh, err)
	}
	kh, err = c.Projects().GetGitSSHKnownHosts(ctx, "proj-1")
	if err != nil || kh.KnownHostsSource != "pinned" {
		t.Fatalf("GetGitSSHKnownHosts: kh=%+v err=%v", kh, err)
	}
	if err := c.Projects().DeleteGitSSHKey(ctx, "proj-1"); err != nil {
		t.Fatalf("DeleteGitSSHKey: %v", err)
	}
}
