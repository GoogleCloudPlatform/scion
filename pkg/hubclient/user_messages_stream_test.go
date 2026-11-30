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
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserMessageStream_DecodesHubAttachmentRef(t *testing.T) {
	// Hub's AttachmentRef serializes id, name, mime, size (and optionally uri).
	body := "event: message\n" +
		`data: {"id":"m1","projectId":"p1","sender":"agent:a","senderId":"a1","recipient":"user:u1","recipientId":"u1","msg":"see attached","type":"instruction","conversationId":"c1","cursor":"cur-1","attachments":[{"id":"att-1","name":"report.txt","mime":"text/plain","size":42},{"id":"att-2","name":"explicit.pdf","mime":"application/pdf","size":100,"uri":"scion://attachment/att-2"}]}` +
		"\n\n"

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	stream := NewUserMessageStream(resp)
	defer func() { _ = stream.Close() }()

	frame, err := stream.Next()
	require.NoError(t, err)
	require.Equal(t, "message", frame.Kind)
	require.NotNil(t, frame.Message)
	require.Len(t, frame.Message.Attachments, 2)

	assert.Equal(t, UserMessageStreamAttachment{
		ID:          "att-1",
		Name:        "report.txt",
		ContentType: "text/plain",
		Size:        42,
	}, frame.Message.Attachments[0])

	assert.Equal(t, UserMessageStreamAttachment{
		ID:          "att-2",
		Name:        "explicit.pdf",
		ContentType: "application/pdf",
		Size:        100,
		URI:         "scion://attachment/att-2",
	}, frame.Message.Attachments[1])
}
