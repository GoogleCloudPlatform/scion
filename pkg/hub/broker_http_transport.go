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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentinterrupt"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

type brokerRequestSigner interface {
	Sign(context.Context, *http.Request, string) error
}

type hmacBrokerSigner struct {
	store store.Store
}

func (s *hmacBrokerSigner) Sign(ctx context.Context, req *http.Request, brokerID string) error {
	secret, err := s.store.GetBrokerSecret(ctx, brokerID)
	if err != nil {
		return fmt.Errorf("failed to get broker secret: %w", err)
	}
	if secret.Status != store.BrokerSecretStatusActive {
		return fmt.Errorf("broker secret is %s", secret.Status)
	}
	if !secret.ExpiresAt.IsZero() && time.Now().After(secret.ExpiresAt) {
		return fmt.Errorf("broker secret has expired")
	}

	auth := &apiclient.HMACAuth{
		BrokerID:  brokerID,
		SecretKey: secret.SecretKey,
	}
	return auth.ApplyAuth(req)
}

// brokerHTTPTransport centralizes broker HTTP dispatch and response handling.
// Optional signing is injected through brokerRequestSigner.
type brokerHTTPTransport struct {
	client *http.Client
	// keysClient is a redirect-refusing variant of client with its own cloned
	// http.Transport (and therefore its own connection pool) configured with a
	// short dial timeout (brokerKeysDialTimeout) so a keys request to a broker
	// whose HTTP endpoint never accepts connections fails fast with
	// keys_unavailable instead of waiting out http.DefaultTransport's 30s dial
	// timeout (ptone/scion#3051). Keys dispatch must never follow an HTTP
	// redirect replay (.design/agent-keys-contract.md §4.3, agentkeys.
	// ClassifyDispatchError's "no automatic replay" rule): a 3xx response is
	// treated as the final response, not a cue to resend the request body to
	// a different URL.
	keysClient *http.Client
	debug      bool
	signer     brokerRequestSigner
}

// brokerEndpointTransportError applies the hub-broker transport policy to a
// broker endpoint before anything is sent: requests to a broker carry agent
// tokens, secrets and keystrokes, so they are never sent over plain http to
// a non-loopback endpoint (for example another hub replica's co-located
// broker registered with a non-loopback server.broker.host). Every sender in
// this file (doRequest, ExecuteKeys) calls it, and the redirect check
// (checkBrokerRedirect) applies the same rule to each hop.
func brokerEndpointTransportError(brokerID, endpoint string) error {
	if err := config.CheckHubTransport(endpoint); err != nil {
		return fmt.Errorf("runtime broker %q: refusing its HTTP endpoint: %w", brokerID, err)
	}
	return nil
}

// checkBrokerRedirect is the main broker client's redirect policy. A
// redirect is followed only to the host of the original request, never from
// https to another scheme (even on a loopback host, where the transport
// policy alone would accept http), and only when the target passes the
// transport policy. So a broker response cannot make the hub resend a signed
// request body (agent tokens, secrets) to another host, over a downgraded
// scheme, or over plain http to a network host.
func checkBrokerRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("refusing a broker redirect that downgrades https to %s", req.URL.Scheme)
	}
	if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		return fmt.Errorf("refusing a broker redirect to another host (%s)", req.URL.Host)
	}
	if err := config.CheckHubTransport(req.URL.Scheme + "://" + req.URL.Host); err != nil {
		return fmt.Errorf("refusing a broker redirect: %w", err)
	}
	return nil
}

// brokerRequestTimeout is the hub-to-broker request limit (ptone/scion#6829):
// the broker HTTP clients' timeout here, the control channel's
// RequestTimeout (DefaultControlChannelConfig and the configuration New
// builds), the conduit tunnels' default (which read the control channel
// default), and syncDispatchTimeout, the bound on one synchronous launch
// dispatch. They are one limit and change together. It is not
// configurable.
const brokerRequestTimeout = 180 * time.Second

// brokerKeysDialTimeout bounds TCP connection establishment for broker keys
// HTTP dispatch (ptone/scion#3051). A broker that only dials out over the
// control channel may still have an unreachable HTTP endpoint on record; a
// short connect timeout makes keys fail fast with keys_unavailable instead of
// waiting out http.DefaultTransport's 30s dial timeout. Because a failed dial
// never sends any request bytes, classifyKeysSendError classifies it as
// agentkeys.ErrNotDispatched.
const brokerKeysDialTimeout = 5 * time.Second

