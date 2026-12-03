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

package teams

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
)

// HubClient delivers inbound messages to the Scion Hub.
type HubClient struct {
	mu                     sync.RWMutex
	hubURL                 string
	hmacKey                string
	brokerID               string
	hubInboundConversation bool
	httpClient             *http.Client
	log                    *slog.Logger
}

// SetHubInboundConversation toggles whether DeliverInbound emits top-level
// Phase 11 / P5 conversation addressing (surface, external_ref, parent_ref,
// legacy_ref).
func (c *HubClient) SetHubInboundConversation(enabled bool) {
	c.mu.Lock()
	c.hubInboundConversation = enabled
	c.mu.Unlock()
}

// NewHubClient creates a new HubClient for delivering messages to the hub.
func NewHubClient(hubURL, hmacKey, brokerID string, log *slog.Logger) *HubClient {
	return &HubClient{
		hubURL:     hubURL,
		hmacKey:    hmacKey,
		brokerID:   brokerID,
		httpClient: &http.Client{Timeout: 15 * time.Second},
		log:        log,
	}
}

// inboundPayload is the JSON body POSTed to the hub's inbound endpoint.
type inboundPayload struct {
	Topic   string                      `json:"topic"`
	Message *messages.StructuredMessage `json:"message"`
	plugin.InboundConversation
}

// teamsInboundConversation derives the Phase 11 / P5 top-level conversation
// addressing (surface, external_ref, parent_ref, legacy_ref) for an inbound
// Teams message. Surface is always set to "teams" when msg is non-nil, and
// LegacyRef carries the exact pre-P4 message.thread_id value.
func teamsInboundConversation(msg *messages.StructuredMessage) plugin.InboundConversation {
	if msg == nil {
		return plugin.InboundConversation{}
	}
	var convID, replyToID, legacyOverride string
	if msg.Metadata != nil {
		convID = msg.Metadata["teams_conversation_id"]
		replyToID = msg.Metadata["teams_reply_to_id"]
		legacyOverride = msg.Metadata["teams_legacy_ref"]
	}
	legacyRef := replyToID
	if legacyRef == "" {
		legacyRef = legacyOverride
	}
	if legacyRef == "" {
		legacyRef = convID
	}
	ic := plugin.InboundConversation{
		Surface:   "teams",
		LegacyRef: legacyRef,
	}
	if convID != "" {
		ic.ExternalRef = convID
		if parentID := stripThreadSuffix(convID); parentID != "" && parentID != convID {
			ic.ParentRef = parentID
		}
		return ic
	}
	if replyToID != "" {
		ic.ExternalRef = replyToID
	}
	return ic
}

// stripPrivateMetadata returns a shallow copy of msg with key removed from a
// cloned Metadata map so plugin-private keys used to derive InboundConversation
// do not leak into the agent delivery envelope.
func stripPrivateMetadata(msg *messages.StructuredMessage, key string) *messages.StructuredMessage {
	if msg == nil || len(msg.Metadata) == 0 {
		return msg
	}
	if _, ok := msg.Metadata[key]; !ok {
		return msg
	}
	cp := *msg
	meta := make(map[string]string, len(msg.Metadata)-1)
	for k, v := range msg.Metadata {
		if k != key {
			meta[k] = v
		}
	}
	if len(meta) > 0 {
		cp.Metadata = meta
	} else {
		cp.Metadata = nil
	}
	return &cp
}

// DeliverInbound sends a structured message to the hub's inbound endpoint.
func (c *HubClient) DeliverInbound(ctx context.Context, topic string, msg *messages.StructuredMessage) error {
	c.mu.RLock()
	hubInboundConv := c.hubInboundConversation
	c.mu.RUnlock()

	payload := inboundPayload{
		Topic:   topic,
		Message: stripPrivateMetadata(msg, "teams_legacy_ref"),
	}
	if hubInboundConv {
		payload.InboundConversation = teamsInboundConversation(msg)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal inbound payload: %w", err)
	}

	url := c.hubURL + "/api/v1/broker/inbound"

	c.log.Debug("Delivering inbound message to hub",
		"url", url,
		"topic", topic,
		"sender", msg.Sender,
		"broker_id", c.brokerID,
	)

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create inbound request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	if err := c.signRequest(req); err != nil {
		return fmt.Errorf("sign request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("inbound delivery failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return readHubError("hub", resp)
	}

	return nil
}

// --- Hub API query types ---

// AgentInfo holds information about a single agent returned by the hub API.
type AgentInfo struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Activity string `json:"activity,omitempty"`
	Phase    string `json:"phase,omitempty"`
}

// ProjectOption represents a project returned by the hub API.
type ProjectOption struct {
	ID   string
	Name string
	Slug string
}

// --- Hub API query responses ---

type hubProjectsResponse struct {
	Projects []hubProject `json:"projects"`
}

type hubProject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

type hubAgentsResponse struct {
	Agents []hubAgent `json:"agents"`
}

type hubAgent struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Activity string `json:"activity"`
	Phase    string `json:"phase"`
}

// --- Hub API query methods ---

