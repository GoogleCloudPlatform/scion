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

package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// ErrStaleRoute means the owning relay no longer holds the session, or the
// session is no longer admissible for the Want (404/409 from the internal
// API carrying a recognised X-Conduit-Stale-Reason, or the session moved).
// The router re-resolves.
var ErrStaleRoute = errors.New("conduit relay: stale route")

// StaleRouteError carries the owner's reason.
type StaleRouteError struct{ Reason string }

func (e *StaleRouteError) Error() string { return "conduit relay: stale route: " + e.Reason }

// Unwrap makes errors.Is(err, ErrStaleRoute) true.
func (e *StaleRouteError) Unwrap() error { return ErrStaleRoute }

// ErrOwnerUnreachable marks a failure that happened before the owning
// relay acted on the request: the internal dial failed, or the owner
// refused it before admission with an explicit reason (a 503 carrying
// HeaderRefusalReason). Nothing reached the target, so the
// router may exclude that relay and re-resolve (design §3.5). A failure
// after the request may have been delivered is never marked.
var ErrOwnerUnreachable = errors.New("conduit relay: owner relay unreachable")

// ownerUnreachableError marks err with ErrOwnerUnreachable. Its message
// and its chain (for example a *conduit.CloseError) stay those of err.
type ownerUnreachableError struct{ err error }

func (e *ownerUnreachableError) Error() string   { return e.err.Error() }
func (e *ownerUnreachableError) Unwrap() []error { return []error{e.err, ErrOwnerUnreachable} }

func ownerUnreachable(err error) error { return &ownerUnreachableError{err: err} }

// isDialFailure reports whether err is a failure to establish the
// connection (connect or name resolution), as opposed to one on an
// established connection, where the request may have been delivered.
func isDialFailure(err error) bool {
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

// PeerClient calls other relays' internal APIs. It is the injectable seam
// for tests (two relays over httptest).
type PeerClient struct {
	// HTTP performs internal RPCs and probes (nil: a hop client with the
	// system roots). Whatever it is, it is used without redirects
	// (hopClientWithoutRedirects); build it with NewHopHTTPClient. Its
	// Timeout must be zero or above the RPC cap; per-call deadlines come
	// from the context.
	HTTP *http.Client
	// WS dials internal stream WebSockets (nil: gorilla defaults).
	WS *websocket.Dialer
	// Auth signs every request.
	Auth PeerAuth
	// RPCTimeout caps one internal RPC (default 120s).
	RPCTimeout time.Duration
	// Clock and CloseWait cap how long a stream hop this client closed
	// waits for the owner relay to close the link (defaults: the real
	// clock and conduit.DefaultHandshakeTimeout).
	Clock     clock.Clock
	CloseWait time.Duration
}

func (c *PeerClient) hopClock() clock.Clock {
	if c.Clock != nil {
		return c.Clock
	}
	return clock.Real()
}

func (c *PeerClient) closeWait() time.Duration {
	if c.CloseWait > 0 {
		return c.CloseWait
	}
	return conduit.DefaultHandshakeTimeout
}

func (c *PeerClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return hopClientWithoutRedirects(c.HTTP)
	}
	return defaultHopHTTPClient
}

// checkHopEndpoint applies the relay internal hop transport rule
// (config.CheckRelayTransport) to a peer endpoint before anything is sent
// to it. Its error wraps config.ErrPlaintextNonLoopback and is permanent:
// it is never marked ErrOwnerUnreachable or ErrStaleRoute, so a router
// neither excludes the relay as unreachable nor retries on it.
func checkHopEndpoint(endpoint string) error {
	if err := config.CheckRelayTransport(endpoint); err != nil {
		return fmt.Errorf("conduit relay: refusing the internal hop: %w", err)
	}
	return nil
}

