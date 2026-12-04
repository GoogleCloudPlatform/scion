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

package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/GoogleCloudPlatform/scion/pkg/gcp/gcperrors"
)

func newTestGCSStorageForHTTPStatus(t *testing.T, statusCode int, body string) *GCSStorage {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	client, err := storage.NewClient(context.Background(),
		option.WithEndpoint(srv.URL+"/storage/v1/"),
		option.WithoutAuthentication(),
		option.WithHTTPClient(srv.Client()),
	)
	if err != nil {
		t.Fatalf("storage.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	return &GCSStorage{
		client: client,
		bucket: client.Bucket("test-exchange-bucket").Retryer(storage.WithPolicy(storage.RetryNever)),
		config: Config{Bucket: "test-exchange-bucket"},
	}
}

func TestGCSStorage_PermissionDeniedIncludesHubHint(t *testing.T) {
	const body403 = `{"error":{"code":403,"message":"hub-sa@proj.iam.gserviceaccount.com does not have storage.objects.get access","errors":[{"domain":"global","reason":"forbidden"}]}}`
	gs := newTestGCSStorageForHTTPStatus(t, http.StatusForbidden, body403)
	ctx := context.Background()

	ops := []struct {
		name string
		call func() error
	}{
		{"Download", func() error { _, _, err := gs.Download(ctx, "workspaces/a1"); return err }},
		{"GetObject", func() error { _, err := gs.GetObject(ctx, "workspaces/a1"); return err }},
		{"Exists", func() error { _, err := gs.Exists(ctx, "workspaces/a1"); return err }},
		{"Delete", func() error { return gs.Delete(ctx, "workspaces/a1") }},
		{"List", func() error { _, err := gs.List(ctx, ListOptions{Prefix: "workspaces/"}); return err }},
	}

	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			err := op.call()
			if err == nil {
				t.Fatalf("%s: expected error on 403, got nil", op.name)
			}
			var gerr *googleapi.Error
			if !errors.As(err, &gerr) || gerr.Code != http.StatusForbidden {
				t.Errorf("%s: expected wrapped *googleapi.Error 403, got %v", op.name, err)
			}
			if !gcperrors.IsPermissionDenied(err) {
				t.Errorf("%s: gcperrors.IsPermissionDenied = false for %v", op.name, err)
			}
			if !strings.Contains(err.Error(), gcperrors.HubPermissionDeniedHint()) {
				t.Errorf("%s: error missing HubPermissionDeniedHint: %q", op.name, err.Error())
			}
		})
	}
}

func TestGCSStorage_Non403OmitsHubHint(t *testing.T) {
	const body500 = `{"error":{"code":500,"message":"Backend Error","errors":[{"domain":"global","reason":"backendError"}]}}`
	gs := newTestGCSStorageForHTTPStatus(t, http.StatusInternalServerError, body500)
	ctx := context.Background()

	_, _, err := gs.Download(ctx, "workspaces/a1")
	if err == nil {
		t.Fatal("expected error on 500, got nil")
	}
	if strings.Contains(err.Error(), gcperrors.HubPermissionDeniedHint()) {
		t.Errorf("500 error must not include HubPermissionDeniedHint: %q", err.Error())
	}
}
