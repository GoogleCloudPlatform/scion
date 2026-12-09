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

package hub

import (
	"context"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// webhookEndpointIngressURL returns the externally reachable ingress URL for
// endpointID. Only HMAC-authenticated endpoints advertise PublicIngress;
// hub_token endpoints require authenticated Scion credentials (which are
// stripped on public_ingress) and stay on Public (falling back to Operator).
func (s *Server) webhookEndpointIngressURL(endpointID, authMode string) string {
	var base string
	if authMode == store.WebhookAuthModeHubToken {
		eps := s.HubEndpoints()
		base = eps.Public
		if base == "" {
			base = eps.Operator
		}
	} else {
		base = s.HubEndpointFor(HubEndpointForWebhooks)
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	return base + "/api/v1/hooks/" + endpointID
}

func (s *Server) resolveBoundAgentName(ctx context.Context, agentID string, cache map[string]string) string {
	if agentID == "" || s == nil || s.store == nil {
		return ""
	}
	if cache != nil {
		if name, ok := cache[agentID]; ok {
			return name
		}
	}
	var name string
	if ag, err := s.store.GetAgent(ctx, agentID); err == nil && ag != nil {
		name = ag.Name
	}
	if cache != nil {
		cache[agentID] = name
	}
	return name
}

func (s *Server) buildWebhookEndpointResponseWithCache(ctx context.Context, ep store.WebhookEndpoint, agentNames map[string]string) WebhookEndpointResponse {
	var boundAgent *WebhookEndpointBoundAgent
	if ep.BoundAgentID != "" {
		boundAgent = &WebhookEndpointBoundAgent{
			ID:   ep.BoundAgentID,
			Name: s.resolveBoundAgentName(ctx, ep.BoundAgentID, agentNames),
		}
	}
	authMode := ep.AuthMode
	if authMode == "" {
		authMode = store.WebhookAuthModeHMAC
	}
	maxBody := ep.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = store.DefaultWebhookMaxBodyBytes
	}
	replayWin := ep.ReplayWindowSeconds
	if replayWin <= 0 {
		replayWin = store.DefaultWebhookReplayWindowSeconds
	}
	cfgVer := ep.ConfigVersion
	if cfgVer <= 0 {
		cfgVer = 1
	}
	var rateLimit *WebhookEndpointRateLimitSpec
	if ep.RatePerSecond > 0 || ep.RateBurst > 0 {
		rateLimit = &WebhookEndpointRateLimitSpec{
			PerSecond: ep.RatePerSecond,
			Burst:     ep.RateBurst,
		}
	}
	return WebhookEndpointResponse{
		ID:                  ep.ID,
		ProjectID:           ep.ProjectID,
		Name:                ep.Name,
		Description:         ep.Description,
		URL:                 s.webhookEndpointIngressURL(ep.ID, authMode),
		AuthMode:            authMode,
		AllowProjectAgents:  ep.AllowProjectAgents,
		SignatureMode:       ep.SignatureMode,
		RoutingHints:        ep.RoutingHints,
		MaxBodyBytes:        maxBody,
		RateLimit:           rateLimit,
		ReplayWindowSeconds: replayWin,
		SecretVersion:       ep.SecretVersion,
		SecretRotatedAt:     ep.SecretRotatedAt,
		ConfigVersion:       cfgVer,
		Status:              ep.Status,
		BoundAgent:          boundAgent,
		BoundLifetime:       ep.BoundLifetime,
		LastReceivedAt:      ep.LastReceivedAt,
		ReceiveCount:        ep.ReceiveCount,
		RejectCount:         ep.RejectCount,
		CreatedBy:           ep.CreatedBy,
		CreatedAt:           ep.CreatedAt,
		UpdatedAt:           ep.UpdatedAt,
	}
}

func (s *Server) buildWebhookEndpointResponse(ctx context.Context, ep store.WebhookEndpoint) WebhookEndpointResponse {
	return s.buildWebhookEndpointResponseWithCache(ctx, ep, nil)
}

func (s *Server) buildWebhookEndpointResponses(ctx context.Context, endpoints []store.WebhookEndpoint) []WebhookEndpointResponse {
	out := make([]WebhookEndpointResponse, len(endpoints))
	agentNames := make(map[string]string)
	for i := range endpoints {
		out[i] = s.buildWebhookEndpointResponseWithCache(ctx, endpoints[i], agentNames)
	}
	return out
}