// hopWebSocketURL turns an internal API URL into its WebSocket URL:
// https becomes wss and http becomes ws, whatever the case of the scheme
// (checkHopEndpoint accepts an upper-case scheme, as net/url does).
func hopWebSocketURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("conduit relay: internal stream URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("conduit relay: internal stream URL has scheme %q", u.Scheme)
	}
	return u.String(), nil
}

func (c *PeerClient) sign(req *http.Request) error {
	if c.Auth == nil {
		return errors.New("conduit relay: no relay-peer auth configured")
	}
	return c.Auth.Sign(req)
}

// Probe is GET {endpoint}/internal/v1/conduit/self, signed for the relay
// targetID at generation targetGen. It returns the answering instance id.
func (c *PeerClient) Probe(ctx context.Context, endpoint, targetID string, targetGen int64) (string, error) {
	if err := checkHopEndpoint(endpoint); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+internalSelfPath, nil)
	if err != nil {
		return "", err
	}
	SetPeerTarget(req, targetID, targetGen)
	if err := c.sign(req); err != nil {
		return "", err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusConflict && resp.Header.Get(HeaderStaleReason) == "relay_target_mismatch" {
		// Another relay, or another generation, answered at endpoint.
		return "", fmt.Errorf("self probe: %w: answered by a relay other than %s generation %d", registry.ErrSelfCheckMismatch, targetID, targetGen)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("self probe: HTTP %d", resp.StatusCode)
	}
	var sr selfResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&sr); err != nil {
		return "", fmt.Errorf("self probe: %w", err)
	}
	return sr.InstanceID, nil
}

// Causes of a failed drain call (DrainError.Cause), the values of the
// hub counter scion.hub.conduit.ingress_drain_failed.
const (
	DrainFailedUnreachable = "unreachable"
	DrainFailedTimeout     = "timeout"
	DrainFailedRefused     = "refused"
	DrainFailedBadResponse = "bad_response"
)

// DrainError is a failed drain call: Cause is one of the DrainFailed
// values, Status the HTTP status of a refused call.
type DrainError struct {
	Cause  string
	Status int
	Err    error
}

func (e *DrainError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("conduit relay drain: %s (HTTP %d)", e.Cause, e.Status)
	}
	return fmt.Sprintf("conduit relay drain: %s: %v", e.Cause, e.Err)
}

func (e *DrainError) Unwrap() error { return e.Err }

// Drain is POST {endpoint}/internal/v1/conduit/drain, signed for the relay
// targetID at generation targetGen, with its body bound to the signature
// (X-Conduit-Body-SHA256). It asks the relay to send GoAway to the
// sessions proxied by ingressInstance, which must be this client's own
// relay-peer identity, with deadline (0: the relay's own) as the drain
// deadline. It returns the count of sessions sent GoAway, or a
// *DrainError.
func (c *PeerClient) Drain(ctx context.Context, endpoint, targetID string, targetGen int64, ingressInstance string, deadline time.Duration) (int, error) {
	if err := checkHopEndpoint(endpoint); err != nil {
		return 0, &DrainError{Cause: DrainFailedRefused, Err: err}
	}
	body, err := json.Marshal(DrainRequest{IngressInstance: ingressInstance, DrainDeadlineMs: deadline.Milliseconds()})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(endpoint, "/")+internalDrainPath, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	sum := sha256.Sum256(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderBodySHA256, hex.EncodeToString(sum[:]))
	SetPeerTarget(req, targetID, targetGen)
	if err := c.sign(req); err != nil {
		return 0, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, &DrainError{Cause: DrainFailedTimeout, Err: ctx.Err()}
		}
		return 0, &DrainError{Cause: DrainFailedUnreachable, Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, &DrainError{Cause: DrainFailedRefused, Status: resp.StatusCode}
	}
	var dr DrainResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&dr); err != nil {
		if ctx.Err() != nil {
			return 0, &DrainError{Cause: DrainFailedTimeout, Err: ctx.Err()}
		}
		return 0, &DrainError{Cause: DrainFailedBadResponse, Err: err}
	}
	if dr.GoAwaySent < 0 {
		return 0, &DrainError{Cause: DrainFailedBadResponse, Err: errors.New("negative goaway_sent")}
	}
	return dr.GoAwaySent, nil
}

