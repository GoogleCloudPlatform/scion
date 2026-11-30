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

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Config holds the runtime parameters for the MCP events probe.
type Config struct {
	MCPURL            string
	Token             string
	FederationToken   string
	Project           string
	Agent             string
	ConversationID    string
	Cursor            string
	Filter            string
	SendTriggers      bool
	AllowInsecureHTTP bool
	EventTimeout      time.Duration
	HeartbeatTimeout  time.Duration
	TerminateTimeout  time.Duration
	ResumeTotal       int
	ResumeKillAfter   int
	ExpectReason      string
	ExpectSubstring   string

	// Optional Hub API revocation settings for scenario B7.
	// HubSessionToken must be an interactive/session token belonging to the
	// owner of RevokeTokenID (POST /api/v1/auth/tokens/{id}/revoke refuses UATs).
	HubURL          string
	HubSessionToken string
	RevokeTokenID   string

	// Optional hooks for unit testing or custom orchestration.
	HTTPClient *http.Client
	OnTrigger  func(ctx context.Context, seq int) error
	OnRevoke   func(ctx context.Context) error
	Logf       func(format string, args ...any)
}

// ConfigFromEnv populates a Config from standard environment variables.
func ConfigFromEnv() Config {
	filter := strings.TrimSpace(os.Getenv("SCION_MCP_FILTER"))
	if filter == "" {
		filter = "others"
	}
	hubSession := strings.TrimSpace(os.Getenv("SCION_HUB_SESSION_TOKEN"))
	if hubSession == "" {
		hubSession = strings.TrimSpace(os.Getenv("SCION_HUB_TOKEN"))
	}
	return Config{
		MCPURL:           strings.TrimSpace(os.Getenv("SCION_MCP_URL")),
		Token:            strings.TrimSpace(os.Getenv("SCION_MCP_TOKEN")),
		FederationToken:  strings.TrimSpace(os.Getenv("SCION_MCP_FEDERATION_TOKEN")),
		Project:          strings.TrimSpace(os.Getenv("SCION_MCP_PROJECT")),
		Agent:            strings.TrimSpace(os.Getenv("SCION_MCP_AGENT")),
		ConversationID:   strings.TrimSpace(os.Getenv("SCION_MCP_CONVERSATION")),
		Cursor:           strings.TrimSpace(os.Getenv("SCION_MCP_CURSOR")),
		Filter:           filter,
		EventTimeout:     20 * time.Second,
		HeartbeatTimeout: 45 * time.Second,
		TerminateTimeout: 45 * time.Second,
		ResumeTotal:      2,
		ResumeKillAfter:  1,
		HubURL:           strings.TrimSpace(os.Getenv("SCION_HUB_URL")),
		HubSessionToken:  hubSession,
		RevokeTokenID:    strings.TrimSpace(os.Getenv("SCION_MCP_TOKEN_ID")),
	}
}

// Validate checks that required fields are present and well-formed.
func (c Config) Validate() error {
	if c.MCPURL == "" {
		return errors.New("SCION_MCP_URL (or -url) is required")
	}
	if err := validateEndpointURL("SCION_MCP_URL", c.MCPURL, c.AllowInsecureHTTP); err != nil {
		return err
	}
	if c.Token == "" && c.FederationToken == "" {
		return errors.New("SCION_MCP_TOKEN (or SCION_MCP_FEDERATION_TOKEN) is required")
	}
	if c.Token != "" && c.FederationToken != "" {
		return errors.New("set only one of SCION_MCP_TOKEN or SCION_MCP_FEDERATION_TOKEN, not both")
	}
	if c.ConversationID == "" && (c.Project == "" || c.Agent == "") {
		return errors.New("set SCION_MCP_CONVERSATION or both SCION_MCP_PROJECT and SCION_MCP_AGENT")
	}
	if c.ResumeTotal < 2 {
		return fmt.Errorf("resume-total must be >= 2 (got %d)", c.ResumeTotal)
	}
	if c.ResumeKillAfter < 1 || c.ResumeKillAfter >= c.ResumeTotal {
		return fmt.Errorf("resume-kill-after must be in [1, %d) (got %d)", c.ResumeTotal, c.ResumeKillAfter)
	}

	// Validate optional B7 auto-revoke settings eagerly so misconfigurations
	// fail fast rather than returning 403/404 mid-stream.
	if c.HubURL != "" || c.HubSessionToken != "" || c.RevokeTokenID != "" {
		if c.HubURL == "" || c.RevokeTokenID == "" || c.HubSessionToken == "" {
			return errors.New("B7 auto-revoke requires all of SCION_HUB_URL, SCION_HUB_SESSION_TOKEN (owner session credential), and SCION_MCP_TOKEN_ID; omit all three to revoke externally with 'scion hub token revoke'")
		}
		if err := validateEndpointURL("SCION_HUB_URL", c.HubURL, c.AllowInsecureHTTP); err != nil {
			return err
		}
		if strings.HasPrefix(c.HubSessionToken, "scion_pat_") {
			return errors.New("SCION_HUB_SESSION_TOKEN must be an owner session credential, not a UAT (scion_pat_*); POST /api/v1/auth/tokens/{id}/revoke refuses UATs")
		}
	}
	return nil
}