func newBrokerHTTPTransport(debug bool, signer brokerRequestSigner) *brokerHTTPTransport {
	transport := otelhttp.NewTransport(http.DefaultTransport)

	var keysBaseTransport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		keysBaseTransport = dt.Clone()
	} else {
		keysBaseTransport = &http.Transport{}
	}
	keysBaseTransport.DialContext = (&net.Dialer{
		Timeout:   brokerKeysDialTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	keysTransport := otelhttp.NewTransport(keysBaseTransport)

	return &brokerHTTPTransport{
		client: &http.Client{
			Transport:     transport,
			Timeout:       brokerRequestTimeout,
			CheckRedirect: checkBrokerRedirect,
		},
		keysClient: &http.Client{
			Transport: keysTransport,
			Timeout:   brokerRequestTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		debug:  debug,
		signer: signer,
	}
}

func (t *brokerHTTPTransport) doRequest(ctx context.Context, brokerID, method, endpoint string, body []byte) (*http.Response, error) {
	if endpoint == "" || !strings.Contains(endpoint, "://") {
		return nil, fmt.Errorf("runtime broker %q has no HTTP endpoint configured (control channel may be required): %w", brokerID, errStartRequestNotSent)
	}
	// Transport policy (brokerEndpointTransportError). Nothing is sent, so
	// the request is reported as not sent.
	if err := brokerEndpointTransportError(brokerID, endpoint); err != nil {
		return nil, fmt.Errorf("%w (%w)", err, errStartRequestNotSent)
	}

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w (%w)", err, errStartRequestNotSent)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if t.signer != nil {
		if err := t.signer.Sign(ctx, req, brokerID); err != nil {
			if t.debug {
				slog.Warn("Failed to sign request", "brokerID", brokerID, "error", err)
			}
			return nil, fmt.Errorf("failed to sign request: %w (%w)", err, errStartRequestNotSent)
		}
	}

	if t.debug {
		slog.Debug("Outgoing request to broker", "method", method, "endpoint", endpoint)
	}
	// Record whether the transport ever handed this request a connection.
	// Until GotConn fires, net/http has not written a single byte of the
	// request, so a failure with no connection (including a pending dial
	// cancelled by the request context or client timeout, or a TLS handshake
	// failure) is proven pre-send.
	var gotConn atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
	}))
	resp, err := t.client.Do(req)
	if err != nil {
		if !gotConn.Load() {
			return nil, fmt.Errorf("%w (%w)", err, errStartRequestNotSent)
		}
		return nil, err
	}
	return resp, nil
}

func (t *brokerHTTPTransport) decodeResponse(resp *http.Response, out interface{}) error {
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

func (t *brokerHTTPTransport) decodeResponseWithSnippet(brokerID string, resp *http.Response, out interface{}) error {
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		// The body stays in the hub log (capped and rendered); the error,
		// which can reach a client, does not carry it.
		slog.Warn("runtime broker response could not be decoded", "broker_id", brokerID, "error", err,
			"body_len", len(respBody), "body", brokerBodyForLog(string(respBody)))
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

// maxBrokerErrorBodyBytes caps how much of a broker's error response body is
// read into a brokerStatusError (ptone/scion#1841). Broker error bodies are
// small JSON envelopes ({"error":{"code","message","details"}}) that
// isBrokerAgentNotFound / brokerErrorMessage / brokerErrorDetails decode, so
// 64KiB leaves two orders of magnitude of headroom for legitimate bodies
// while bounding what a misbehaving or compromised broker can make the hub
// buffer per failed request. A body over the
// cap is truncated; JSON decoding of it then fails and callers fall back to
// the status code, which is the safe behaviour for an oversized error.
const maxBrokerErrorBodyBytes = 64 << 10

func brokerHTTPError(brokerID string, resp *http.Response) error {
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxBrokerErrorBodyBytes))
	return newBrokerStatusError(brokerID, resp.StatusCode, respBody, resp.Header.Get("Retry-After"))
}

func (t *brokerHTTPTransport) CreateAgent(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agents", strings.TrimSuffix(brokerEndpoint, "/"))
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w (%w)", err, errStartRequestNotSent)
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, brokerHTTPError(brokerID, resp)
	}
	var result RemoteAgentResponse
	if err := t.decodeResponse(resp, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// maxBrokerStartGatherResponseBytes bounds how much of a broker's HTTP 202
// start/restart gather response body the Hub buffers in memory.
const maxBrokerStartGatherResponseBytes = 1 << 20 // 1 MiB

func readBoundedBrokerResponse(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("broker response body exceeds %d bytes", limit)
	}
	return raw, nil
}

