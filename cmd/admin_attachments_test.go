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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeBackfillArtifactService struct {
	hubclient.ArtifactService
	gotReq *hubclient.AttachmentsBackfillRequest
	res    *hubclient.AttachmentsBackfillResult
	err    error
}

func (f *fakeBackfillArtifactService) BackfillAttachments(_ context.Context, req *hubclient.AttachmentsBackfillRequest) (*hubclient.AttachmentsBackfillResult, error) {
	f.gotReq = req
	if f.err != nil {
		return nil, f.err
	}
	return f.res, nil
}

func TestAdminAttachmentsBackfill_CLI(t *testing.T) {
	origLoader := attachmentsBackfillClientLoader
	origDryRun := adminAttachmentsBackfillDryRun
	origBatch := adminAttachmentsBackfillBatchSize
	origFormat := outputFormat
	origJSON := outputJSONFlag
	t.Cleanup(func() {
		attachmentsBackfillClientLoader = origLoader
		adminAttachmentsBackfillDryRun = origDryRun
		adminAttachmentsBackfillBatchSize = origBatch
		outputFormat = origFormat
		outputJSONFlag = origJSON
	})

	t.Run("dry-run human output", func(t *testing.T) {
		fake := &fakeBackfillArtifactService{
			res: &hubclient.AttachmentsBackfillResult{
				DryRun:                true,
				AttachmentsScanned:    5,
				AttachmentsBackfilled: 2,
				MessagesLinked:        3,
				ArtifactsCreated:      3,
				Bytes:                 1024,
				AlreadyBackfilled:     1,
				Skipped:               2,
				SkippedUnlinkedStale:  1,
				SkippedMissing:        1,
			},
		}
		attachmentsBackfillClientLoader = func() (hubclient.ArtifactService, error) { return fake, nil }
		adminAttachmentsBackfillDryRun = true
		adminAttachmentsBackfillBatchSize = 25
		outputFormat = ""
		outputJSONFlag = false

		var buf bytes.Buffer
		adminAttachmentsBackfillCmd.SetOut(&buf)
		adminAttachmentsBackfillCmd.SetContext(context.Background())

		require.NoError(t, runAdminAttachmentsBackfill(adminAttachmentsBackfillCmd, nil))
		require.NotNil(t, fake.gotReq)
		assert.True(t, fake.gotReq.DryRun)
		assert.Equal(t, 25, fake.gotReq.BatchSize)
		assert.Contains(t, buf.String(), "Dry run complete")
		assert.Contains(t, buf.String(), "Attachments backfilled:   2")
		assert.Contains(t, buf.String(), "Bytes:                    1024")
	})

	t.Run("json output", func(t *testing.T) {
		assert.Nil(t, adminAttachmentsBackfillCmd.LocalNonPersistentFlags().Lookup("json"), "must not shadow root --json flag")
		assert.NotNil(t, adminAttachmentsBackfillCmd.InheritedFlags().Lookup("json"), "must inherit root --json flag")

		fake := &fakeBackfillArtifactService{
			res: &hubclient.AttachmentsBackfillResult{
				DryRun:                false,
				AttachmentsScanned:    3,
				AttachmentsBackfilled: 3,
				ArtifactsCreated:      3,
				Bytes:                 512,
			},
		}
		attachmentsBackfillClientLoader = func() (hubclient.ArtifactService, error) { return fake, nil }
		adminAttachmentsBackfillDryRun = false
		adminAttachmentsBackfillBatchSize = 100
		outputFormat = ""
		outputJSONFlag = true

		var buf bytes.Buffer
		adminAttachmentsBackfillCmd.SetOut(&buf)
		adminAttachmentsBackfillCmd.SetContext(context.Background())

		require.NoError(t, runAdminAttachmentsBackfill(adminAttachmentsBackfillCmd, nil))
		var decoded hubclient.AttachmentsBackfillResult
		require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
		assert.Equal(t, 3, decoded.ArtifactsCreated)
		assert.Equal(t, int64(512), decoded.Bytes)
	})

	t.Run("propagates hub error", func(t *testing.T) {
		fake := &fakeBackfillArtifactService{err: errors.New("forbidden")}
		attachmentsBackfillClientLoader = func() (hubclient.ArtifactService, error) { return fake, nil }
		adminAttachmentsBackfillDryRun = false
		adminAttachmentsBackfillBatchSize = 100
		outputFormat = ""
		outputJSONFlag = false

		adminAttachmentsBackfillCmd.SetContext(context.Background())
		err := runAdminAttachmentsBackfill(adminAttachmentsBackfillCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forbidden")
	})

	t.Run("rejects non-positive batch size", func(t *testing.T) {
		adminAttachmentsBackfillBatchSize = 0
		err := runAdminAttachmentsBackfill(adminAttachmentsBackfillCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--batch-size")
	})
}

func TestAdminAttachmentsBackfill_ModeAndWindowsGates(t *testing.T) {
	assert.False(t, agentAllowed["admin.attachments"], "admin.attachments must be human-mode only")
	assert.False(t, agentAllowed["admin.attachments.backfill"], "admin.attachments.backfill must be human-mode only")
	assert.True(t, windowsAllowed["admin.attachments"], "admin.attachments must be allowed on Windows")
	assert.True(t, windowsAllowed["admin.attachments.backfill"], "admin.attachments.backfill must be allowed on Windows")
}