// BudgetForScenarios returns a safe overall timeout covering the worst-case
// per-scenario waits plus connection headroom.
func (c Config) BudgetForScenarios(scenarios []string) time.Duration {
	var total time.Duration
	for _, sc := range scenarios {
		switch sc {
		case "b2":
			total += c.EventTimeout*2 + c.HeartbeatTimeout + 15*time.Second
		case "b3":
			total += c.EventTimeout*4 + 15*time.Second
		case "b7":
			total += c.EventTimeout + c.TerminateTimeout + 15*time.Second
		}
	}
	if total == 0 {
		return 3 * time.Minute
	}
	return total
}

func validateEndpointURL(name, raw string, allowInsecureHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s must be an absolute http(s) URL (got %q)", name, raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if allowInsecureHTTP || isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("%s uses plaintext http:// for non-loopback host %q; use https:// or pass -allow-insecure-http to override", name, u.Hostname())
	default:
		return fmt.Errorf("%s must use http or https scheme (got %q)", name, u.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c Config) authHeader() (string, string) {
	if c.FederationToken != "" {
		return mcpserver.HeaderFederationToken, c.FederationToken
	}
	return "Authorization", "Bearer " + c.Token
}

func (c Config) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c Config) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{}
}

// sseFrame is one JSON-RPC message received on an events/stream SSE response.
type sseFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int64           `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

type activeParams struct {
	Cursor      string `json:"cursor"`
	Truncated   bool   `json:"truncated"`
	HeartbeatMs int64  `json:"heartbeatMs"`
}

type heartbeatParams struct {
	Cursor string `json:"cursor"`
}

type terminatedParams struct {
	Reason string `json:"reason"`
	Error  *struct {
		Code    int64           `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

// Probe drives the MCP go-sdk client and events/stream SSE client against a
// live or fake MCP server.
type Probe struct {
	cfg Config
}

// NewProbe creates a Probe after validating cfg.
func NewProbe(cfg Config) (*Probe, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Probe{cfg: cfg}, nil
}

type staticHeaderRT struct {
	base  http.RoundTripper
	key   string
	value string
}

func (s *staticHeaderRT) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set(s.key, s.value)
	base := s.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// ConnectSDK initializes a go-sdk MCP session against Config.MCPURL.
func (p *Probe) ConnectSDK(ctx context.Context) (*mcp.ClientSession, error) {
	k, v := p.cfg.authHeader()
	baseClient := p.cfg.httpClient()
	hc := &http.Client{
		Transport: &staticHeaderRT{
			base:  baseClient.Transport,
			key:   k,
			value: v,
		},
	}
	cl := mcp.NewClient(&mcp.Implementation{Name: "scion-mcp-events-probe", Version: "1.0"}, nil)
	if err := mcp.AddSendingCustomMethod[*mcpserver.EventsListParams, *mcpserver.EventsListResult](cl, "events/list"); err != nil {
		return nil, fmt.Errorf("register events/list: %w", err)
	}
	if err := mcp.AddSendingCustomMethod[*mcpserver.EventsPollParams, *mcpserver.EventsPollResult](cl, "events/poll"); err != nil {
		return nil, fmt.Errorf("register events/poll: %w", err)
	}
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   p.cfg.MCPURL,
		HTTPClient: hc,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp connect: %w", err)
	}
	return sess, nil
}