// decodeStartGatherResponse disambiguates HTTP 202 Accepted payloads from
// broker POST /start and POST /restart when GatherEnv or CheckEnvOnly was sent
// (ptone/scion#6101, ptone/scion#6109).
func decodeStartGatherResponse(body []byte, gatherEnv, checkEnvOnly bool) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	if checkEnvOnly {
		var agentResp RemoteAgentResponse
		if err := json.Unmarshal(body, &agentResp); err == nil && (agentResp.Agent != nil || agentResp.LaunchPending) {
			return nil, nil, fmt.Errorf("broker returned start response for checkEnvOnly request")
		}
		var envReqs RemoteEnvRequirementsResponse
		if err := json.Unmarshal(body, &envReqs); err != nil {
			return nil, nil, err
		}
		return nil, &envReqs, nil
	}
	var agentResp RemoteAgentResponse
	agentErr := json.Unmarshal(body, &agentResp)
	if gatherEnv {
		var envReqs RemoteEnvRequirementsResponse
		if envErr := json.Unmarshal(body, &envReqs); envErr == nil && len(envReqs.Needs) > 0 && agentResp.Agent == nil && !agentResp.LaunchPending {
			return nil, &envReqs, nil
		}
	}
	if agentErr != nil {
		return nil, nil, agentErr
	}
	return &agentResp, nil, nil
}

func (t *brokerHTTPTransport) StartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, error) {
	extras.GatherEnv = false
	extras.CheckEnvOnly = false
	resp, _, err := t.StartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
	return resp, err
}

func (t *brokerHTTPTransport) StartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/start", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if projectID != "" {
		endpoint += "?projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRunIDURL(endpoint, extras.RunID)
	endpoint = withDispatchAgentIDURL(ctx, endpoint)
	payload := map[string]interface{}{}
	if task != "" {
		payload["task"] = task
	}
	if projectPath != "" {
		payload["projectPath"] = projectPath
	}
	if projectSlug != "" {
		payload["projectSlug"] = projectSlug
	}
	if harnessConfig != "" {
		payload["harnessConfig"] = harnessConfig
	}
	if harnessConfigID != "" {
		payload["harnessConfigId"] = harnessConfigID
	}
	if harnessConfigHash != "" {
		payload["harnessConfigHash"] = harnessConfigHash
	}
	if len(resolvedEnv) > 0 {
		payload["resolvedEnv"] = resolvedEnv
	}
	if len(resolvedSecrets) > 0 {
		payload["resolvedSecrets"] = resolvedSecrets
	}
	if inlineConfig != nil {
		payload["inlineConfig"] = inlineConfig
	}
	if len(sharedDirs) > 0 {
		payload["sharedDirs"] = sharedDirs
	}
	if sharedWorkspace {
		payload["sharedWorkspace"] = true
	}
	if resume {
		payload["resume"] = true
	}
	// Carry the same dispatch-time metadata create sends, so the broker can
	// attach a working skill resolver and recreate the workspace on every
	// path that can reach ProvisionAgent, not just create.
	applyStartExtras(payload, extras)

	var body []byte
	if len(payload) > 0 {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal request: %w (%w)", err, errStartRequestNotSent)
		}
	}

	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, nil, brokerHTTPError(brokerID, resp)
	}

	if !extras.GatherEnv && !extras.CheckEnvOnly {
		var result RemoteAgentResponse
		if err := t.decodeResponseWithSnippet(brokerID, resp, &result); err != nil {
			return nil, nil, err
		}
		return &result, nil, nil
	}

	rawBody, err := readBoundedBrokerResponse(resp.Body, maxBrokerStartGatherResponseBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read response body: %w", err)
	}
	agentResp, envReqs, err := decodeStartGatherResponse(rawBody, extras.GatherEnv, extras.CheckEnvOnly)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return agentResp, envReqs, nil
}

func (t *brokerHTTPTransport) StopAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/stop", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if query := stopAgentQuery(ctx, projectID, runID); query != "" {
		endpoint += "?" + query
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return stopAgentError(brokerHTTPError(brokerID, resp), runID)
	}
	return nil
}

func (t *brokerHTTPTransport) RestartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, error) {
	extras.GatherEnv = false
	extras.CheckEnvOnly = false
	resp, _, err := t.RestartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
	return resp, err
}

