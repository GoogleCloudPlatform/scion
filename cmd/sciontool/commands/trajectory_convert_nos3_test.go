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

//go:build !sciontool_s3

package commands

import (
	"bytes"
	"strings"
	"testing"
)

func TestTrajectoryConvertCmd_S3RequiresOptIn(t *testing.T) {
	cmd := newTrajectoryConvertCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{
		"--storage", "s3://test-bucket/hub-s3/",
		"--dry-run",
	})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when sciontool is built without -tags sciontool_s3")
	}
	if !strings.Contains(err.Error(), "unsupported storage provider") || !strings.Contains(err.Error(), "sciontool_s3") {
		t.Fatalf("err = %v, want unsupported storage provider with sciontool_s3 opt-in hint", err)
	}
}
