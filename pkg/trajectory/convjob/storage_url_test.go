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

package convjob

import (
	"context"
	"errors"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

func TestParseStorageURL_S3(t *testing.T) {
	t.Run("basic s3 with trailing slash", func(t *testing.T) {
		got, err := ParseStorageURL("s3://my-bucket/hub-123/")
		if err != nil {
			t.Fatalf("ParseStorageURL: %v", err)
		}
		if got.Provider != storage.ProviderS3 || got.Bucket != "my-bucket" || got.HubID != "hub-123" || got.BaseURI != "s3://my-bucket" {
			t.Fatalf("unexpected target: %+v", got)
		}
		if got.Region != "" || got.Endpoint != "" || got.ForcePathStyle {
			t.Fatalf("expected empty S3 options, got %+v", got)
		}
	})

	t.Run("basic s3 without trailing slash", func(t *testing.T) {
		got, err := ParseStorageURL("s3://my-bucket/hub-123")
		if err != nil {
			t.Fatalf("ParseStorageURL: %v", err)
		}
		if got.Provider != storage.ProviderS3 || got.Bucket != "my-bucket" || got.HubID != "hub-123" || got.BaseURI != "s3://my-bucket" {
			t.Fatalf("unexpected target: %+v", got)
		}
	})

	t.Run("s3 with query options keeps BaseURI clean", func(t *testing.T) {
		raw := "s3://my-bucket/hub-123/?region=us-west-2&endpoint=" + url.QueryEscape("http://127.0.0.1:9000") + "&force_path_style=true"
		got, err := ParseStorageURL(raw)
		if err != nil {
			t.Fatalf("ParseStorageURL: %v", err)
		}
		if got.Provider != storage.ProviderS3 || got.Bucket != "my-bucket" || got.HubID != "hub-123" {
			t.Fatalf("unexpected target identity: %+v", got)
		}
		if got.BaseURI != "s3://my-bucket" {
			t.Fatalf("BaseURI = %q, want %q", got.BaseURI, "s3://my-bucket")
		}
		if got.Region != "us-west-2" || got.Endpoint != "http://127.0.0.1:9000" || !got.ForcePathStyle {
			t.Fatalf("unexpected S3 options: %+v", got)
		}
	})

	t.Run("embedded credentials rejected without leaking secret", func(t *testing.T) {
		_, err := ParseStorageURL("s3://AKIAEXAMPLE:supersecret@my-bucket/hub-123/")
		if err == nil {
			t.Fatal("expected error for embedded credentials")
		}
		if strings.Contains(err.Error(), "AKIAEXAMPLE") || strings.Contains(err.Error(), "supersecret") {
			t.Fatalf("error leaked credentials: %v", err)
		}
	})

	badURLs := []string{
		"s3://bucket",
		"s3://bucket/",
		"s3:///hub-123",
		"s3://bucket/a/b",
		"s3://bucket/hub-123/?force_path_style=notabool",
		"s3://bucket/hub-123/?region=",
		"s3://bucket/hub-123/?region=us-east-1&region=us-west-2",
		"s3://bucket/hub-123/?unknown=1",
	}
	for _, bad := range badURLs {
		if _, err := ParseStorageURL(bad); err == nil {
			t.Errorf("ParseStorageURL(%q) = nil, want error", bad)
		}
	}
}

func TestOpenStorage_S3_OptInSeam(t *testing.T) {
	ctx := context.Background()
	target := StorageTarget{
		Provider:       storage.ProviderS3,
		Bucket:         "conv-bucket",
		Region:         "us-west-2",
		Endpoint:       "http://127.0.0.1:9000",
		ForcePathStyle: true,
		HubID:          "hub-1",
		BaseURI:        "s3://conv-bucket",
	}

	t.Run("unregistered s3 provider fails closed with opt-in hint", func(t *testing.T) {
		storage.RegisterProvider(storage.ProviderS3, nil)
		t.Cleanup(func() { storage.RegisterProvider(storage.ProviderS3, nil) })

		_, err := OpenStorage(ctx, target)
		if err == nil {
			t.Fatal("expected error when S3 provider is not registered")
		}
		if !strings.Contains(err.Error(), "unsupported storage provider") || !strings.Contains(err.Error(), "sciontool_s3") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("registered s3 provider receives full config", func(t *testing.T) {
		var gotCfg storage.Config
		localRoot := t.TempDir()
		fakeStore, err := storage.NewLocal(storage.Config{
			Provider:  storage.ProviderLocal,
			LocalPath: localRoot,
		})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		storage.RegisterProvider(storage.ProviderS3, func(_ context.Context, cfg storage.Config) (storage.Storage, error) {
			gotCfg = cfg
			return fakeStore, nil
		})
		t.Cleanup(func() { storage.RegisterProvider(storage.ProviderS3, nil) })

		opened, err := OpenStorage(ctx, target)
		if err != nil {
			t.Fatalf("OpenStorage: %v", err)
		}
		if opened != fakeStore {
			t.Fatalf("OpenStorage returned unexpected storage instance")
		}
		if gotCfg.Provider != storage.ProviderS3 ||
			gotCfg.Bucket != "conv-bucket" ||
			gotCfg.Region != "us-west-2" ||
			gotCfg.Endpoint != "http://127.0.0.1:9000" ||
			!gotCfg.ForcePathStyle {
			t.Fatalf("unexpected storage.Config passed to S3 constructor: %+v", gotCfg)
		}
	})

	t.Run("backend constructor error passes through without opt-in hint", func(t *testing.T) {
		sentinel := errors.New("s3 region is required")
		storage.RegisterProvider(storage.ProviderS3, func(_ context.Context, _ storage.Config) (storage.Storage, error) {
			return nil, sentinel
		})
		t.Cleanup(func() { storage.RegisterProvider(storage.ProviderS3, nil) })

		_, err := OpenStorage(ctx, target)
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want %v", err, sentinel)
		}
		if strings.Contains(err.Error(), "sciontool_s3") {
			t.Fatalf("backend error should not include opt-in hint: %v", err)
		}
	})
}

// TestSciontoolDeps_AWSSDKOptIn verifies that aws-sdk-go-v2 and pkg/storage/s3
// stay out of the default cmd/sciontool binary and enter only when built with
// -tags sciontool_s3.
func TestSciontoolDeps_AWSSDKOptIn(t *testing.T) {
	repoRoot := filepath.Join("..", "..", "..")

	listDeps := func(extraArgs ...string) []string {
		t.Helper()
		args := append([]string{"list", "-deps"}, extraArgs...)
		args = append(args, "./cmd/sciontool")
		cmd := exec.Command("go", args...)
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
		}
		return strings.Split(strings.TrimSpace(string(out)), "\n")
	}

	t.Run("default sciontool excludes aws-sdk-go-v2 and pkg/storage/s3", func(t *testing.T) {
		for _, dep := range listDeps() {
			dep = strings.TrimSpace(dep)
			if strings.HasPrefix(dep, "github.com/aws/aws-sdk-go-v2") || dep == "github.com/GoogleCloudPlatform/scion/pkg/storage/s3" {
				t.Errorf("default ./cmd/sciontool must not depend on %s", dep)
			}
		}
	})

	t.Run("sciontool_s3 tag opts in pkg/storage/s3 and aws-sdk-go-v2", func(t *testing.T) {
		var hasS3Pkg, hasAWSSDK bool
		for _, dep := range listDeps("-tags", "sciontool_s3") {
			dep = strings.TrimSpace(dep)
			if dep == "github.com/GoogleCloudPlatform/scion/pkg/storage/s3" {
				hasS3Pkg = true
			}
			if strings.HasPrefix(dep, "github.com/aws/aws-sdk-go-v2/") {
				hasAWSSDK = true
			}
		}
		if !hasS3Pkg {
			t.Error("-tags sciontool_s3 ./cmd/sciontool missing pkg/storage/s3 dependency")
		}
		if !hasAWSSDK {
			t.Error("-tags sciontool_s3 ./cmd/sciontool missing aws-sdk-go-v2 dependency")
		}
	})
}
