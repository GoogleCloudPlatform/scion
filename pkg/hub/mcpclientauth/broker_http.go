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

package mcpclientauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// HTTPTransportDeps supplies the Hub's narrow HTTP transport capabilities for
// MCP client auth requests. DoKeysRequest MUST use the credential-path HTTP
// client (keysClient) with its redirect and replay protections intact.
type HTTPTransportDeps interface {
	ValidateEndpoint(brokerID, brokerEndpoint string) error
	WithRecordedRuntimeURL(ctx context.Context, endpoint string) string
	SignRequest(ctx context.Context, req *http.Request, brokerID string) error
	DoKeysRequest(req *http.Request) (*http.Response, error)
}

// HTTPTransport executes MCP client auth requests over the Hub's credential
// HTTP client.
type HTTPTransport struct {
	deps HTTPTransportDeps
}

// NewHTTPBrokerClient constructs a BrokerClient backed by HTTPTransport.
func NewHTTPBrokerClient(deps HTTPTransportDeps) *BrokerClient {
	return NewBrokerClient(&HTTPTransport{deps: deps})
}

func (t *HTTPTransport) Do(ctx context.Context, brokerID, brokerEndpoint, method, path, query string, reqBody any) (int, []byte, error) {
	if brokerEndpoint == "" || !strings.Contains(brokerEndpoint, "://") {
		return 0, nil, fmt.Errorf("runtime broker %q has no HTTP endpoint configured", brokerID)
	}
	if err := t.deps.ValidateEndpoint(brokerID, brokerEndpoint); err != nil {
		return 0, nil, err
	}
	var bodyBytes []byte
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal mcp-auth request: %w", err)
		}
		bodyBytes = b
	}
	endpoint := strings.TrimSuffix(brokerEndpoint, "/") + path
	if query != "" {
		endpoint += "?" + query
	}
	endpoint = t.deps.WithRecordedRuntimeURL(ctx, endpoint)

	var reader io.Reader
	if len(bodyBytes) > 0 {
		reader = bytes.NewReader(bodyBytes)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, err
	}
	if len(bodyBytes) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if err := t.deps.SignRequest(ctx, httpReq, brokerID); err != nil {
		return 0, nil, fmt.Errorf("sign mcp-auth request: %w", err)
	}
	httpReq.GetBody = nil

	resp, err := t.deps.DoKeysRequest(httpReq)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, MaxBrokerResponseBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(respBytes) > MaxBrokerResponseBytes {
		return 0, nil, fmt.Errorf("mcp-auth: broker response exceeded %d bytes", MaxBrokerResponseBytes)
	}
	return resp.StatusCode, respBytes, nil
}
