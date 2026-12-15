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

//go:build sciontool_s3

package commands

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob"
)

func TestTrajectoryConvertCmd_S3DryRun(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>` +
			`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` +
			`<Name>test-bucket</Name><KeyCount>0</KeyCount><IsTruncated>false</IsTruncated>` +
			`</ListBucketResult>`))
	}))
	defer srv.Close()

	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	storageURL := "s3://test-bucket/hub-s3/?region=us-east-1&force_path_style=true&endpoint=" + url.QueryEscape(srv.URL)

	var out bytes.Buffer
	cmd := newTrajectoryConvertCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{
		"--storage", storageURL,
		"--dry-run",
		"--format", "json",
		"--settle", "1h",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if hits.Load() == 0 {
		t.Fatal("expected S3 backend to issue at least one list request to fake S3 endpoint")
	}

	var sum convjob.Summary
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal JSON summary: %v\n%s", err, out.String())
	}
	if sum.HubID != "hub-s3" || !sum.DryRun || sum.DiscoveredRuns != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
}