// ListAgents returns the agents for a given project, read as the linked
// user identified by onBehalfOf ("user:<email>").
// GET /api/v1/projects/{projectID}/agents
func (c *HubClient) ListAgents(ctx context.Context, projectID, onBehalfOf string) ([]AgentInfo, error) {
	u := fmt.Sprintf("%s/api/v1/projects/%s/agents", c.hubURL, url.PathEscape(projectID))

	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, fmt.Errorf("create list agents request: %w", err)
	}
	setOnBehalfOf(req, onBehalfOf)
	if err := c.signRequest(req); err != nil {
		return nil, fmt.Errorf("sign request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list agents request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, readHubError("list agents", resp)
	}

	var result hubAgentsResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode list agents response: %w", err)
	}

	agents := make([]AgentInfo, len(result.Agents))
	for i, a := range result.Agents {
		agents[i] = AgentInfo{ID: a.ID, Slug: a.Slug, Activity: a.Activity, Phase: a.Phase}
	}
	return agents, nil
}

// ListUserProjects returns the projects the linked user identified by
// onBehalfOf ("user:<email>") is a member of. A non-empty slug narrows the
// result to that project slug.
// GET /api/v1/projects[?slug=<slug>]
func (c *HubClient) ListUserProjects(ctx context.Context, onBehalfOf, slug string) ([]ProjectOption, error) {
	u := c.hubURL + "/api/v1/projects"
	if slug != "" {
		u += "?slug=" + url.QueryEscape(slug)
	}

	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, fmt.Errorf("create list user projects request: %w", err)
	}
	setOnBehalfOf(req, onBehalfOf)
	if err := c.signRequest(req); err != nil {
		return nil, fmt.Errorf("sign request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list user projects request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, readHubError("list user projects", resp)
	}

	var result hubProjectsResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode list user projects response: %w", err)
	}

	projects := make([]ProjectOption, len(result.Projects))
	for i, p := range result.Projects {
		projects[i] = ProjectOption{ID: p.ID, Name: p.Name, Slug: p.Slug}
	}
	return projects, nil
}

// --- Hub API identity linking methods ---

// RegisterTeamsLink registers a pending identity link code with the hub.
// POST /api/v1/teams/link
func (c *HubClient) RegisterTeamsLink(ctx context.Context, teamsUserID string) (string, error) {
	code := generateLinkCode()

	payload := struct {
		Code        string `json:"code"`
		TeamsUserID string `json:"teamsUserId"`
	}{
		Code:        code,
		TeamsUserID: teamsUserID,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal link request: %w", err)
	}

	u := c.hubURL + "/api/v1/teams/link"

	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create link request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	if err := c.signRequest(req); err != nil {
		return "", fmt.Errorf("sign request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("link request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", readHubError("hub link", resp)
	}

	return code, nil
}

// CheckTeamsLinkStatus polls the hub for the status of a pending identity link.
// GET /api/v1/teams/link/status?teams_user_id=...
func (c *HubClient) CheckTeamsLinkStatus(ctx context.Context, teamsUserID string) (status string, userID string, email string, err error) {
	u := fmt.Sprintf("%s/api/v1/teams/link/status?teams_user_id=%s",
		c.hubURL, url.QueryEscape(teamsUserID))

	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", "", "", fmt.Errorf("create link status request: %w", err)
	}

	if err := c.signRequest(req); err != nil {
		return "", "", "", fmt.Errorf("sign request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", "", fmt.Errorf("link status request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", "", readHubError("link status", resp)
	}

	var result struct {
		Status string `json:"status"`
		User   *struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"user,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", "", fmt.Errorf("decode link status response: %w", err)
	}

	uid := ""
	em := ""
	if result.User != nil {
		uid = result.User.ID
		em = result.User.Email
	}

	return result.Status, uid, em, nil
}

// generateLinkCode produces a 6-character uppercase alphanumeric code using
// crypto/rand. Characters I, O, 0, and 1 are excluded to avoid confusion.
func generateLinkCode() string {
	const chars = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 6)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		if err != nil {
			// Fallback should never happen in practice.
			b[i] = chars[i%len(chars)]
			continue
		}
		b[i] = chars[n.Int64()]
	}
	return string(b)
}

// onBehalfOfHeader names the linked user a request is made for.
const onBehalfOfHeader = "X-Scion-On-Behalf-Of"

// setOnBehalfOf attaches the linked user ("user:<email>") to req. An empty
// onBehalfOf leaves req unchanged.
func setOnBehalfOf(req *http.Request, onBehalfOf string) {
	if onBehalfOf == "" {
		return
	}
	req.Header.Set(onBehalfOfHeader, onBehalfOf)
	req.Header.Set("X-Scion-Signed-Headers", "x-scion-on-behalf-of")
}

// onBehalfOfUser returns the "user:<email>" principal for a linked user, or
// "" when the mapping has no Scion email.
func onBehalfOfUser(mapping *TeamsUserMapping) string {
	if mapping == nil || mapping.ScionEmail == "" {
		return ""
	}
	return "user:" + mapping.ScionEmail
}

// signRequest adds HMAC authentication headers to the request.
func (c *HubClient) signRequest(req *http.Request) error {
	if c.brokerID == "" || c.hmacKey == "" {
		return nil
	}

	secretKey, err := decodeBase64(c.hmacKey)
	if err != nil {
		return fmt.Errorf("decode HMAC key: %w", err)
	}

	auth := &apiclient.HMACAuth{
		BrokerID:  c.brokerID,
		SecretKey: secretKey,
	}
	return auth.ApplyAuth(req)
}

// decodeBase64 tries standard and URL-safe base64 decoding, with and without
// padding, matching the Discord plugin's approach.
func decodeBase64(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return nil, fmt.Errorf("invalid base64 encoding")
}
