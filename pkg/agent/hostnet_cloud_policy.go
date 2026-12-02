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

package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// detectCloudHost is the cloud-host detector used for block-mode starts
// under host networking. Tests replace it.
var detectCloudHost = func() runtime.CloudHost { return runtime.DetectCloudHost("/") }

// hostNetworkBlockPolicy decides a metadata block-mode start under host
// networking, where the block cannot be enforced. It applies the broker's
// SCION_HOST_NETWORK_BLOCK_POLICY setting and local cloud-host detection.
// When the start may proceed it returns the user-visible warning (warning
// unchanged, or extended with the operator acknowledgement); when the start
// is refused it returns an error naming the fix.
func hostNetworkBlockPolicy(agentName, warning string) (string, error) {
	policy, known := runtime.ParseHostNetworkBlockPolicy(os.Getenv(runtime.HostNetworkBlockPolicyEnvVar))
	if !known {
		slog.Error("unrecognized host network block policy; treating it as strict",
			"setting", runtime.HostNetworkBlockPolicyEnvVar, "agent", agentName)
	}

	var cloud runtime.CloudHost
	if policy != runtime.HostNetworkBlockPolicyStrict {
		cloud = detectCloudHost()
	}

	switch runtime.DecideHostNetworkBlock(policy, cloud) {
	case runtime.HostNetworkBlockWarn:
		return warning, nil
	case runtime.HostNetworkBlockAllowAcknowledged:
		slog.Warn("Start: GCP metadata block mode under host networking on a detected cloud host is allowed by broker policy; the block is not enforced",
			"agent", agentName, "setting", runtime.HostNetworkBlockPolicyEnvVar, "detection", cloud.Source)
		return warning + "; this broker runs on a detected cloud host and the start was allowed by the broker setting " +
			runtime.HostNetworkBlockPolicyEnvVar, nil
	}

	if policy == runtime.HostNetworkBlockPolicyStrict {
		return "", NewHostNetworkRefusal(HostNetworkRefusalStrict, agentName)
	}
	return "", NewHostNetworkRefusal(HostNetworkRefusalCloudHost, agentName)
}

// Refusal reasons for a start refused by checkHostNetworkMetadata. They are
// fixed log keys and name no setting values.
const (
	HostNetworkRefusalAssignUnsupported = "assign_unsupported"
	HostNetworkRefusalCloudHost         = "cloud_host"
	HostNetworkRefusalStrict            = "strict"
)

// Fixed, client-safe refusal messages for each host-networking metadata policy
// refusal reason. None interpolate runtime output, host paths, or setting values.
const (
	hostNetworkRefusalPublicAssignUnsupported = "GCP metadata mode \"assign\" is not supported under host networking; " + hostNetworkMetadataFix
	hostNetworkRefusalPublicStrict            = "GCP metadata mode \"block\" is not enforced under host networking, and the broker setting " + runtime.HostNetworkBlockPolicyEnvVar + " refuses such starts; " + hostNetworkMetadataFix
	hostNetworkRefusalPublicCloudHost         = "GCP metadata mode \"block\" is not enforced under host networking, and this broker runs on a detected cloud host; " + hostNetworkMetadataFix + ", or set " + runtime.HostNetworkBlockPolicyEnvVar + " to allow on the broker to start anyway"
	hostNetworkRefusalPublicDefault           = "start refused by host networking metadata policy; " + hostNetworkMetadataFix
)

func hostNetworkRefusalPublicMessage(reason string) string {
	switch reason {
	case HostNetworkRefusalAssignUnsupported:
		return hostNetworkRefusalPublicAssignUnsupported
	case HostNetworkRefusalStrict:
		return hostNetworkRefusalPublicStrict
	case HostNetworkRefusalCloudHost:
		return hostNetworkRefusalPublicCloudHost
	default:
		return hostNetworkRefusalPublicDefault
	}
}

// hostNetworkRefusal is the error returned when checkHostNetworkMetadata
// refuses a start; reason is one of the HostNetworkRefusal* keys.
type hostNetworkRefusal struct {
	reason string
	msg    string
}

// NewHostNetworkRefusal returns a host-networking metadata policy refusal for
// agentName with one of the HostNetworkRefusal* reason keys.
func NewHostNetworkRefusal(reason, agentName string) error {
	return &hostNetworkRefusal{
		reason: reason,
		msg:    fmt.Sprintf("cannot start agent %q: %s", agentName, hostNetworkRefusalPublicMessage(reason)),
	}
}

func (e *hostNetworkRefusal) Error() string { return e.msg }

// PublicMessage returns the fixed, client-safe refusal text naming the cause
// and remedy without raw runtime detail, host paths, or interpolated values.
func (e *hostNetworkRefusal) PublicMessage() string {
	return hostNetworkRefusalPublicMessage(e.reason)
}

// Unwrap exposes ErrAgentPolicy.
func (e *hostNetworkRefusal) Unwrap() error { return ErrAgentPolicy }

// HostNetworkRefusalMessage returns the fixed public refusal message when err
// is or wraps a host-networking metadata policy refusal.
func HostNetworkRefusalMessage(err error) (string, bool) {
	var r *hostNetworkRefusal
	if errors.As(err, &r) {
		return r.PublicMessage(), true
	}
	return "", false
}

// hostNetworkRefusalReason returns the refusal reason key of err, or
// "unknown" when err is not a host network refusal.
func hostNetworkRefusalReason(err error) string {
	var r *hostNetworkRefusal
	if errors.As(err, &r) {
		return r.reason
	}
	return "unknown"
}
