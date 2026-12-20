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

package api

import "time"

// WorkspaceUploadBatchSize is the maximum number of files a Runtime Broker
// may request signed PUT URLs for in one workspace-upload batch call.
const WorkspaceUploadBatchSize = 500

// WorkspaceUploadFileRequest describes one workspace file to sign for PUT.
type WorkspaceUploadFileRequest struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// WorkspaceUploadRequest is the body of a broker-self workspace-upload batch
// request (POST /api/v1/runtime-brokers/{id}/agents/{agentId}/workspace-upload).
type WorkspaceUploadRequest struct {
	Files []WorkspaceUploadFileRequest `json:"files"`
}

// WorkspaceUploadFile is one signed PUT target returned by the Hub for a
// workspace file. URL is a bearer capability: it is never logged, persisted,
// or included in error text.
type WorkspaceUploadFile struct {
	Path    string            `json:"path"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// WorkspaceUploadResponse is one batch of signed PUT URLs for workspace upload.
// Expires is when this batch's URLs expire on the Hub's clock;
// ExpiresInSeconds is the same lifetime relative to the response so the broker
// can measure expiry on its own clock without clock-skew drift.
type WorkspaceUploadResponse struct {
	Files            []WorkspaceUploadFile `json:"files"`
	Expires          time.Time             `json:"expires"`
	ExpiresInSeconds int                   `json:"expiresInSeconds,omitempty"`
}