// probe is the relay's self-check probe (registry.ProbeFunc). It runs
// before RegisterRelay, so it targets this instance at its current,
// not yet registered, generation.
func (r *Relay) probe(ctx context.Context, endpoint string) (string, error) {
	return r.peerClient().Probe(ctx, endpoint, r.cfg.InstanceID, r.Generation())
}

func (r *Relay) peerClient() *PeerClient {
	return &PeerClient{HTTP: r.cfg.HTTPClient, WS: r.cfg.WSDialer, Auth: r.cfg.PeerAuth, RPCTimeout: r.cfg.RPCTimeout, Clock: r.clk, CloseWait: r.handshakeTimeout()}
}

// RemoteSession is a conduit.Session held by another relay, reached over
// that relay's internal API. It is cheap: it holds no connection, and every
// call re-checks admission on the owner with Want.
type RemoteSession struct {
	client   *PeerClient
	endpoint string
	rec      registry.SessionRecord
	want     registry.Want
}

var _ conduit.Session = (*RemoteSession)(nil)

// NewRemoteSession returns a session handle for rec on the relay at
// endpoint (its registered internal endpoint).
func NewRemoteSession(client *PeerClient, endpoint string, rec registry.SessionRecord, want registry.Want) *RemoteSession {
	return &RemoteSession{client: client, endpoint: strings.TrimRight(endpoint, "/"), rec: rec, want: want}
}

func (s *RemoteSession) sessionURL(op string) string {
	return s.endpoint + internalSessions + url.PathEscape(s.rec.SessionID) + "/" + op
}