func (t *brokerHTTPTransport) RestartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/restart", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if projectID != "" {
		endpoint += "?projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRunIDURL(endpoint, extras.RunID)
	endpoint = withRecordedRuntimeURL(ctx, endpoint)
	payload := map[string]interface{}{}
	if len(resolvedEnv) > 0 {
		payload["resolvedEnv"] = resolvedEnv
	}
	// Carry the same dispatch-time metadata the create/start paths send, so
	// the broker can attach a working skill resolver when restart
	// (re-)provisions the agent.
	applyStartExtras(payload, extras)
	var body []byte
	if len(payload) > 0 {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal restart request: %w", err)
		}
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, nil, brokerHTTPError(brokerID, resp)
	}
	if !extras.GatherEnv {
		// The broker answers a restart with the entry it started (or found
		// still running), including its run ID. An empty or undecodable body
		// (an older broker) is not an error: the restart succeeded.
		var result RemoteAgentResponse
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return nil, nil, nil
		}
		return &result, nil, nil
	}
	rawBody, err := readBoundedBrokerResponse(resp.Body, maxBrokerStartGatherResponseBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read restart response body: %w", err)
	}
	agentResp, envReqs, err := decodeStartGatherResponse(rawBody, extras.GatherEnv, false)
	if err != nil {
		return nil, nil, nil
	}
	return agentResp, envReqs, nil
}

// resetAuthBody builds the broker reset-auth request body. The transport
// token is included only when the hub minted one.
func resetAuthBody(token, transportToken string) map[string]string {
	body := map[string]string{"token": token}
	if transportToken != "" {
		body["transportToken"] = transportToken
	}
	return body
}

func (t *brokerHTTPTransport) ResetAuthAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, token, transportToken string) error {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/reset-auth", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if projectID != "" {
		endpoint += "?projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRecordedRuntimeURL(ctx, endpoint)
	body, err := json.Marshal(resetAuthBody(token, transportToken))
	if err != nil {
		return fmt.Errorf("failed to marshal reset-auth request: %w", err)
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return brokerHTTPError(brokerID, resp)
	}
	return nil
}

func (t *brokerHTTPTransport) DeleteAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, opts DeleteAgentOptions) error {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s?%s",
		strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID), deleteAgentQuery(ctx, projectID, opts))

	resp, err := t.doRequest(ctx, brokerID, http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		// A 404 is an idempotent success unless the broker refused a
		// run-scoped delete because another run holds the name
		// (deleteAgentError, ptone/scion#3080).
		return deleteAgentError(brokerHTTPError(brokerID, resp), opts.RunID)
	}
	return nil
}

