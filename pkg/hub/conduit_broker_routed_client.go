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
	"fmt"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
)

// The routed branch of HybridBrokerClient's transient operations (see
// conduit_broker_routed.go). Each helper reports done=false when nothing
// was sent over conduit, and the caller then runs its existing path, which
// is the fallback only.

// SetConduitRouting routes the transient broker operations through t,
// with the existing control channel and HTTP paths as the fallback. The
// requests are built as on the control channel; t signs each attempt.
func (c *HybridBrokerClient) SetConduitRouting(t *routedBrokerTunnel) {
	if t == nil {
		c.routed = nil
		return
	}
	// The tunnel signs each attempt for its session; the client does not.
	c.routed = &ControlChannelBrokerClient{manager: t, debug: c.debug}
}

// routedCheck reports whether a request to brokerID may go through the
// Router: routing is configured and enabled, and the broker is not a
// stateless co-located broker (always served by its local endpoint). When
// false, skipReason explains why Conduit was not used.
func (c *HybridBrokerClient) routedCheck(brokerID string) (bool, string) {
	if c.routed == nil || c.routed.manager == nil {
		return false, brokerRPCFallbackNotConfigured
	}
	if c.isStatelessLocalBroker(brokerID) {
		return false, brokerRPCFallbackStatelessLocal
	}
	if !c.routed.manager.IsConnected(brokerID) {
		return false, brokerRPCFallbackConduitDisabled
	}
	return true, ""
}

// recordFallbackRPCPath emits per-RPC path attribution for a transient broker
// RPC served via the legacy control channel or direct HTTP fallback, or
// refused as unavailable when no fallback transport exists.
func (c *HybridBrokerClient) recordFallbackRPCPath(brokerID, op, path, fallbackReason string) {
	if c.routed != nil {
		if tun, ok := c.routed.manager.(*routedBrokerTunnel); ok && tun != nil {
			tun.recordPath(brokerID, op, path, "", "", false, fallbackReason)
			return
		}
	}
	recordBrokerRPCPath(nil, brokerID, op, path, "", "", false, fallbackReason)
}

// hasDirectHTTPEndpoint reports whether brokerEndpoint is a direct HTTP URL
// that brokerHTTPTransport.doRequest can dial.
func hasDirectHTTPEndpoint(brokerEndpoint string) bool {
	return brokerEndpoint != "" && strings.Contains(brokerEndpoint, "://")
}

// routedNoFallbackError returns a retryable errBrokerRoutedUnavailable when
// Conduit found no reachable session for brokerID and the broker has no direct
// HTTP endpoint to fall back to (after checking that no legacy control channel
// is connected). When it returns a non-nil error, it records per-RPC path
// attribution with path="unavailable" and fallbackReason.
func (c *HybridBrokerClient) routedNoFallbackError(brokerID, brokerEndpoint, op, fallbackReason string) error {
	if hasDirectHTTPEndpoint(brokerEndpoint) || !brokerFallbackSessionUnavailable(fallbackReason) {
		return nil
	}
	c.recordFallbackRPCPath(brokerID, op, brokerRPCPathUnavailable, fallbackReason)
	return fmt.Errorf("%w (%s): broker %s has no active conduit session and no direct HTTP endpoint", errBrokerRoutedUnavailable, fallbackReason, brokerID)
}

func (c *HybridBrokerClient) routedGetAgentLogs(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, tail int) (string, bool, string, error) {
	if ok, reason := c.routedCheck(brokerID); !ok {
		return "", false, reason, nil
	}
	out, err := c.routed.GetAgentLogs(withBrokerRPC(ctx, conduit.RPCAgentLogs, true), brokerID, brokerEndpoint, agentID, projectID, tail)
	if routedBrokerFallback(err) {
		return "", false, brokerFallbackReason(err), nil
	}
	return out, true, "", err
}

func (c *HybridBrokerClient) routedExecAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, command []string, timeout int) (string, int, bool, string, error) {
	if ok, reason := c.routedCheck(brokerID); !ok {
		return "", 0, false, reason, nil
	}
	out, code, err := c.routed.ExecAgent(withBrokerRPC(ctx, conduit.RPCAgentExec, false), brokerID, brokerEndpoint, agentID, projectID, command, timeout)
	if routedBrokerFallback(err) {
		return "", 0, false, brokerFallbackReason(err), nil
	}
	return out, code, true, "", err
}

// routedCleanupProject returns a broker failure (non-2xx) as an error; a
// 404 means there is nothing left to clean up.
func (c *HybridBrokerClient) routedCleanupProject(ctx context.Context, brokerID, brokerEndpoint, projectSlug, projectID string) (bool, string, error) {
	if ok, reason := c.routedCheck(brokerID); !ok {
		return false, reason, nil
	}
	err := c.routed.CleanupProject(withBrokerRPC(ctx, conduit.RPCProjectCleanup, true), brokerID, brokerEndpoint, projectSlug, projectID)
	if routedBrokerFallback(err) {
		return false, brokerFallbackReason(err), nil
	}
	if isBrokerStatus(err, http.StatusNotFound) {
		return true, "", nil
	}
	return true, "", err
}

func (c *HybridBrokerClient) routedImageStatus(ctx context.Context, brokerID, shortImage, longImage string) (*BrokerImageStatusResponse, bool, string, error) {
	if ok, reason := c.routedCheck(brokerID); !ok {
		return nil, false, reason, nil
	}
	resp, err := c.routed.ImageStatus(withBrokerRPC(ctx, conduit.RPCImageStatus, true), brokerID, shortImage, longImage)
	if routedBrokerFallback(err) {
		return nil, false, brokerFallbackReason(err), nil
	}
	return resp, true, "", err
}

func (c *HybridBrokerClient) routedPullImage(ctx context.Context, brokerID, image string) (bool, string, error) {
	if ok, reason := c.routedCheck(brokerID); !ok {
		return false, reason, nil
	}
	err := c.routed.PullImage(withBrokerRPC(ctx, conduit.RPCImagePull, true), brokerID, image)
	if routedBrokerFallback(err) {
		return false, brokerFallbackReason(err), nil
	}
	return true, "", err
}

func (c *HybridBrokerClient) routedDeleteImage(ctx context.Context, brokerID, image string) (bool, string, error) {
	if ok, reason := c.routedCheck(brokerID); !ok {
		return false, reason, nil
	}
	err := c.routed.DeleteImage(withBrokerRPC(ctx, conduit.RPCImageDelete, false), brokerID, image)
	if routedBrokerFallback(err) {
		return false, brokerFallbackReason(err), nil
	}
	return true, "", err
}