// Call implements conduit.Session: POST …/sessions/{id}/rpc, capped at the
// RPC timeout; cancelling ctx aborts the HTTP request, which cancels the
// owner's call (RpcCancel to the target).
func (s *RemoteSession) Call(ctx context.Context, rpc *conduitv1.RpcRequest) (*conduitv1.RpcResponse, error) {
	if len(rpc.GetBody()) > conduit.MaxRPCBody {
		// Same contract as a local session: answered locally, the caller
		// falls back to direct HTTP.
		return &conduitv1.RpcResponse{RequestId: rpc.GetRequestId(), Status: http.StatusRequestEntityTooLarge}, nil
	}
	if err := checkHopEndpoint(s.endpoint); err != nil {
		return nil, err
	}
	timeout := s.client.RPCTimeout
	if timeout <= 0 {
		timeout = DefaultRPCTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, err := proto.Marshal(rpc)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.sessionURL("rpc"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set(HeaderBodySHA256, hex.EncodeToString(sum[:]))
	req.Header.Set(HeaderWant, encodeWant(s.want))
	SetPeerTarget(req, s.rec.RelayInstanceID, s.rec.RelayGeneration)
	if err := s.client.sign(req); err != nil {
		return nil, err
	}
	resp, err := s.client.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The owner is unreachable: treat like a lost link. Only a failed
		// dial proves the request was not delivered.
		ce := closeErr(conduit.CloseRelayTimeout, ReasonUpstreamUnreachable, "owner relay unreachable")
		if isDialFailure(err) {
			return nil, ownerUnreachable(ce)
		}
		return nil, ce
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusErr(resp); err != nil {
		return nil, err
	}
	out, err := io.ReadAll(io.LimitReader(resp.Body, conduit.MaxRPCBody+rpcEnvelopeSlack+1))
	if err != nil {
		return nil, closeErr(conduit.CloseRelayTimeout, ReasonUpstreamUnreachable, "owner relay response truncated")
	}
	rr := &conduitv1.RpcResponse{}
	if err := proto.Unmarshal(out, rr); err != nil {
		return nil, fmt.Errorf("conduit relay: malformed rpc response: %w", err)
	}
	return rr, nil
}

// ownerRefusalReasons are the §3.3.1 reasons an owner gives when it
// refuses a request before admission (design §3.5).
var ownerRefusalReasons = map[string]bool{
	ReasonNotServing:           true,
	ReasonDraining:             true,
	ReasonRelayRestart:         true,
	ReasonRegistryUnavailable:  true,
	ReasonGrantKeysUnavailable: true,
}

// unavailableErr maps an internal API 503. Only the owner's own
// pre-admission refusal, which names its reason in HeaderRefusalReason,
// is marked ErrOwnerUnreachable: the target was not reached. A 503
// without a known reason (for example from a proxy in front of the
// owner) is not.
func unavailableErr(h http.Header) error {
	why := h.Get(HeaderRefusalReason)
	if !ownerRefusalReasons[why] {
		return closeErr(conduit.CloseRelayTimeout, ReasonUpstreamUnreachable, "owner relay unavailable")
	}
	return ownerUnreachable(closeErr(conduit.CloseRelayTimeout, ReasonUpstreamUnreachable, "owner relay refused: "+why))
}

// ownerStaleReasons is the closed set of X-Conduit-Stale-Reason values an
// owner relay sends with a 404 or 409 when it refuses a route before the
// target saw the request. Both the HTTP RPC path (statusErr) and the
// WebSocket stream dial path (openHop) enforce this single rule for all
// callers (agent and broker). A 404 or 409 without the header, or with any
// other value (for example from a proxy or an unrecognised route), is an
// ordinary failure and is never treated as ErrStaleRoute.
//
// registry.ReasonReadError is intentionally absent: the owner relay sends
// a registry read error as 503 X-Conduit-Refusal-Reason: registry_unavailable,
// which unavailableErr classifies as ErrOwnerUnreachable (relay-wide).
var ownerStaleReasons = map[string]bool{
	"not_local":                                true,
	"relay_target_mismatch":                    true,
	"relay_not_serving":                        true,
	staleReasonNotSent:                         true,
	string(registry.ReasonNotFound):            true,
	string(registry.ReasonNotRoutable):         true,
	string(registry.ReasonRelayMissing):        true,
	string(registry.ReasonRelaySuperseded):     true,
	string(registry.ReasonRelayStale):          true,
	string(registry.ReasonSessionStale):        true,
	string(registry.ReasonDraining):            true,
	string(registry.ReasonProjectMismatch):     true,
	string(registry.ReasonExecScopeMismatch):   true,
	string(registry.ReasonIncarnationMismatch): true,
	string(registry.ReasonCapabilityMissing):   true,
	string(registry.ReasonEpochObsolete):       true,
}

// staleRouteErr returns a *StaleRouteError when h carries an
// X-Conduit-Stale-Reason in ownerStaleReasons, or nil otherwise.
func staleRouteErr(h http.Header) error {
	why := h.Get(HeaderStaleReason)
	if !ownerStaleReasons[why] {
		return nil
	}
	return &StaleRouteError{Reason: why}
}

// statusErr maps an internal API status to an error (nil for 200).
func statusErr(resp *http.Response) error {
	switch resp.StatusCode {
	case http.StatusOK, http.StatusSwitchingProtocols:
		return nil
	case http.StatusNotFound, http.StatusConflict:
		if err := staleRouteErr(resp.Header); err != nil {
			return err
		}
		return fmt.Errorf("conduit relay: internal API: HTTP %d", resp.StatusCode)
	case http.StatusUnauthorized:
		return errors.New("conduit relay: owner refused relay-peer identity (401)")
	case http.StatusServiceUnavailable:
		return unavailableErr(resp.Header)
	case http.StatusBadGateway:
		code, why := conduit.CloseRelayTimeout, reason(ReasonUpstreamUnreachable, "target session call failed")
		if v, err := strconv.ParseUint(resp.Header.Get(HeaderCloseCode), 10, 32); err == nil && v != 0 {
			code, why = uint32(v), ""
			if hr := resp.Header.Get(HeaderCloseReason); hr != "" {
				why = reason(hr, "")
			}
		}
		return &conduit.CloseError{Code: code, Reason: why}
	default:
		return fmt.Errorf("conduit relay: internal API: HTTP %d", resp.StatusCode)
	}
}

// OpenStream implements conduit.Session: one internal WebSocket per
// stream. The first frame is StreamOpen; the owner answers StreamAccept or
// StreamClose. Cancelling ctx or reaching open_timeout_ms while opening
// sends StreamClose{4499} and drops the WS, so the owner cancels its leg
// (4499 to the target) — both legs see 4499.
//
// An owner that reports no target-side ids in its accept still opens the
// stream (TargetOf then reports them unknown); OpenBridge refuses it. This
// leniency is the compatibility path for in-process relays of mixed
// versions only: separate relays and the hub-held leaves of a hub in
// external relay mode use OpenBridge. It goes when the hub's record
// fallback for unknown target-side ids (conduitTargetOf) is removed.
func (s *RemoteSession) OpenStream(ctx context.Context, open *conduitv1.StreamOpen) (conduit.Stream, error) {
	hop, err := s.openHop(ctx, open)
	if err != nil {
		return nil, err
	}
	return hop, nil
}

// openHop opens one internal stream hop to the owner relay (see
// OpenStream).
func (s *RemoteSession) openHop(ctx context.Context, open *conduitv1.StreamOpen) (*wsStream, error) {
	kind, err := conduit.StreamKindFromProto(open.GetKind())
	if err != nil {
		return nil, closeErr(conduit.CloseProtocolError, ReasonBadFrame, err.Error())
	}
	if err := checkHopEndpoint(s.endpoint); err != nil {
		return nil, err
	}
	// The owner opens only the kind it re-checked admission for.
	want := s.want
	want.Capability = string(kind)
	u := s.sessionURL("stream")
	if origin := streamOriginFromContext(ctx); origin != "" {
		u += "?" + StreamOriginQueryParam + "=" + url.QueryEscape(string(origin))
	}
	wsURL, err := hopWebSocketURL(u)
	if err != nil {
		return nil, err
	}
	sign := func(ctx context.Context) (http.Header, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set(HeaderWant, encodeWant(want))
		SetPeerTarget(req, s.rec.RelayInstanceID, s.rec.RelayGeneration)
		if err := s.client.sign(req); err != nil {
			return nil, err
		}
		return req.Header, nil
	}
	timeout := conduit.DefaultOpenTimeout
	if ms := open.GetOpenTimeoutMs(); ms > 0 {
		timeout = min(time.Duration(ms)*time.Millisecond, conduit.MaxOpenTimeout)
	}
	octx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	d := &ws.Dialer{URL: wsURL, Header: sign, WS: s.client.WS}
	conn, err := d.Dial(octx)
	if err != nil {
		var de *ws.DialError
		if errors.As(err, &de) {
			switch de.StatusCode {
			case http.StatusNotFound, http.StatusConflict:
				if serr := staleRouteErr(de.Header); serr != nil {
					return nil, serr
				}
			case http.StatusServiceUnavailable:
				return nil, unavailableErr(de.Header)
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		err = fmt.Errorf("conduit relay: dialing owner relay: %w", err)
		if de != nil && de.StatusCode == 0 {
			// No HTTP answer (connect, TLS or handshake failure): the
			// StreamOpen was never sent.
			return nil, ownerUnreachable(err)
		}
		return nil, err
	}
	win := open.GetInitialWindow()
	if win == 0 {
		win = conduit.DefaultStreamWindow
	}
	first := &conduitv1.StreamOpen{
		StreamId:      hopStreamID,
		Kind:          open.GetKind(),
		Params:        open.GetParams(),
		Grant:         open.GetGrant(),
		InitialWindow: win,
		OpenTimeoutMs: uint32(timeout / time.Millisecond),
	}
	b, err := proto.Marshal(&conduitv1.Frame{Body: &conduitv1.Frame_StreamOpen{StreamOpen: first}})
	if err == nil {
		err = conn.WriteFrame(b)
	}
	if err != nil {
		_ = conn.Close()
		return nil, closeErr(conduit.CloseRelayTimeout, ReasonUpstreamUnreachable, "owner relay link failed")
	}

	type result struct {
		f   *conduitv1.Frame
		err error
	}
	ch := make(chan result, 1)
	go func() {
		b, err := conn.ReadFrame()
		if err != nil {
			ch <- result{err: err}
			return
		}
		f := &conduitv1.Frame{}
		ch <- result{f: f, err: proto.Unmarshal(b, f)}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			_ = conn.Close()
			return nil, errLinkLost
		}
		switch body := res.f.GetBody().(type) {
		case *conduitv1.Frame_StreamAccept:
			hop := newWSStream(conn, body.StreamAccept.GetInitialWindow(), win, s.client.hopClock(), s.client.closeWait())
			hop.target = hopAcceptTarget(body.StreamAccept, s.rec.SessionID)
			return hop, nil
		case *conduitv1.Frame_StreamClose:
			_ = conn.Close()
			return nil, &conduit.CloseError{Code: body.StreamClose.GetCode(), Reason: body.StreamClose.GetReason()}
		default:
			_ = conn.Close()
			return nil, closeErr(conduit.CloseProtocolError, ReasonBadFrame, "unexpected frame while opening")
		}
	case <-octx.Done():
		// Cancel during opening: tell the owner, then drop the link. The
		// reader goroutine ends when the conn closes.
		if b, err := proto.Marshal(closeFrame(conduit.CloseCancelled, ReasonCancelled)); err == nil {
			_ = conn.WriteFrame(b)
		}
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("conduit: remote stream: open timeout after %v: %w", timeout, context.DeadlineExceeded)
	}
}

// Info implements conduit.Session from the registry record.
func (s *RemoteSession) Info() conduit.SessionInfo {
	c := s.rec.Capabilities
	return conduit.SessionInfo{
		SessionID:           s.rec.SessionID,
		RelayInstanceID:     s.rec.RelayInstanceID,
		Transport:           s.rec.Transport,
		PrincipalKind:       s.rec.PrincipalKind,
		PrincipalID:         s.rec.PrincipalID,
		EndpointIncarnation: s.rec.EndpointIncarnation,
		ExecScope:           s.rec.ExecScope,
		ConnectionEpoch:     s.rec.ConnectionEpoch,
		ConnectedAt:         s.rec.ConnectedAt,
		Draining:            s.rec.Draining,
		Capabilities: &conduitv1.Capabilities{
			StreamKinds:         append([]string(nil), c.StreamKinds...),
			Rpc:                 append([]string(nil), c.RPC...),
			EndpointIncarnation: c.EndpointIncarnation,
			ExecScope:           c.ExecScope,
			Features:            append([]string(nil), c.Features...),
			TransportLimits: &conduitv1.TransportLimits{
				MaxFrame:     uint32(c.TransportLimits.MaxFrame),
				IdleTimeoutS: uint32(c.TransportLimits.IdleTimeoutS),
			},
		},
	}
}

// Close implements conduit.Session. A remote handle owns no connection.
func (s *RemoteSession) Close() error { return nil }

// Record returns the registry record the handle was resolved from.
func (s *RemoteSession) Record() registry.SessionRecord { return s.rec }

// Endpoint returns the internal endpoint of the relay holding the session.
func (s *RemoteSession) Endpoint() string { return s.endpoint }
