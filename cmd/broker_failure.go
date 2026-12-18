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

package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// brokerReturnedErrorMarker is the text the Hub puts in front of a runtime
// broker's status when it relays a failed create or start as a 502
// runtime_error. The current Hub writes "runtime broker returned error
// <status> (<code>)" and relays the allowlisted details as structured
// error details; older Hubs wrote "runtime broker returned error <status>:
// <body>", and the CLI still reads the code and details out of that body.
const brokerReturnedErrorMarker = "runtime broker returned error "

// brokerCodePattern bounds a broker error code shown to the user. The code
// comes from another machine's response body, so anything else (control
// characters, other bytes, overlong values) is dropped rather than printed.
var brokerCodePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// brokerFailure is a runtime broker error recovered from a Hub response.
type brokerFailure struct {
	Status  int
	Code    string
	Details map[string]interface{}
}

// parseBrokerFailure extracts the broker's status, error code and details
// from a Hub API error that relays a broker failure. ok is false when err
// does not carry one.
func parseBrokerFailure(err error) (apiErr *apiclient.APIError, bf brokerFailure, ok bool) {
	if !errors.As(err, &apiErr) {
		return nil, bf, false
	}
	i := strings.Index(apiErr.Message, brokerReturnedErrorMarker)
	if i < 0 {
		return nil, bf, false
	}
	rest := apiErr.Message[i+len(brokerReturnedErrorMarker):]
	if m := brokerFailureTextPattern.FindStringSubmatch(rest); m != nil {
		// Current Hub text: "<status>" or "<status> (<code>)", no body.
		status, convErr := strconv.Atoi(m[1])
		if convErr != nil {
			return nil, bf, false
		}
		bf.Status = status
		if brokerCodePattern.MatchString(m[2]) {
			bf.Code = m[2]
		}
	} else {
		// Older Hub text: "<status>: <raw broker body>".
		statusText, body, found := strings.Cut(rest, ":")
		if !found {
			return nil, bf, false
		}
		status, convErr := strconv.Atoi(strings.TrimSpace(statusText))
		if convErr != nil {
			return nil, bf, false
		}
		bf.Status = status
		var parsed struct {
			Error struct {
				Code    string                 `json:"code"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(body)), &parsed) == nil {
			if brokerCodePattern.MatchString(parsed.Error.Code) {
				bf.Code = parsed.Error.Code
			}
			bf.Details = parsed.Error.Details
		}
	}
	// The Hub's own structured details (its allowlisted relay of the
	// broker's cause, file and reason) come first.
	if len(apiErr.Details) > 0 {
		bf.Details = apiErr.Details
	}
	return apiErr, bf, true
}

// brokerFailureTextPattern matches the current Hub text after
// brokerReturnedErrorMarker: the status, then an optional " (<code>)", and
// no colon (the older form carried ": <body>").
var brokerFailureTextPattern = regexp.MustCompile(`^([0-9]{3})(?: \(([a-z0-9_]{1,64})\))?(?:$|[^:0-9])`)

// brokerFailureCategory is the short, user-facing description of a broker
// failure. It is built from the broker's error code and structured details
// only, never from the broker's free-text message, which can carry internal
// errors.
func brokerFailureCategory(bf brokerFailure) string {
	detail := func(key string) string {
		if v, ok := bf.Details[key].(string); ok {
			return v
		}
		return ""
	}
	switch bf.Code {
	case "template_error":
		if detail("cause") == "file_not_found" {
			msg := "a template or harness-config file is missing on the runtime broker"
			if f := detail("file"); f != "" {
				msg += fmt.Sprintf(" (file %q)", f)
			}
			return msg + "; re-sync the template or harness-config to the Hub"
		}
		return "the runtime broker could not prepare the agent's template"
	case "runtime_error":
		return "the runtime broker's container runtime operation failed (for example, an image pull or container runtime failure)"
	case "runtime_unavailable":
		return "the container runtime is not available on the runtime broker; retry later"
	case "hub_unreachable":
		return "the runtime broker could not reach the Hub"
	case "nfs_unavailable":
		return "shared storage is not available on the runtime broker"
	case "workspace_storage_unconfigured":
		return "workspace storage is not configured for the runtime broker"
	case "conflict":
		return "the agent is in a conflicting state on the runtime broker"
	case api.BrokerErrCodeReloadUnconfirmed:
		return api.ReloadUnconfirmedMessage
	case api.LaunchCodePrivateStatePermissions, api.LaunchCodeRetiredProjectLayout, api.LaunchCodeImageDigestRequired, api.LaunchCodeSharedDirStorageUnconfigured:
		return launchCodeLabel(bf.Code)
	case api.LaunchCodeWorkspaceNotPermitted:
		return api.WorkspaceNotPermittedMessage(detail(api.BrokerErrDetailReason))
	case api.BrokerErrCodeLocalWorktreeRefused:
		// The broker's reason is built from fixed templates that name the
		// cause and the fix, filled in with paths, remotes (shown without
		// credentials) and, for the git-version cause, the git version
		// check's own text. It is still bounded to one printable line here.
		if reason := boundedBrokerText(detail(api.BrokerErrDetailReason)); reason != "" {
			return reason
		}
		return "the runtime broker could not create a local worktree of the project's checkout for this agent"
	case "":
		return fmt.Sprintf("the runtime broker returned an unrecognized error (status %d)", bf.Status)
	default:
		return fmt.Sprintf("the runtime broker reported %s", bf.Code)
	}
}

// maxBrokerTextRunes caps broker-supplied text shown to the user.
const maxBrokerTextRunes = 1024

// boundedBrokerText returns s as a single printable line of at most
// maxBrokerTextRunes runes. Only graphic characters and ASCII space are
// kept: control characters (including newlines and terminal escape
// introducers), format characters (including bidirectional overrides and
// zero-width characters) and line and paragraph separators are dropped.
// Surrounding space is trimmed.
func boundedBrokerText(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if !unicode.IsGraphic(r) && r != ' ' {
			continue
		}
		if n == maxBrokerTextRunes {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// renderBrokerFailure returns err's message with the relayed broker error
// replaced by a short failure category, plus the codes and request ID
// needed to find the full cause in the broker and Hub logs. ok is false
// when err does not relay a broker failure.
func renderBrokerFailure(err error) (string, bool) {
	apiErr, bf, ok := parseBrokerFailure(err)
	if !ok {
		return "", false
	}
	ref := []string{}
	if bf.Code != "" {
		ref = append(ref, "broker code: "+bf.Code)
	}
	ref = append(ref, fmt.Sprintf("broker status: %d", bf.Status))
	if apiErr.RequestID != "" {
		ref = append(ref, "request: "+apiErr.RequestID)
	}
	summary := fmt.Sprintf("runtime broker failure: %s (%s)", brokerFailureCategory(bf), strings.Join(ref, ", "))
	full := err.Error()
	if raw := apiErr.Error(); strings.Contains(full, raw) {
		return strings.Replace(full, raw, summary, 1), true
	}
	return summary, true
}