// marshalBrokerMessageRequest builds and JSON-encodes the hub-to-broker
// POST /api/v1/agents/{id}/message body. When structuredMsg carries a
// pre-rendered DeliveryText, the rendered text is promoted to the top-level
// delivery_text field and omitted from the nested structured_message copy
// (along with structured_message.msg) so the text is sent once instead of
// three times, keeping near-1 MiB messages under the broker's 2 MiB HMAC
// signed-body cap (ptone/scion#9877). HTML escaping is disabled so '<', '>',
// and '&' are not expanded 6x into \u003c/\u003e/\u0026.
func marshalBrokerMessageRequest(ctx context.Context, projectID, message string, interrupt bool, structuredMsg *messages.StructuredMessage) ([]byte, error) {
	reqBody := map[string]interface{}{
		"interrupt": interrupt,
	}
	if projectID != "" {
		reqBody["project_id"] = projectID
	}
	if structuredMsg != nil {
		if structuredMsg.DeliveryText != "" {
			// Shallow copy so the caller's StructuredMessage is untouched.
			// Retain non-body metadata (sender, recipient, type, etc.) for
			// broker lifecycle logging while avoiding 3x text duplication.
			wireMsg := *structuredMsg
			wireMsg.Msg = ""
			wireMsg.DeliveryText = ""
			reqBody["structured_message"] = &wireMsg
			reqBody["delivery_text"] = structuredMsg.DeliveryText
		} else {
			reqBody["structured_message"] = structuredMsg
		}
	} else {
		reqBody["message"] = message
	}
	// #1820: carry the persisted hub message ID so the broker can report a
	// buffered-delivery failure back against the right row.
	if msgID := dispatchMessageIDFromContext(ctx); msgID != "" {
		reqBody["message_id"] = msgID
	}
	// ptone/scion#4596: the attachments the broker downloads and writes into
	// the agent's home before delivering the text.
	if wire := dispatchAttachmentsFromContext(ctx); len(wire) > 0 {
		reqBody["attachments"] = wire
		if days := dispatchRetentionFromContext(ctx); days > 0 {
			reqBody["attachment_retention_days"] = days
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(reqBody); err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func (t *brokerHTTPTransport) MessageAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/message", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if projectID != "" {
		endpoint += "?projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRecordedRuntimeURL(ctx, endpoint)

	body, err := marshalBrokerMessageRequest(ctx, projectID, message, interrupt, structuredMsg)
	if err != nil {
		return err
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return brokerHTTPError(brokerID, resp)
	}
	return nil
}

func (t *brokerHTTPTransport) InterruptAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, cancelStatusRelay bool) error {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/interrupt", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if projectID != "" {
		endpoint += "?projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRecordedRuntimeURL(ctx, endpoint)

	body, err := json.Marshal(struct {
		ProjectID         string `json:"project_id,omitempty"`
		CancelStatusRelay bool   `json:"cancel_status_relay,omitempty"`
	}{
		ProjectID:         projectID,
		CancelStatusRelay: cancelStatusRelay,
	})
	if err != nil {
		return fmt.Errorf("failed to marshal interrupt request: %w", err)
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return fmt.Errorf("failed to send interrupt request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnprocessableEntity {
		return fmt.Errorf("%w: %w", agentinterrupt.ErrUnsupported, brokerHTTPError(brokerID, resp))
	}
	if resp.StatusCode >= 400 {
		return brokerHTTPError(brokerID, resp)
	}
	return nil
}

// maxKeysResponseBodyBytes bounds how much of a broker's keys response body
// ExecuteKeys will read. agentkeys.BrokerResult is a small, fixed-shape JSON
// value (operation_id, outcome, an optional human-readable message that must
// never carry key content); this ceiling gives generous headroom over that
// shape's realistic worst case while bounding memory use against a
// misbehaving or compromised broker that returns an arbitrarily large
// response. A response that is truncated by this limit will simply fail to
// parse as a BrokerResult, which decodeBrokerKeysResponse already treats as
// an honest "outcome unknown" rather than a false success or a crash.
const maxKeysResponseBodyBytes = 64 * 1024

// ExecuteKeys dispatches a typed keys request to a runtime broker's dedicated
// keys route directly over HTTP. It is single-attempt (no retry, no redirect
// following via keysClient) and returns agentkeys.ErrNotDispatched only for
// failures proven to have occurred before any bytes reached the broker; see
// classifyKeysSendError.
func (t *brokerHTTPTransport) ExecuteKeys(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req agentkeys.BrokerRequest) (agentkeys.BrokerResult, error) {
	if brokerEndpoint == "" || !strings.Contains(brokerEndpoint, "://") {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: runtime broker %q has no HTTP endpoint configured (control channel may be required)", agentkeys.ErrNotDispatched, brokerID)
	}
	// Transport policy (brokerEndpointTransportError): keystrokes can carry
	// typed secrets. Nothing is sent, so the keys are reported not
	// dispatched.
	if err := brokerEndpointTransportError(brokerID, brokerEndpoint); err != nil {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: %w", agentkeys.ErrNotDispatched, err)
	}

	// The broker compares ExecuteBefore against its own UTC clock; a caller
	// that marshaled a non-UTC time.Time would encode its local zone offset
	// instead, per BrokerRequest.ExecuteBefore's doc comment.
	req.ExecuteBefore = req.ExecuteBefore.UTC()
	body, err := json.Marshal(req)
	if err != nil {
		// Proven before anything was sent: no request was ever constructed.
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: failed to marshal keys request: %w", agentkeys.ErrNotDispatched, err)
	}

	path := strings.ReplaceAll(agentkeys.BrokerRoutePath, "{id}", url.PathEscape(agentSlug))
	endpoint := fmt.Sprintf("%s%s?%s=%s", strings.TrimSuffix(brokerEndpoint, "/"), path,
		agentkeys.BrokerProjectIDQueryParam, url.QueryEscape(req.ProjectID))
	endpoint = withRecordedRuntimeURL(ctx, endpoint)

	httpReq, err := http.NewRequestWithContext(ctx, agentkeys.BrokerRouteMethod, endpoint, bytes.NewReader(body))
	if err != nil {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: failed to create request: %w", agentkeys.ErrNotDispatched, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if t.signer != nil {
		if err := t.signer.Sign(ctx, httpReq, brokerID); err != nil {
			if t.debug {
				slog.Warn("Failed to sign keys request", "brokerID", brokerID, "error", err)
			}
			// A signing failure (e.g. missing/expired broker secret) never
			// puts a byte on the wire.
			return agentkeys.BrokerResult{}, fmt.Errorf("%w: failed to sign request: %w", agentkeys.ErrNotDispatched, err)
		}
	}

	// http.NewRequestWithContext populates GetBody for a []byte-backed
	// reader so the net/http machinery can re-read the body for a transparent
	// resend. Over HTTP/2, http2shouldRetryRequest resends the request on a
	// new stream after a RST_STREAM(PROTOCOL_ERROR) whenever GetBody != nil
	// (golang/go#47635) — a replay the broker may already have started
	// executing, underneath this adapter's own single-attempt logic. Clearing
	// GetBody removes that retry path: HTTP/2 then only retries on
	// errClientConnUnusable, which is itself proven pre-send (the connection
	// was never usable), and the graceful-GOAWAY-then-resend case is instead
	// surfaced as an uncertain (keys_outcome_unknown) send error, which is the
	// honest answer per contract §4.3. Do not "fix" this by adding an
	// idempotency header instead: that would make HTTP/1.1 treat the request
	// as safely replayable too, which is the opposite of what this needs.
	//
	// This is set last, immediately before Do, after every other request
	// mutation (including signing): today's HMAC signer only reads and
	// restores Body and never touches GetBody, but setting this earlier would
	// silently stop protecting against a future signer that rebuilds the
	// request (e.g. via http.NewRequest) or otherwise repopulates GetBody.
	httpReq.GetBody = nil

	if t.debug {
		slog.Debug("Outgoing keys request to broker", "method", agentkeys.BrokerRouteMethod, "endpoint", endpoint)
	}

	// Record whether the transport ever handed this request a connection.
	// Until GotConn fires, net/http has not written a single byte of the
	// request (HTTP/1 calls it from getConn before writeLoop sees the
	// request; HTTP/2 calls it before cc.RoundTrip encodes any frame), so a
	// failure with no connection is proven pre-send. This covers the cases
	// a bare dial *net.OpError does not: a dial still pending when the
	// request context or the client timeout expires (net/http then returns
	// only the context error), and a TLS handshake failure.
	var gotConn atomic.Bool
	httpReq = httpReq.WithContext(httptrace.WithClientTrace(httpReq.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
	}))

	resp, err := t.keysClient.Do(httpReq)
	if err != nil {
		return agentkeys.BrokerResult{}, classifyKeysSendError(err, gotConn.Load())
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxKeysResponseBodyBytes))
	if err != nil {
		return agentkeys.BrokerResult{}, fmt.Errorf("keys: failed to read broker response: %w", err)
	}
	return decodeBrokerKeysResponse(resp.StatusCode, respBody, req.OperationID)
}

