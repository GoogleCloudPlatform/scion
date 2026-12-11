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
	"context"
	"encoding/json"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/google/uuid"
)

// TunnelTransportDeps supplies the Hub's narrow control-channel tunnel
// capabilities for MCP client auth requests.
type TunnelTransportDeps interface {
	IsConnected(brokerID string) bool
	WithRecordedRuntimeQuery(ctx context.Context, query string) string
	CheckBodySize(method, path string, body []byte) error
	BuildRequestHeaders(ctx context.Context, brokerID, method, path, query string, body []byte) (map[string]string, error)
	TunnelRequest(ctx context.Context, brokerID string, env *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error)
}

// TunnelTransport executes MCP client auth requests over the Hub's
// control-channel WebSocket tunnel.
type TunnelTransport struct {
	deps TunnelTransportDeps
}

// NewTunnelBrokerClient constructs a BrokerClient backed by TunnelTransport.
func NewTunnelBrokerClient(deps TunnelTransportDeps) *BrokerClient {
	return NewBrokerClient(&TunnelTransport{deps: deps})
}

func (t *TunnelTransport) Do(ctx context.Context, brokerID, _ string, method, path, query string, reqBody any) (int, []byte, error) {
	if !t.deps.IsConnected(brokerID) {
		return 0, nil, fmt.Errorf("broker %s not connected via control channel", brokerID)
	}
	var body []byte
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal mcp-auth request: %w", err)
		}
		body = b
	}
	query = t.deps.WithRecordedRuntimeQuery(ctx, query)
	if len(body) > 0 {
		if err := t.deps.CheckBodySize(method, path, body); err != nil {
			return 0, nil, err
		}
	}
	headers, err := t.deps.BuildRequestHeaders(ctx, brokerID, method, path, query, body)
	if err != nil {
		return 0, nil, fmt.Errorf("sign mcp-auth tunnel request: %w", err)
	}
	env := wsprotocol.NewRequestEnvelope(uuid.New().String(), method, path, query, headers, body)
	resp, err := t.deps.TunnelRequest(ctx, brokerID, env)
	if err != nil {
		return 0, nil, err
	}
	if len(resp.Body) > MaxBrokerResponseBytes {
		return 0, nil, fmt.Errorf("mcp-auth: broker tunnel response exceeded %d bytes", MaxBrokerResponseBytes)
	}
	return resp.StatusCode, resp.Body, nil
}