// SendMessage calls the MCP send_message tool via the go-sdk session.
func (p *Probe) SendMessage(ctx context.Context, sess *mcp.ClientSession, convID, text string) (mcpserver.SendResult, error) {
	args := map[string]any{"text": text}
	if convID != "" {
		args["conversation_id"] = convID
	} else {
		args["project"] = p.cfg.Project
		args["agent"] = p.cfg.Agent
	}
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: args,
	})
	if err != nil {
		return mcpserver.SendResult{}, fmt.Errorf("call send_message: %w", err)
	}
	if res == nil || len(res.Content) == 0 {
		return mcpserver.SendResult{}, errors.New("send_message returned empty content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return mcpserver.SendResult{}, fmt.Errorf("send_message returned unexpected content type %T", res.Content[0])
	}
	if res.IsError {
		return mcpserver.SendResult{}, fmt.Errorf("send_message tool error: %s", tc.Text)
	}
	var out mcpserver.SendResult
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		return mcpserver.SendResult{}, fmt.Errorf("decode send_message result: %w", err)
	}
	return out, nil
}

// openStream sends a JSON-RPC events/stream POST and returns the HTTP response
// and a channel of decoded SSE JSON-RPC frames.
func (p *Probe) openStream(ctx context.Context, convID, cursor string) (*http.Response, <-chan sseFrame, error) {
	filter := p.cfg.Filter
	if filter == "" {
		filter = "others"
	}
	params := map[string]any{
		"name": mcpserver.EventNameConversationMessageCreated,
		"arguments": map[string]any{
			"conversation_id": convID,
			"filter":          filter,
		},
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	bodyBytes, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "events/stream",
		"params":  params,
	})
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.MCPURL, strings.NewReader(string(bodyBytes)))
	if err != nil {
		return nil, nil, err
	}
	k, v := p.cfg.authHeader()
	req.Header.Set(k, v)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Method", "events/stream")
	req.Header.Set("Mcp-Name", mcpserver.EventNameConversationMessageCreated)

	resp, err := p.cfg.httpClient().Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("POST events/stream: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, nil, fmt.Errorf("events/stream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return resp, readSSEFrames(resp.Body), nil
}

func readSSEFrames(body io.Reader) <-chan sseFrame {
	ch := make(chan sseFrame, 32)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		var dataLines []string
		emit := func() {
			if len(dataLines) == 0 {
				return
			}
			var f sseFrame
			if json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &f) == nil {
				ch <- f
			}
			dataLines = nil
		}
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				emit()
				continue
			}
			if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		emit()
	}()
	return ch
}

func nextFrame(ctx context.Context, ch <-chan sseFrame, timeout time.Duration) (sseFrame, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case f, ok := <-ch:
		if !ok {
			return sseFrame{}, io.EOF
		}
		return f, nil
	case <-timer.C:
		return sseFrame{}, fmt.Errorf("timed out after %s waiting for SSE frame", timeout)
	case <-ctx.Done():
		return sseFrame{}, ctx.Err()
	}
}

// B2Result records the observations from Scenario B2.
type B2Result struct {
	ConversationID  string
	ActiveCursor    string
	Nonce           string
	EventID         string
	EventCursor     string
	EventText       string
	EventLatency    time.Duration
	HeartbeatCursor string
}