// DispatchArtifactAppReference sends a typed POST /api/v1/agents/{agent}/app-reference
// request over authenticated HTTP (single attempt, no redirects, bounded response).
func (t *brokerHTTPTransport) DispatchArtifactAppReference(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, ref artifactapps.AppReferenceDelivery) (artifactapps.DeliveryOutcome, error) {
	if brokerEndpoint == "" || !strings.Contains(brokerEndpoint, "://") {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}
	if err := brokerEndpointTransportError(brokerID, brokerEndpoint); err != nil {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}

	wireReq := agentcontrol.BrokerAppReferenceRequest{
		V:          ref.V,
		ProjectID:  ref.ProjectID,
		AgentID:    ref.AgentID,
		RunID:      ref.RunID,
		ArtifactID: ref.ArtifactID,
		RequestID:  ref.RequestID,
		DeliveryID: ref.DeliveryID,
		LeaseID:    ref.LeaseID,
		ExpiresAt:  ref.ExpiresAt.UTC(),
	}
	body, err := json.Marshal(wireReq)
	if err != nil || len(body) > agentcontrol.MaxAppReferenceRequestBytes {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}

	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/%s?projectId=%s",
		strings.TrimSuffix(brokerEndpoint, "/"),
		url.PathEscape(agentSlug),
		api.AgentActionAppReference,
		url.QueryEscape(ref.ProjectID),
	)
	endpoint = withRecordedRuntimeURL(ctx, endpoint)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if t.signer != nil {
		if err := t.signer.Sign(ctx, httpReq, brokerID); err != nil {
			return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
		}
	}
	httpReq.GetBody = nil

	var gotConn atomic.Bool
	httpReq = httpReq.WithContext(httptrace.WithClientTrace(httpReq.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
	}))

	resp, err := t.keysClient.Do(httpReq)
	if err != nil {
		if !gotConn.Load() {
			return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
		}
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryAmbiguous}, nil
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, agentcontrol.MaxAppReferenceRequestBytes))
	if err != nil {
		return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryAmbiguous}, nil
	}
	return artifactapps.DecodeBrokerAppReferenceOutcome(resp.StatusCode, respBody)
}

