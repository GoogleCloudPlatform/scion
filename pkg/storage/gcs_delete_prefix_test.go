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
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// deletePrefixResult runs DeletePrefix with a deadline so a regression to the
// old endless loop fails the test instead of hanging it (and eating memory).
func deletePrefixResult(t *testing.T, gs *GCSStorage, prefix string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- gs.DeletePrefix(ctx, prefix) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatal("DeletePrefix did not return within 10s: listing error is being retried forever")
		return nil
	}
}

// A failed object listing must end DeletePrefix with that error. A GCS
// ObjectIterator repeats its error from every later Next call, so continuing
// the loop never terminated and grew memory without bound (hub OOM on agent
// delete when the bucket answered 401/403).
func TestGCSStorage_DeletePrefixStopsOnListError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"401", http.StatusUnauthorized, `{"error":{"code":401,"message":"Invalid Credentials","errors":[{"domain":"global","reason":"authError"}]}}`},
		{"403", http.StatusForbidden, `{"error":{"code":403,"message":"hub-sa does not have storage.objects.list access","errors":[{"domain":"global","reason":"forbidden"}]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gs := newTestGCSStorageForHTTPStatus(t, tc.status, tc.body)
			err := deletePrefixResult(t, gs, "hubs/h/projects/p/workspaces/a1/")
			if err == nil {
				t.Fatal("expected an error when listing fails, got nil")
			}
			var gerr *googleapi.Error
			if !errors.As(err, &gerr) || gerr.Code != tc.status {
				t.Fatalf("expected wrapped googleapi.Error %d, got %v", tc.status, err)
			}
			if n := strings.Count(err.Error(), "Invalid Credentials") + strings.Count(err.Error(), "does not have"); n > 2 {
				t.Fatalf("listing error repeated %d times; DeletePrefix should stop at the first one: %v", n, err)
			}
		})
	}
}

// Objects listed before a later page fails are still deleted, and the
// listing error is returned once.
func TestGCSStorage_DeletePrefixDeletesThenStopsOnLaterPageError(t *testing.T) {
	var lists, deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/o"):
			if lists.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"kind":"storage#objects","nextPageToken":"p2","items":[{"kind":"storage#object","name":"workspaces/a1/f1","bucket":"test-exchange-bucket"}]}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"forbidden","errors":[{"domain":"global","reason":"forbidden"}]}}`))
		case r.Method == http.MethodDelete:
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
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
	gs := &GCSStorage{
		client: client,
		bucket: client.Bucket("test-exchange-bucket").Retryer(storage.WithPolicy(storage.RetryNever)),
		config: Config{Bucket: "test-exchange-bucket"},
	}

	err = deletePrefixResult(t, gs, "workspaces/a1/")
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) || gerr.Code != http.StatusForbidden {
		t.Fatalf("expected wrapped 403 from the second page, got %v", err)
	}
	if got := deletes.Load(); got != 1 {
		t.Fatalf("deletes = %d, want 1 (the object from the first page)", got)
	}
	if got := lists.Load(); got != 2 {
		t.Fatalf("list calls = %d, want 2", got)
	}
}