// RunB2 executes design §9 B2: active -> correlated event (with latency) -> heartbeat.
func (p *Probe) RunB2(ctx context.Context) (B2Result, error) {
	sess, err := p.ConnectSDK(ctx)
	if err != nil {
		return B2Result{}, err
	}
	defer func() { _ = sess.Close() }()

	convID := p.cfg.ConversationID
	cursor := p.cfg.Cursor
	wantSubstring := p.cfg.ExpectSubstring
	var nonce string
	var triggerSentAt time.Time

	shouldSendTrigger := convID == "" || p.cfg.SendTriggers
	if shouldSendTrigger {
		nonce = fmt.Sprintf("b2-%d", time.Now().UnixNano())
		sent, err := p.SendMessage(ctx, sess, convID, "ping "+nonce)
		if err != nil {
			return B2Result{}, fmt.Errorf("B2 send trigger: %w", err)
		}
		convID = sent.ConversationID
		cursor = sent.Cursor
		triggerSentAt = time.Now()
		if wantSubstring == "" {
			wantSubstring = nonce
		}
		p.cfg.logf("B2: sent trigger 'ping %s' to conversation %s (cursor=%s)", nonce, convID, cursor)
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	resp, frames, err := p.openStream(streamCtx, convID, cursor)
	if err != nil {
		return B2Result{}, fmt.Errorf("B2 open stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// 1. Expect notifications/events/active.
	f, err := nextFrame(streamCtx, frames, p.cfg.EventTimeout)
	if err != nil {
		return B2Result{}, fmt.Errorf("B2 active: %w", err)
	}
	if f.Method != "notifications/events/active" {
		return B2Result{}, fmt.Errorf("B2: first frame method = %q, want notifications/events/active", f.Method)
	}
	var act activeParams
	if err := json.Unmarshal(f.Params, &act); err != nil {
		return B2Result{}, fmt.Errorf("B2 decode active: %w", err)
	}
	p.cfg.logf("B2: received active (cursor=%s, truncated=%v)", act.Cursor, act.Truncated)

	if p.cfg.OnTrigger != nil {
		if err := p.cfg.OnTrigger(streamCtx, 1); err != nil {
			return B2Result{}, fmt.Errorf("B2 trigger hook: %w", err)
		}
		if triggerSentAt.IsZero() {
			triggerSentAt = time.Now()
		}
	}

	// 2. Expect notifications/events/event correlated to wantSubstring (if set).
	res := B2Result{ConversationID: convID, ActiveCursor: act.Cursor, Nonce: nonce}
	eventDeadline := time.Now().Add(p.cfg.EventTimeout)
	for res.EventID == "" {
		rem := time.Until(eventDeadline)
		if rem <= 0 {
			if wantSubstring != "" {
				return B2Result{}, fmt.Errorf("B2: timed out after %s waiting for event matching %q", p.cfg.EventTimeout, wantSubstring)
			}
			return B2Result{}, fmt.Errorf("B2: timed out after %s waiting for notifications/events/event", p.cfg.EventTimeout)
		}
		f, err := nextFrame(streamCtx, frames, rem)
		if err != nil {
			return B2Result{}, fmt.Errorf("B2 event: %w", err)
		}
		switch f.Method {
		case "notifications/events/event":
			var occ mcpserver.EventOccurrence
			if err := json.Unmarshal(f.Params, &occ); err != nil {
				return B2Result{}, fmt.Errorf("B2 decode event: %w", err)
			}
			if wantSubstring != "" && !strings.Contains(occ.Data.Text, wantSubstring) {
				p.cfg.logf("B2: skipping unrelated event id=%s (text does not match %q)", occ.EventID, wantSubstring)
				continue
			}
			res.EventID = occ.EventID
			res.EventCursor = occ.Cursor
			res.EventText = occ.Data.Text
			if !occ.Timestamp.IsZero() {
				if d := time.Since(occ.Timestamp); d >= 0 {
					res.EventLatency = d
				}
			} else if !triggerSentAt.IsZero() {
				res.EventLatency = time.Since(triggerSentAt)
			}
			p.cfg.logf("B2: received correlated event id=%s cursor=%s delivery_latency=%s", occ.EventID, occ.Cursor, res.EventLatency.Round(time.Millisecond))
		case "notifications/events/heartbeat":
			continue
		default:
			return B2Result{}, fmt.Errorf("B2: unexpected frame %q while waiting for event", f.Method)
		}
	}

	// 3. Expect notifications/events/heartbeat.
	hbDeadline := time.Now().Add(p.cfg.HeartbeatTimeout)
	for {
		rem := time.Until(hbDeadline)
		if rem <= 0 {
			return B2Result{}, fmt.Errorf("B2: timed out after %s waiting for notifications/events/heartbeat", p.cfg.HeartbeatTimeout)
		}
		f, err := nextFrame(streamCtx, frames, rem)
		if err != nil {
			return B2Result{}, fmt.Errorf("B2 heartbeat: %w", err)
		}
		if f.Method == "notifications/events/heartbeat" {
			var hb heartbeatParams
			if err := json.Unmarshal(f.Params, &hb); err != nil {
				return B2Result{}, fmt.Errorf("B2 decode heartbeat: %w", err)
			}
			res.HeartbeatCursor = hb.Cursor
			p.cfg.logf("B2: received heartbeat (cursor=%s)", hb.Cursor)
			return res, nil
		}
		if f.Method == "notifications/events/event" {
			continue
		}
		return B2Result{}, fmt.Errorf("B2: unexpected frame %q while waiting for heartbeat", f.Method)
	}
}

// B3Result records the observations from Scenario B3.
type B3Result struct {
	ConversationID   string
	BeforeKillIDs    []string
	AfterResumeIDs   []string
	ResumeCursor     string
	TotalUniqueCount int
}

// RunB3 executes design §9 B3: kill the client mid-stream after N events,
// reconnect with the last cursor, and receive subsequent events without loss
// (deduplicating any at-least-once duplicates by eventId).
//
// When driving an echo responder (SCION_MCP_PROJECT+SCION_MCP_AGENT, or
// -send-triggers with SCION_MCP_CONVERSATION), B3 sends the first ping before
// stream 1 and sends a post-kill ping with a fresh nonce AFTER killing stream 1
// and BEFORE opening stream 2. That way it tolerates responders that emit
// several replies to one ping or coalesce multiple pings into one reply.
func (p *Probe) RunB3(ctx context.Context) (B3Result, error) {
	sess, err := p.ConnectSDK(ctx)
	if err != nil {
		return B3Result{}, err
	}
	defer func() { _ = sess.Close() }()

	convID := p.cfg.ConversationID
	cursor := p.cfg.Cursor
	shouldSendTriggers := convID == "" || p.cfg.SendTriggers
	nonce := fmt.Sprintf("b3-%d", time.Now().UnixNano())

	if shouldSendTriggers {
		sent, err := p.SendMessage(ctx, sess, convID, "ping "+nonce+"-pre")
		if err != nil {
			return B3Result{}, fmt.Errorf("B3 send pre-kill trigger: %w", err)
		}
		convID = sent.ConversationID
		cursor = sent.Cursor
		p.cfg.logf("B3: sent pre-kill trigger 'ping %s-pre' to conversation %s (start cursor=%s)", nonce, convID, cursor)
	}

	seen := make(map[string]bool)
	res := B3Result{ConversationID: convID}

	// Stream 1: receive ResumeKillAfter unique events, then kill the stream.
	s1Ctx, s1Cancel := context.WithCancel(ctx)
	resp1, frames1, err := p.openStream(s1Ctx, convID, cursor)
	if err != nil {
		s1Cancel()
		return B3Result{}, fmt.Errorf("B3 stream 1 open: %w", err)
	}

	f, err := nextFrame(s1Ctx, frames1, p.cfg.EventTimeout)
	if err != nil {
		s1Cancel()
		_ = resp1.Body.Close()
		return B3Result{}, fmt.Errorf("B3 stream 1 active: %w", err)
	}
	if f.Method != "notifications/events/active" {
		s1Cancel()
		_ = resp1.Body.Close()
		return B3Result{}, fmt.Errorf("B3 stream 1: first frame = %q, want notifications/events/active", f.Method)
	}

	if p.cfg.OnTrigger != nil {
		for i := 1; i <= p.cfg.ResumeTotal; i++ {
			if err := p.cfg.OnTrigger(s1Ctx, i); err != nil {
				s1Cancel()
				_ = resp1.Body.Close()
				return B3Result{}, fmt.Errorf("B3 trigger hook %d: %w", i, err)
			}
		}
	}

	var lastCursor string
	deadline1 := time.Now().Add(p.cfg.EventTimeout)
	for len(res.BeforeKillIDs) < p.cfg.ResumeKillAfter {
		rem := time.Until(deadline1)
		if rem <= 0 {
			s1Cancel()
			_ = resp1.Body.Close()
			return B3Result{}, fmt.Errorf("B3 stream 1: timed out waiting for %d events (got %d)", p.cfg.ResumeKillAfter, len(res.BeforeKillIDs))
		}
		f, err := nextFrame(s1Ctx, frames1, rem)
		if err != nil {
			s1Cancel()
			_ = resp1.Body.Close()
			return B3Result{}, fmt.Errorf("B3 stream 1 event: %w", err)
		}
		if f.Method == "notifications/events/heartbeat" {
			continue
		}
		if f.Method != "notifications/events/event" {
			s1Cancel()
			_ = resp1.Body.Close()
			return B3Result{}, fmt.Errorf("B3 stream 1: unexpected frame %q", f.Method)
		}
		var occ mcpserver.EventOccurrence
		if err := json.Unmarshal(f.Params, &occ); err != nil {
			s1Cancel()
			_ = resp1.Body.Close()
			return B3Result{}, fmt.Errorf("B3 stream 1 decode event: %w", err)
		}
		if !seen[occ.EventID] {
			seen[occ.EventID] = true
			res.BeforeKillIDs = append(res.BeforeKillIDs, occ.EventID)
		}
		if occ.Cursor != "" {
			lastCursor = occ.Cursor
		}
	}

	// Kill stream 1 mid-flight.
	s1Cancel()
	_ = resp1.Body.Close()
	if lastCursor == "" {
		return B3Result{}, errors.New("B3: stream 1 received events without a cursor to resume from")
	}
	res.ResumeCursor = lastCursor
	p.cfg.logf("B3: killed stream 1 after %d events; resuming from cursor=%s", len(res.BeforeKillIDs), lastCursor)

	// When driving a responder, send a post-kill trigger while disconnected so
	// its reply is guaranteed to sit after lastCursor even if the responder
	// coalesced earlier pings or sent multiple replies to one ping.
	postNonce := ""
	if shouldSendTriggers {
		postNonce = nonce + "-post"
		if _, err := p.SendMessage(ctx, sess, convID, "ping "+postNonce); err != nil {
			return B3Result{}, fmt.Errorf("B3 send post-kill trigger: %w", err)
		}
		p.cfg.logf("B3: sent post-kill trigger 'ping %s' while disconnected", postNonce)
	}

	// Stream 2: reconnect with lastCursor and collect the remaining events.
	s2Ctx, s2Cancel := context.WithCancel(ctx)
	defer s2Cancel()
	resp2, frames2, err := p.openStream(s2Ctx, convID, lastCursor)
	if err != nil {
		return B3Result{}, fmt.Errorf("B3 stream 2 open: %w", err)
	}
	defer func() { _ = resp2.Body.Close() }()

	f, err = nextFrame(s2Ctx, frames2, p.cfg.EventTimeout)
	if err != nil {
		return B3Result{}, fmt.Errorf("B3 stream 2 active: %w", err)
	}
	if f.Method != "notifications/events/active" {
		return B3Result{}, fmt.Errorf("B3 stream 2: first frame = %q, want notifications/events/active", f.Method)
	}

	// In trigger mode, wait until we observe a new event matching postNonce
	// (tolerating extra replies to pre-kill pings or coalesced replies).
	// In passive/hook mode, wait until total unique events reach ResumeTotal.
	seenPostNonce := false
	wantMore := func() bool {
		if postNonce != "" {
			return !seenPostNonce
		}
		return len(seen) < p.cfg.ResumeTotal
	}

	deadline2 := time.Now().Add(p.cfg.EventTimeout)
	for wantMore() {
		rem := time.Until(deadline2)
		if rem <= 0 {
			if postNonce != "" {
				return B3Result{}, fmt.Errorf("B3 stream 2: timed out waiting for post-kill reply matching %q (got %d unique events after resume)", postNonce, len(res.AfterResumeIDs))
			}
			return B3Result{}, fmt.Errorf("B3 stream 2: timed out waiting for remaining events (got %d/%d unique)", len(seen), p.cfg.ResumeTotal)
		}
		f, err := nextFrame(s2Ctx, frames2, rem)
		if err != nil {
			return B3Result{}, fmt.Errorf("B3 stream 2 event: %w", err)
		}
		if f.Method == "notifications/events/heartbeat" {
			continue
		}
		if f.Method != "notifications/events/event" {
			return B3Result{}, fmt.Errorf("B3 stream 2: unexpected frame %q", f.Method)
		}
		var occ mcpserver.EventOccurrence
		if err := json.Unmarshal(f.Params, &occ); err != nil {
			return B3Result{}, fmt.Errorf("B3 stream 2 decode event: %w", err)
		}
		if !seen[occ.EventID] {
			seen[occ.EventID] = true
			res.AfterResumeIDs = append(res.AfterResumeIDs, occ.EventID)
			if postNonce != "" && strings.Contains(occ.Data.Text, postNonce) {
				seenPostNonce = true
			}
		}
	}
	res.TotalUniqueCount = len(seen)
	p.cfg.logf("B3: resumed stream 2 and received %d new unique events (%d total unique)", len(res.AfterResumeIDs), res.TotalUniqueCount)
	return res, nil
}

// B7Result records the observations from Scenario B7.
type B7Result struct {
	ConversationID string
	Reason         string
}

// RunB7 executes design §9 B7: open events/stream, revoke the credential (via
// POST /api/v1/auth/tokens/{id}/revoke using an owner session credential, or
// externally via 'scion hub token revoke'), and assert
// notifications/events/terminated arrives with reason unauthorized or forbidden.
func (p *Probe) RunB7(ctx context.Context) (B7Result, error) {
	sess, err := p.ConnectSDK(ctx)
	if err != nil {
		return B7Result{}, err
	}
	defer func() { _ = sess.Close() }()

	convID := p.cfg.ConversationID
	cursor := p.cfg.Cursor
	if convID == "" {
		sent, err := p.SendMessage(ctx, sess, "", "ping b7-setup")
		if err != nil {
			return B7Result{}, fmt.Errorf("B7 setup send: %w", err)
		}
		convID = sent.ConversationID
		cursor = sent.Cursor
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	resp, frames, err := p.openStream(streamCtx, convID, cursor)
	if err != nil {
		return B7Result{}, fmt.Errorf("B7 open stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	f, err := nextFrame(streamCtx, frames, p.cfg.EventTimeout)
	if err != nil {
		return B7Result{}, fmt.Errorf("B7 active: %w", err)
	}
	if f.Method != "notifications/events/active" {
		return B7Result{}, fmt.Errorf("B7: first frame = %q, want notifications/events/active", f.Method)
	}
	p.cfg.logf("B7: stream active on conversation %s; triggering revocation", convID)

	if err := p.triggerRevocation(streamCtx); err != nil {
		return B7Result{}, fmt.Errorf("B7 revoke: %w", err)
	}

	deadline := time.Now().Add(p.cfg.TerminateTimeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return B7Result{}, fmt.Errorf("B7: timed out after %s waiting for notifications/events/terminated", p.cfg.TerminateTimeout)
		}
		f, err := nextFrame(streamCtx, frames, rem)
		if err != nil {
			return B7Result{}, fmt.Errorf("B7 waiting for terminated: %w", err)
		}
		switch f.Method {
		case "notifications/events/terminated":
			var tp terminatedParams
			if err := json.Unmarshal(f.Params, &tp); err != nil {
				return B7Result{}, fmt.Errorf("B7 decode terminated: %w", err)
			}
			if tp.Reason != "unauthorized" && tp.Reason != "forbidden" {
				return B7Result{}, fmt.Errorf("B7: terminated reason = %q, want unauthorized or forbidden", tp.Reason)
			}
			if p.cfg.ExpectReason != "" && tp.Reason != p.cfg.ExpectReason {
				return B7Result{}, fmt.Errorf("B7: terminated reason = %q, want %q", tp.Reason, p.cfg.ExpectReason)
			}
			p.cfg.logf("B7: received terminated (reason=%s)", tp.Reason)
			return B7Result{ConversationID: convID, Reason: tp.Reason}, nil
		case "notifications/events/heartbeat", "notifications/events/event", "notifications/events/error":
			continue
		default:
			if f.Method == "" && len(f.Result) > 0 {
				return B7Result{}, errors.New("B7: stream ended with final result before notifications/events/terminated")
			}
		}
	}
}

func (p *Probe) triggerRevocation(ctx context.Context) error {
	if p.cfg.OnRevoke != nil {
		return p.cfg.OnRevoke(ctx)
	}
	if p.cfg.HubURL != "" && p.cfg.RevokeTokenID != "" && p.cfg.HubSessionToken != "" {
		cl, err := hubclient.New(
			p.cfg.HubURL,
			hubclient.WithHTTPClient(p.cfg.httpClient()),
			hubclient.WithBearerToken(p.cfg.HubSessionToken),
			hubclient.WithTransportAuth(nil, 0),
		)
		if err != nil {
			return fmt.Errorf("init hub client for revoke: %w", err)
		}
		if err := cl.Tokens().Revoke(ctx, p.cfg.RevokeTokenID); err != nil {
			return fmt.Errorf("POST /api/v1/auth/tokens/%s/revoke: %w", p.cfg.RevokeTokenID, err)
		}
		p.cfg.logf("B7: revoked token %s via POST %s/api/v1/auth/tokens/%s/revoke", p.cfg.RevokeTokenID, strings.TrimRight(p.cfg.HubURL, "/"), p.cfg.RevokeTokenID)
		return nil
	}
	p.cfg.logf("B7: waiting up to %s for external revocation — run 'scion hub token revoke <token-id>' as the token owner now...", p.cfg.TerminateTimeout)
	return nil
}