// classifyKeysSendError turns a transport-level send failure into
// agentkeys.ErrNotDispatched only when the failure provably occurred before
// any bytes reached the broker: either the transport never obtained a
// connection for the request (gotConn is false: a refused or still-pending
// dial, a DNS failure, a TLS handshake failure, or the request context
// expiring while waiting for a connection), or the error is itself a dial
// failure. Any other transport error (a timeout waiting for a response, a
// connection reset while reading one, a write failure on an established
// connection) does not prove the broker never received or began acting on
// the request, so it must not be reported as a definite non-dispatch: it is
// returned as a plain, unclassified error instead, which
// agentkeys.ClassifyDispatchError maps to OutcomeKeysOutcomeUnknown — the
// honest "may have run" outcome required by
// .design/agent-keys-contract.md §2.5/§4.3.
//
// The Op == "dial" clause only matters when gotConn is true: the transport
// handed the request a connection that proved unusable before any write
// (an HTTP/2 errClientConnUnusable retry) and the replacement dial then
// failed, which is still pre-send. Do not remove it as redundant or widen
// it to other ops.
func classifyKeysSendError(err error, gotConn bool) error {
	var opErr *net.OpError
	if !gotConn || (errors.As(err, &opErr) && opErr.Op == "dial") {
		return fmt.Errorf("%w: %w", agentkeys.ErrNotDispatched, err)
	}
	return fmt.Errorf("keys: uncertain dispatch outcome: %w", err)
}

func (t *brokerHTTPTransport) CheckAgentPrompt(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string) (bool, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/has-prompt", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if projectID != "" {
		endpoint += "?projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRecordedRuntimeURL(ctx, endpoint)
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return false, brokerHTTPError(brokerID, resp)
	}
	var result HasPromptResponse
	if err := t.decodeResponse(resp, &result); err != nil {
		return false, err
	}
	return result.HasPrompt, nil
}

func (t *brokerHTTPTransport) CreateAgentWithGather(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agents", strings.TrimSuffix(brokerEndpoint, "/"))
	body, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal request: %w (%w)", err, errStartRequestNotSent)
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, nil, brokerHTTPError(brokerID, resp)
	}

	if resp.StatusCode == http.StatusAccepted {
		var envReqs RemoteEnvRequirementsResponse
		if err := t.decodeResponse(resp, &envReqs); err != nil {
			return nil, nil, fmt.Errorf("failed to decode env requirements: %w", err)
		}
		return nil, &envReqs, nil
	}

	var result RemoteAgentResponse
	if err := t.decodeResponse(resp, &result); err != nil {
		return nil, nil, err
	}
	return &result, nil, nil
}

func (t *brokerHTTPTransport) GetAgentLogs(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, tail int) (string, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/logs", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	sep := "?"
	if tail > 0 {
		endpoint += fmt.Sprintf("?tail=%d", tail)
		sep = "&"
	}
	if projectID != "" {
		endpoint += sep + "projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRecordedRuntimeURL(ctx, endpoint)
	resp, err := t.doRequest(ctx, brokerID, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return "", brokerHTTPError(brokerID, resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}
	return string(body), nil
}

func (t *brokerHTTPTransport) ExecAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, command []string, timeout int) (string, int, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agents/%s/exec", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(agentID))
	if projectID != "" {
		endpoint += "?projectId=" + url.QueryEscape(projectID)
	}
	endpoint = withRecordedRuntimeURL(ctx, endpoint)

	body, err := json.Marshal(map[string]interface{}{
		"command": command,
		"timeout": timeout,
	})
	if err != nil {
		return "", 0, fmt.Errorf("failed to marshal request: %w", err)
	}

	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return "", 0, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return "", 0, brokerHTTPError(brokerID, resp)
	}

	var result struct {
		Output   string `json:"output"`
		ExitCode int    `json:"exitCode"`
	}
	if err := t.decodeResponse(resp, &result); err != nil {
		return "", 0, err
	}
	return result.Output, result.ExitCode, nil
}

// BrokerUnsupportedError indicates that a broker responded but does not support
// the requested endpoint (e.g. an old broker that hasn't been upgraded yet).
type BrokerUnsupportedError struct {
	StatusCode int
}

func (e *BrokerUnsupportedError) Error() string {
	return fmt.Sprintf("broker does not support this endpoint (HTTP %d)", e.StatusCode)
}

// BrokerImageStatusResponse is the response from a broker's /api/v1/images/status endpoint.
type BrokerImageStatusResponse struct {
	LocalShort *BrokerImageEntityState `json:"local_short,omitempty"`
	LocalLong  *BrokerImageEntityState `json:"local_long,omitempty"`
}

// BrokerImageEntityState describes the local state of a single image entity on a broker.
type BrokerImageEntityState struct {
	Exists bool   `json:"exists"`
	Hash   string `json:"hash,omitempty"`
}

func (t *brokerHTTPTransport) ImageStatus(ctx context.Context, brokerID, brokerEndpoint, shortImage, longImage string) (*BrokerImageStatusResponse, error) {
	query := url.Values{}
	if shortImage != "" {
		query.Set("short", shortImage)
	}
	if longImage != "" {
		query.Set("long", longImage)
	}
	endpoint := fmt.Sprintf("%s/api/v1/images/status?%s", strings.TrimSuffix(brokerEndpoint, "/"), query.Encode())

	resp, err := t.doRequest(ctx, brokerID, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, &BrokerUnsupportedError{StatusCode: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("broker returned status %d", resp.StatusCode)
	}

	var result BrokerImageStatusResponse
	if err := t.decodeResponse(resp, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (t *brokerHTTPTransport) PullImage(ctx context.Context, brokerID, brokerEndpoint, image string) error {
	endpoint := fmt.Sprintf("%s/api/v1/images/pull", strings.TrimSuffix(brokerEndpoint, "/"))
	body, err := json.Marshal(map[string]string{"image": image})
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return brokerHTTPError(brokerID, resp)
	}
	return nil
}

func (t *brokerHTTPTransport) DeleteImage(ctx context.Context, brokerID, brokerEndpoint, image string) error {
	endpoint := fmt.Sprintf("%s/api/v1/images/local", strings.TrimSuffix(brokerEndpoint, "/"))
	body, err := json.Marshal(map[string]string{"image": image})
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodDelete, endpoint, body)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return brokerHTTPError(brokerID, resp)
	}
	return nil
}

func (t *brokerHTTPTransport) CleanupProject(ctx context.Context, brokerID, brokerEndpoint, projectSlug, projectID string) error {
	endpoint := fmt.Sprintf("%s/api/v1/projects/%s", strings.TrimSuffix(brokerEndpoint, "/"), url.PathEscape(projectSlug))
	if projectID != "" {
		endpoint += "?project_id=" + url.QueryEscape(projectID)
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		return brokerHTTPError(brokerID, resp)
	}
	return nil
}

const maxSnapshotResponseBodyBytes = 64 << 10

// brokerSnapshotTagWireRequest is the strict wire body sent to Runtime Broker's
// POST /api/v1/agents/{id}/snapshot-tag (which rejects unknown fields; Force is
// Hub-only policy).
type brokerSnapshotTagWireRequest struct {
	Name      string `json:"name"`
	Published bool   `json:"published,omitempty"`
}

// brokerSnapshotClient is implemented by AuthenticatedBrokerClient,
// HTTPRuntimeBrokerClient, ControlChannelBrokerClient, and HybridBrokerClient.
// Keeping it separate from RuntimeBrokerClient leaves existing test doubles
// unchanged.
type brokerSnapshotClient interface {
	SnapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error)
	RevertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error
}

var errSnapshotNotSupported = errors.New("runtime broker client does not support snapshot operations")

func snapshotTagAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/%s", url.PathEscape(agentID), api.AgentActionSnapshotTag)
}

func revertAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/%s", url.PathEscape(agentID), api.AgentActionRevert)
}

func (t *brokerHTTPTransport) snapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	body, err := json.Marshal(brokerSnapshotTagWireRequest{Name: req.Name, Published: req.Published})
	if err != nil {
		return nil, fmt.Errorf("marshal snapshot-tag request: %w", err)
	}
	endpoint := strings.TrimSuffix(brokerEndpoint, "/") + snapshotTagAgentPath(agentID)
	if query := stopAgentQuery(ctx, projectID, runID); query != "" {
		endpoint += "?" + query
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("failed to send snapshot-tag request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, stopAgentError(brokerHTTPError(brokerID, resp), runID)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshotResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read snapshot-tag response: %w", err)
	}
	var info SnapshotTagInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("decode snapshot-tag response: %w", err)
	}
	return &info, nil
}

func (t *brokerHTTPTransport) revertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	endpoint := strings.TrimSuffix(brokerEndpoint, "/") + revertAgentPath(agentID)
	if query := stopAgentQuery(ctx, projectID, runID); query != "" {
		endpoint += "?" + query
	}
	resp, err := t.doRequest(ctx, brokerID, http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to send revert request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return stopAgentError(brokerHTTPError(brokerID, resp), runID)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxSnapshotResponseBodyBytes))
	return nil
}
