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
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/filterquery"
	"github.com/GoogleCloudPlatform/scion/pkg/filterquery/schemas"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentinterrupt"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/avatars"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/labels"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	gouuid "github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

var tracer = otel.Tracer("scion-hub")

// msgSANotAvailableInProject is the ONE answer given for both "this service
// account does not exist" and "it exists but is not reachable from this
// project", everywhere a caller names a service account by ID.
//
// THE WHOLE POINT IS THAT THE TWO CASES ARE INDISTINGUISHABLE. Answering
// them differently — by message OR by status code — makes the endpoint an
// existence oracle: a caller who may create agents in their own project can
// enumerate other projects' service account IDs by watching which ones fail
// differently. "Does not exist" and "exists but is not yours" are one answer.
// Both branches must also use the same helper, since the response's `code`
// field distinguishes ValidationError from BadRequest just as visibly as the
// message does.
//
// The rationale was already written down at the project-settings default-SA
// path, which has collapsed the two cases since it was written; the agent
// create and PATCH paths did not follow it. This const exists so the three
// sites cannot drift back apart: a future edit to one message is now an edit
// to all three, which is the only version of this that stays true.
//
// It is deliberately vaguer than the messages around it. Once the account IS
// reachable from the caller's project, being specific discloses nothing they
// could not already read, so the "not verified" message that follows each of
// these checks stays specific on purpose.
//
// ⚠️ THE COST, WHICH IS REAL AND NOT A FREE WIN, AND WHICH LANDS ON WHOEVER
// VERIFIES THIS NEXT: the response no longer says which branch refused. Scope
// refusal and nonexistence are one answer to a caller — the point — and they are
// also one answer to a reviewer, who is not the intended audience but gets the
// same view.
//
// So a test that seeds an unreachable account and asserts "400, this message" is
// now satisfied by a fixture that never persisted the account at all. Before the
// collapse that mistake announced itself, because nonexistence answered
// differently. It is now indistinguishable from success at testing the thing.
//
// VERIFICATION THEREFORE HAS TO CONTROL THE FIXTURE, NOT READ THE RESPONSE:
//   - that the collapse holds — same request, account present-but-unreachable
//     versus absent, answers identical. requireIndistinguishable in
//     sa_existence_oracle_test.go, applied to all three sites.
//   - that the predicate still RUNS — account genuinely present in both arms,
//     only reachability varied, reachable admitted and unreachable refused.
//     Named rather than gestured at, because a reader should be able to check
//     this rather than take it. The tightest pair is PATCH's, both subtests of
//     TestBypassAgents_UpdateAgentServiceAccountChecks over one fixture:
//     "service account from another project is rejected" against "verified
//     in-project service account is still accepted". Create's pair is
//     TestAgentCreate_HubScopedSA_AssignableByCreatorAndAdmin against
//     TestAgentCreate_OtherProjectSA_StillRejected, which varies the kind of
//     scope as well as reachability — weaker, but both arms persist the account,
//     which is the property that matters here. Without an admitted arm, every
//     refusal test would still pass over a deleted predicate, for the wrong
//     reason.
//
// The neighbouring distinction — authorization refusal versus scope refusal — is
// still observable and is pinned by assertDeniedByAuthzNotByScope in
// handlers_agents_gcp_hubscope_test.go. Only scope-versus-nonexistence went
// dark, and it went dark on purpose.
//
// The wording names both causes without saying which one applies, so the
// caller knows to check registration and their own access (ptone/scion#3335).
const msgSANotAvailableInProject = "GCP service account is not available; it is not registered in this project or you are not authorized to use it"

// parseLabelFilters parses label=key=value query parameters into a map and
// validates the resulting labels against constraint rules.
func parseLabelFilters(params []string) (map[string]string, error) {
	if len(params) == 0 {
		return nil, nil
	}
	m := make(map[string]string, len(params))
	for _, lp := range params {
		k, v, ok := strings.Cut(lp, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid label filter %q: must be key=value", lp)
		}
		m[k] = v
	}
	if err := labels.Validate(m); err != nil {
		return nil, fmt.Errorf("invalid label filter: %w", err)
	}
	return m, nil
}

// maxRelationshipIDs caps the id[] relationship filter (ptone/scion#2146).
// Unbounded, it is one IN(...) bind list per caller, limited
// only by the ~1 MB HTTP header size (roughly 25k UUIDs) — that both bloats
// the query next to AuthorizedProjectIDs and costs query-planning time far
// beyond what the real use (a CLI-resolved Ancestry chain, or a lineage
// root's own small candidate set) ever needs.
const maxRelationshipIDs = 256

// applyAgentAttributeAndRelationshipFilters reads the ownerId, ancestorId,
// harnessConfig, id, and lineageRootId query params shared by listAgents and
// listProjectAgents into filter. Factored into one place so the two list
// endpoints cannot drift on these narrowing-only filters (ptone/scion#2146).
//
// Every field this sets is combined with the rest of the caller's filter
// (including any authorization predicate, such as AuthorizedProjectIDs) using
// AND — see the field docs on store.AgentFilter. None of them may be used to
// widen a result beyond what the caller was already authorized to list.
//
// Returns a non-nil error (a caller-facing message, suitable for a 400) only
// when id[] exceeds maxRelationshipIDs.
func applyAgentAttributeAndRelationshipFilters(filter *store.AgentFilter, query url.Values) error {
	filter.RequestedOwnerID = query.Get("ownerId")
	filter.AncestorID = query.Get("ancestorId")
	filter.HarnessConfig = query.Get("harnessConfig")
	if ids := query["id"]; len(ids) > 0 {
		if len(ids) > maxRelationshipIDs {
			return fmt.Errorf("id: too many values (%d); maximum is %d", len(ids), maxRelationshipIDs)
		}
		// Canonicalize (dedupe + sort) before this reaches the cursor
		// binding, like every other set-like filter field (Finding 8) —
		// otherwise the same logical request with id= params in a
		// different order mints a different cursor binding, and a cursor
		// minted under one ordering is rejected when replayed under
		// another.
		filter.IDs = canonicalizeStringSlice(append([]string{}, ids...))
	}
	filter.LineageRootID = query.Get("lineageRootId")
	return nil
}

type ListAgentsResponse struct {
	Agents     []AgentWithCapabilities `json:"agents"`
	NextCursor string                  `json:"nextCursor,omitempty"`
	TotalCount int                     `json:"totalCount"`
	// TotalCountApproximate marks TotalCount as a lower bound rather than an
	// exact count: the agent-list rule's count pass stopped at
	// authorizedListMaxCandidates candidates (see listReadableAgents).
	TotalCountApproximate bool `json:"totalCountApproximate,omitempty"`
	// Sort and Dir echo the request's sort mode. Both are omitted unless
	// the request supplied "sort": legacy-mode responses never set these.
	Sort string `json:"sort,omitempty"`
	Dir  string `json:"dir,omitempty"`
	// Complete is set only when the request supplied "fit" (sorted mode): true
	// iff the phase-independent candidate set (both legacy "phase=" and any
	// `phase:` terms in "q=" stripped) had at most fit members, in which case
	// Agents is that whole unphased readable subset — callers sending "fit"
	// with a phase filter must apply phase filtering locally when Complete is
	// true (when Complete is false, Agents is a page of rows with the full
	// phase filter applied). On the project user path it is also false when
	// the complete response would exceed the per-request decision budget
	// (completeBranchMaxCandidates); the response is then an
	// ordinary paged one. A pointer so "fit not sent" (nil, omitted) is
	// distinguishable from "fit sent, complete: false".
	Complete *bool `json:"complete,omitempty"`
	// Stats is populated only when the request supplied "stats=1". It is
	// computed over the phase-independent request filter (legacy Phase and any
	// `phase:` terms in Query cleared), keeping other filter terms and
	// label/scope/projectId/broker/includeDeleted, and (project user path)
	// read-filtered the same way the page is.
	Stats        *ListAgentsStats `json:"stats,omitempty"`
	ServerTime   time.Time        `json:"serverTime"`
	Capabilities *Capabilities    `json:"_capabilities,omitempty"`
}

// ListAgentsStats is the sorted-mode "stats" response block.
type ListAgentsStats struct {
	// Total is the readable, label(k=v)-filtered count, phase NOT
	// applied. It is exact unless TotalApproximate is set. For a user
	// caller on the global endpoint it is capped at 2,000: only the first
	// authorizedListMaxCandidates candidates are read.
	Total int `json:"total"`
	// Running is the count of phase == "running" among the same population,
	// always present regardless of the request's own phase filter.
	Running int `json:"running"`
	// TotalApproximate marks Total and Running as lower bounds: the
	// global endpoint read only the first authorizedListMaxCandidates
	// candidates (see buildGlobalAgentStats).
	TotalApproximate bool `json:"totalApproximate,omitempty"`
	// Agents is exactly the counted population as [id, phase] pairs. On
	// the global endpoint it is nil, and so omitted from the response,
	// when TotalApproximate is set (a user caller with more than 2,000
	// candidates), and for an agent caller when Total exceeds 2,000. The
	// project endpoint is already bounded by the 2,000 candidate
	// ceiling, so it is never omitted there.
	//
	// A *slice, not a slice: encoding/json's omitempty on a plain slice
	// can't distinguish "intentionally empty" (Total == 0, an empty but
	// present array) from "omitted" — both have len 0. omitempty on a
	// pointer checks only nilness, which is exactly the distinction this
	// field needs.
	Agents *[][2]string `json:"agents,omitempty"`
}

// maxAgentCreateBodySize bounds POST /api/v1/agents and
// POST /api/v1/projects/{projectId}/agents request bodies at 16 MiB
// (16,777,216 bytes).
//
// Sizing arithmetic:
//   - Create-time secrets: up to maxCreateAgentSecrets (50) entries of up to
//     maxCreateAgentSecretValueBytes (64 KiB) each = 3.125 MiB raw (~4.17 MiB /
//     4.37 MB base64-encoded, plus JSON framing).
//   - HomeFiles (64 KiB cap), labels, ScionConfig, and JSON framing: < 128 KiB.
//   - WorkspaceFiles manifest (non-git workspace bootstrap): each transfer.FileInfo
//     entry marshals to 120 B + len(path) including the array comma (~170-177 B
//     for 50-57 byte paths). 16 MiB accommodates ~95k-98k files on its own or
//     ~70k files alongside worst-case secrets; extreme manifests above 16 MiB
//     are intentionally rejected with 413 payload_too_large.
const maxAgentCreateBodySize = 16 << 20

const agentCreateBodyTooLargeMsg = "request body exceeds the 16 MiB maximum size (for example, the workspace file manifest is too large)"

// Structural decode limits for POST /api/v1/agents and
// POST /api/v1/projects/{projectId}/agents (ptone/scion#9658).
//
// The 16 MiB outer byte bound (maxAgentCreateBodySize) accommodates large
// legitimate non-git workspace manifests (~95k-100k transfer.FileInfo entries
// on their own, or ~70k alongside worst-case create-time secrets), but an
// unguarded json.Decoder can still amplify dense arrays of empty objects or
// small strings into many times the raw body size in Go heap allocations.
//
// These streaming token-level bounds are enforced before decoding into
// CreateAgentRequest so pathological structures fail fast with bounded
// memory while keeping maximal legal 16 MiB payloads comfortably within budget:
//   - maxAgentCreateJSONDepth (32): CreateAgentRequest nests at most ~6 levels
//     (e.g. root -> config -> mcp_servers -> <name> -> env -> <key>).
//   - maxAgentCreateWorkspaceFiles (175,000): strictly above the ~150k-164k
//     minimal short-path FileInfo entries (mode omitted) that can fit in 16 MiB,
//     so legitimate over-limit manifests hit the 16 MiB 413 payload_too_large
//     bound rather than a 400 structural error.
//   - maxAgentCreateArrayElements (4,096): comfortably above any legal
//     secrets (50), volumes, command_args, services, skills, or plugin lists.
//   - maxAgentCreateObjectKeys (4,096): comfortably above any legal labels,
//     config.env, or mcp_servers map.
//   - maxAgentCreateTotalValues (1,000,000): a 175k-file manifest uses ~700k-875k
//     JSON values (1 object + 3-4 fields per FileInfo); this caps nested
//     container fan-out across the whole document.
const (
	maxAgentCreateJSONDepth      = 32
	maxAgentCreateWorkspaceFiles = 175_000
	maxAgentCreateArrayElements  = 4_096
	maxAgentCreateObjectKeys     = 4_096
	maxAgentCreateTotalValues    = 1_000_000
)

// errCreateAgentScanAborted is an internal sentinel returned by onProjectID
// when an HTTP response has already been written (e.g. 403/404) and scanning
// must stop immediately.
var errCreateAgentScanAborted = errors.New("create agent scan aborted")

const maxAgentCreateUnknownFieldReportBytes = 64

type createAgentJSONScanner struct {
	dec               *json.Decoder
	totalValues       int
	onProjectID       func(projectID string) error
	seenProjectIDKey  bool
	seenProjectID     bool
	hasUnknownField   bool
	firstUnknownField string
}

func formatCreateAgentUnknownFieldName(key string) string {
	if len(key) <= maxAgentCreateUnknownFieldReportBytes {
		return key
	}
	return truncateUTF8Bytes(key, maxAgentCreateUnknownFieldReportBytes) + "..."
}

var (
	createAgentKnownFieldsExact map[string]struct{}
	createAgentKnownFieldNames  []string
)

func init() {
	t := reflect.TypeOf(CreateAgentRequest{})
	createAgentKnownFieldsExact = make(map[string]struct{}, t.NumField())
	createAgentKnownFieldNames = make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		createAgentKnownFieldsExact[name] = struct{}{}
		createAgentKnownFieldNames = append(createAgentKnownFieldNames, name)
	}
}

func isKnownCreateAgentField(key string) bool {
	if _, ok := createAgentKnownFieldsExact[key]; ok {
		return true
	}
	for _, known := range createAgentKnownFieldNames {
		if strings.EqualFold(key, known) {
			return true
		}
	}
	return false
}

func (sc *createAgentJSONScanner) countValue() error {
	sc.totalValues++
	if sc.totalValues > maxAgentCreateTotalValues {
		return fmt.Errorf("JSON payload exceeds maximum element count (%d)", maxAgentCreateTotalValues)
	}
	return nil
}

func (sc *createAgentJSONScanner) scanTopLevel() error {
	if err := sc.countValue(); err != nil {
		return err
	}
	tok, err := sc.dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return fmt.Errorf("expected JSON object")
	}
	return sc.scanValueAfterToken(tok, 0, maxAgentCreateArrayElements)
}

func (sc *createAgentJSONScanner) scanValue(depth int, arrayLimit int) error {
	if err := sc.countValue(); err != nil {
		return err
	}
	tok, err := sc.dec.Token()
	if err != nil {
		return err
	}
	return sc.scanValueAfterToken(tok, depth, arrayLimit)
}

func (sc *createAgentJSONScanner) scanValueAfterToken(tok json.Token, depth int, arrayLimit int) error {
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if depth+1 > maxAgentCreateJSONDepth {
		return fmt.Errorf("JSON nesting depth exceeds maximum (%d)", maxAgentCreateJSONDepth)
	}
	switch delim {
	case '{':
		keys := 0
		for sc.dec.More() {
			keys++
			if keys > maxAgentCreateObjectKeys {
				return fmt.Errorf("JSON object exceeds maximum key count (%d)", maxAgentCreateObjectKeys)
			}
			keyTok, err := sc.dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("expected JSON object key")
			}
			if depth == 0 && !sc.hasUnknownField && !isKnownCreateAgentField(key) {
				sc.hasUnknownField = true
				sc.firstUnknownField = formatCreateAgentUnknownFieldName(key)
			}
			if depth == 0 && strings.EqualFold(key, "projectId") && sc.onProjectID != nil {
				if sc.seenProjectIDKey {
					return fmt.Errorf("duplicate projectId")
				}
				sc.seenProjectIDKey = true
				if err := sc.countValue(); err != nil {
					return err
				}
				valTok, err := sc.dec.Token()
				if err != nil {
					return err
				}
				switch v := valTok.(type) {
				case string:
					if v != "" {
						sc.seenProjectID = true
						if err := sc.onProjectID(v); err != nil {
							return err
						}
					}
				case nil:
					// JSON null leaves string field empty in encoding/json.
				default:
					return fmt.Errorf("projectId must be a string")
				}
				continue
			}
			childArrayLimit := maxAgentCreateArrayElements
			if depth == 0 && strings.EqualFold(key, "workspaceFiles") {
				childArrayLimit = maxAgentCreateWorkspaceFiles
			}
			if err := sc.scanValue(depth+1, childArrayLimit); err != nil {
				return err
			}
		}
		endTok, err := sc.dec.Token()
		if err != nil {
			return err
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
			return fmt.Errorf("expected closing '}'")
		}
		return nil

	case '[':
		elems := 0
		for sc.dec.More() {
			elems++
			if elems > arrayLimit {
				return fmt.Errorf("JSON array exceeds maximum element count (%d)", arrayLimit)
			}
			if err := sc.scanValue(depth+1, maxAgentCreateArrayElements); err != nil {
				return err
			}
		}
		endTok, err := sc.dec.Token()
		if err != nil {
			return err
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != ']' {
			return fmt.Errorf("expected closing ']'")
		}
		return nil

	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

// readBoundedCreateAgentRequest enforces both the 16 MiB byte bound and
// structural element-count/depth bounds before decoding into dst. When
// onProjectID is non-nil, it is called as soon as the top-level projectId
// is encountered (rejecting duplicates) so callers can authorize before full
// decode.
func readBoundedCreateAgentRequest(
	w http.ResponseWriter,
	r *http.Request,
	dst *CreateAgentRequest,
	onProjectID func(projectID string) error,
) bool {
	if r.Body == nil {
		BadRequest(w, "Invalid request body: empty request body")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentCreateBodySize)

	var buf bytes.Buffer
	sc := &createAgentJSONScanner{
		dec:         json.NewDecoder(io.TeeReader(r.Body, &buf)),
		onProjectID: onProjectID,
	}
	if err := sc.scanTopLevel(); err != nil {
		if errors.Is(err, errCreateAgentScanAborted) {
			return false
		}
		if isMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", agentCreateBodyTooLargeMsg, nil)
			return false
		}
		BadRequest(w, "Invalid request body: "+err.Error())
		return false
	}

	if _, err := sc.dec.Token(); err != io.EOF {
		if isMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", agentCreateBodyTooLargeMsg, nil)
			return false
		}
		BadRequest(w, "Invalid request body: unexpected trailing data")
		return false
	}

	if onProjectID != nil && !sc.seenProjectID {
		ValidationError(w, "projectId is required", nil)
		return false
	}

	if sc.hasUnknownField {
		BadRequest(w, fmt.Sprintf("Invalid request body: unknown field %q", sc.firstUnknownField))
		return false
	}

	bodyBytes, err := normalizeCreateAgentThinkingLevel(buf.Bytes())
	if err != nil {
		BadRequest(w, err.Error())
		return false
	}

	if err := json.NewDecoder(bytes.NewReader(bodyBytes)).Decode(dst); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return false
	}
	return true
}

// findJSONObjectKey locates target in m, preferring an exact match and falling
// back to a case-insensitive match (matching encoding/json struct decoding).
func findJSONObjectKey(m map[string]json.RawMessage, target string) (string, bool) {
	if _, ok := m[target]; ok {
		return target, true
	}
	for k := range m {
		if strings.EqualFold(k, target) {
			return k, true
		}
	}
	return "", false
}

// normalizeCreateAgentThinkingLevel rewrites a string config.thinking_level
// shorthand ("low", "medium", "high", "max", case-insensitive) into its
// integer value before decoding CreateAgentRequest (ptone/scion#3461).
// Non-string values (integers, null, etc.) are left untouched so existing
// decoding and 0-100 range checks behave identically.
func normalizeCreateAgentThinkingLevel(raw []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return raw, nil
	}
	cfgKey, ok := findJSONObjectKey(top, "config")
	if !ok {
		return raw, nil
	}
	cfgTrimmed := bytes.TrimSpace(top[cfgKey])
	if len(cfgTrimmed) == 0 || cfgTrimmed[0] != '{' {
		return raw, nil
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(cfgTrimmed, &cfg); err != nil || cfg == nil {
		return raw, nil
	}
	tlKey, ok := findJSONObjectKey(cfg, "thinking_level")
	if !ok {
		return raw, nil
	}
	tlTrimmed := bytes.TrimSpace(cfg[tlKey])
	if len(tlTrimmed) == 0 || tlTrimmed[0] != '"' {
		return raw, nil
	}
	var rawName string
	if err := json.Unmarshal(tlTrimmed, &rawName); err != nil {
		return raw, nil
	}
	level, ok := api.ParseThinkingLevelName(rawName)
	if !ok {
		return nil, fmt.Errorf("invalid thinking_level %q: must be an integer from %d to %d or one of %s", rawName, api.ThinkingLevelMin, api.ThinkingLevelMax, api.ThinkingLevelAcceptedNames)
	}
	cfg[tlKey] = json.RawMessage(strconv.Itoa(level))
	rewrittenCfg, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	top[cfgKey] = rewrittenCfg
	return json.Marshal(top)
}

// readBoundedAgentJSON caps r.Body with http.MaxBytesReader and decodes JSON
// into dst. On failure it writes 413 payload_too_large (for *http.MaxBytesError)
// or 400 invalid_request and returns false.
func readBoundedAgentJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst interface{}) bool {
	return readBoundedAgentJSONWithMessage(w, r, maxBytes, "request body exceeds maximum size", dst)
}

func readBoundedAgentJSONWithMessage(w http.ResponseWriter, r *http.Request, maxBytes int64, tooLargeMsg string, dst interface{}) bool {
	return decodeJSONWithLimit(w, r, maxBytes, tooLargeMsg, dst)
}

type CreateAgentRequest struct {
	Name            string `json:"name"`
	ProjectID       string `json:"projectId"`
	RuntimeBrokerID string `json:"runtimeBrokerId,omitempty"` // Optional: uses project's default if not specified
	Template        string `json:"template"`
	HarnessConfig   string `json:"harnessConfig,omitempty"` // Explicit harness config name (used during sync when template may not be on Hub)
	HarnessAuth     string `json:"harnessAuth,omitempty"`   // Late-binding override for auth_selected_type
	// ManagedAgent selects hub-direct managed-agent execution (e.g. managed:google),
	// bypassing Runtime Brokers entirely. Mutually exclusive with RuntimeBrokerID
	// and ExpectedRuntimeTargetID.
	ManagedAgent  bool              `json:"managedAgent,omitempty"`
	Task          string            `json:"task,omitempty"`
	Branch        string            `json:"branch,omitempty"`
	Workspace     string            `json:"workspace,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Config        *api.ScionConfig  `json:"config,omitempty"`
	Attach        bool              `json:"attach,omitempty"`        // If true, signals interactive attach mode to the broker/harness
	ProvisionOnly bool              `json:"provisionOnly,omitempty"` // If true, provision only (write task to prompt.md) without starting
	// WorkspaceFiles is populated for non-git workspace bootstrap.
	// When present, the Hub generates signed upload URLs instead of dispatching immediately.
	WorkspaceFiles []transfer.FileInfo `json:"workspaceFiles,omitempty"`
	// WorkspaceBootstrapCapable hints that the client has a local non-git
	// workspace root it can upload via sync-to / sync-to/finalize if the Hub
	// responds with WorkspaceUploadRequired: true. Strictly a capability hint,
	// never an assertion of shared storage or host paths.
	WorkspaceBootstrapCapable bool `json:"workspaceBootstrapCapable,omitempty"`
	// GatherEnv enables the env-gather flow where the broker evaluates env
	// completeness and may return a 202 requiring the CLI to supply missing values.
	GatherEnv bool `json:"gatherEnv,omitempty"`
	// Notify subscribes the creating agent/user to status notifications for the new agent.
	Notify bool `json:"notify,omitempty"`
	// CleanupMode controls stale-existing-agent cleanup behavior during create:
	// "strict" (default) fails create if broker cleanup fails; "force" continues.
	CleanupMode string `json:"cleanupMode,omitempty"`
	// Resume signals that the caller wants to resume an existing stopped agent
	// rather than create a brand-new one. When true and a stopped agent with
	// the same name exists, the Hub recovers it instead of creating fresh.
	Resume bool `json:"resume,omitempty"`
	// ForceResume permits resuming an agent the Hub considers failed
	// (phase=error), such as one whose host crashed mid-run. Without it such an
	// agent is rejected as a duplicate. Only meaningful alongside Resume, and
	// deliberately does NOT cover phase=running: a live agent must not be
	// recreated out from under itself. The harness receives its resume flag so
	// the prior session is continued rather than restarted fresh.
	ForceResume bool `json:"forceResume,omitempty"`
	// ExpectedRuntimeTargetID is an optional staleness guard: the runtime
	// target the client expects the agent to land on (flat Runtime Brokers,
	// .design/flat-runtime-brokers-contract.md section 9).
	ExpectedRuntimeTargetID string `json:"expectedRuntimeTargetId,omitempty"`
	// NoAuth indicates the agent should start with zero injected credentials.
	// When true, the Hub skips secret resolution and the broker skips credential injection.
	NoAuth bool `json:"noAuth,omitempty"`
	// AgentRole specifies the requested authorization role for the agent.
	// Valid values: "none", "readonly", "baseline", "full".
	// When omitted, user requests use the configured default and agent requests
	// inherit the parent role. The project maximum caps both paths.
	AgentRole string `json:"agentRole,omitempty"`
	// MessageMode specifies the initial message mode for the agent.
	// Valid values: "none", "owner", "direct", "tree", "project", "hub".
	// When omitted, resolved from template, parent inheritance, or "project" default.
	MessageMode string `json:"messageMode,omitempty"`
	// SuspendPolicy sets the agent's automatic suspension policy ("auto" or "never").
	// Setting this field requires the lifecycle.never_suspend experiment; when omitted,
	// defaults to "auto".
	SuspendPolicy string `json:"suspendPolicy,omitempty"`
	// GCPIdentity specifies the GCP identity assignment for the agent.
	// Controls metadata server behavior and optional service account binding.
	GCPIdentity *GCPIdentityAssignment `json:"gcp_identity,omitempty"`
	// AcceptAsyncLaunch is the client's non-blocking-launch opt-in.
	// Persisted as store.Agent.LaunchAsyncOptIn because env finalize and
	// workspace finalize launch in later requests (see asyncLaunchEligible).
	// Scheduled creates set the opt-in server-side rather than from client input.
	AcceptAsyncLaunch bool `json:"acceptAsyncLaunch,omitempty"`
	// Secrets supplies agent-scoped secrets to store at creation time (behind
	// hub.agent_secrets). Stored directly in the secret backend after commit
	// and before dispatch; never copied into AppliedConfig, CreateInputs, logs
	// or audit payloads.
	Secrets []AgentSecretInput `json:"secrets,omitempty"`
	// Avatar specifies an optional explicit avatar assignment (family, body,
	// palette) validated against the Hub's installed avatar catalog. When
	// omitted, automatic project-wide unique assignment applies.
	Avatar *avatars.ExplicitRequest `json:"avatar,omitempty"`
}

// GCPIdentityAssignment specifies GCP identity configuration for agent creation.
type GCPIdentityAssignment struct {
	MetadataMode     string `json:"metadata_mode"`                // "block", "passthrough", "assign"
	ServiceAccountID string `json:"service_account_id,omitempty"` // Required when mode is "assign"
}

type CreateAgentResponse struct {
	Agent    *store.Agent `json:"agent"`
	Warnings []string     `json:"warnings,omitempty"`
	// Provisioned reports whether the runtime broker provisioned the agent on
	// a provision-only create (ptone/scion#2876). True when provisioning
	// succeeded, false when the agent record was kept after a broker
	// provisioning failure (which also adds an api.ProvisionFailedWarningPrefix
	// warning), and nil when not applicable (full create/start, workspace
	// bootstrap, or older hubs).
	Provisioned *bool `json:"provisioned,omitempty"`
	// AlreadyRunning is true when an explicit resume request targeted an agent
	// that was already running (for example, auto-woken before the user ran
	// `scion resume`); no broker dispatch or state mutation occurred.
	AlreadyRunning bool `json:"alreadyRunning,omitempty"`
	// UploadURLs is populated during workspace bootstrap (non-git projects).
	// The CLI uploads files to these URLs, then calls finalize to trigger dispatch.
	UploadURLs []transfer.UploadURLInfo `json:"uploadUrls,omitempty"`
	// Expires indicates when the upload URLs expire.
	Expires *time.Time `json:"expires,omitempty"`
	// WorkspaceUploadRequired is true when the Hub created the agent in
	// provisioning phase and requires the client to upload the local workspace
	// via sync-to and sync-to/finalize before broker dispatch.
	WorkspaceUploadRequired bool `json:"workspaceUploadRequired,omitempty"`
	// EnvGather is populated when the broker returns 202, indicating env
	// vars need to be gathered from the CLI before the agent can start.
	EnvGather *EnvGatherResponse `json:"envGather,omitempty"`
	// TrajectoryCapture reports the effective Track 2 capture policy for the
	// agent's project when experiment tokenomics.trajectory_capture is on.
	TrajectoryCapture *telemetrycontract.TrajectoryCapturePolicyStatus `json:"trajectory_capture,omitempty"`
	// BrokerSelectionTier reports which precedence tier chose the agent's
	// runtime broker: "explicit", "project_default", "hub_default", or "auto".
	// Omitted for managed (hub-direct) agents.
	BrokerSelectionTier string `json:"brokerSelectionTier,omitempty"`
}

func (s *Server) trajectoryCaptureStatusForProject(ctx context.Context, project *store.Project) *telemetrycontract.TrajectoryCapturePolicyStatus {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) || project == nil {
		return nil
	}
	status := s.resolveTrajectoryCapturePolicy(ctx, project)
	return &status
}

// EnvGatherResponse contains env requirements relayed from the broker.
type EnvGatherResponse struct {
	AgentID     string                   `json:"agentId"`
	Required    []string                 `json:"required"`
	HubHas      []EnvSource              `json:"hubHas"`
	BrokerHas   []string                 `json:"brokerHas"`
	Needs       []string                 `json:"needs"`
	SecretInfo  map[string]SecretKeyInfo `json:"secretInfo,omitempty"`
	HubWarnings []string                 `json:"hubWarnings,omitempty"`
}

// EnvSource tracks which scope provided an env var key.
type EnvSource struct {
	Key   string `json:"key"`
	Scope string `json:"scope"`
}

// SubmitEnvRequest is the request body for submitting gathered env vars.
type SubmitEnvRequest struct {
	Env map[string]string `json:"env"`
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listAgents(w, r)
	case http.MethodPost:
		s.createAgent(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	if !checkAgentReadScope(w, r) {
		return
	}
	// The listing performs no authorization-state writes, so one input memo
	// serves every authorization decision this request makes.
	r = r.WithContext(withAuthzInputMemo(r.Context()))

	ctx := r.Context()
	query := r.URL.Query()
	identity := GetIdentityFromContext(ctx)

	// An agent delegated credential lists through the delegated list arm
	// only, and never reaches ResolveListScopes below, which has no scope
	// for it (.design/agent-delegation.md §11.8).
	if d, ok := identity.(*DelegatedAgentIdentity); ok && d != nil {
		s.listAgentsDelegated(w, r, d)
		return
	}

	// Sorted mode validates sort and dir before either short-circuit below,
	// so an invalid value is a 400 for every caller and the short-circuit
	// echo only ever carries validated values. Without sort, nothing here
	// runs and both short-circuits return the legacy empty list.
	sorted := isSortedModeRequest(query)
	if sorted {
		perfSetEndpoint(ctx, perfEndpointAgentsGlobalSorted)
	} else {
		perfSetEndpoint(ctx, perfEndpointAgentsGlobalLegacy)
	}
	var sortParam, dirParam string
	if sorted {
		var ok bool
		if sortParam, dirParam, ok = parseSortAndDir(w, query); !ok {
			return
		}
	}
	// The ids= format check runs before any authorization or store call
	// (see parseAgentListIDs).
	if !validateAgentListIDs(w, query, agentListLimit(query), sorted) {
		return
	}

	// writeShortCircuit writes the empty list for an unauthenticated or
	// None-scope caller. In sorted mode it first validates the remaining
	// sorted parameters (fit, cursor exclusion), so an invalid fit is a 400
	// for these callers exactly as for a caller with scope.
	writeShortCircuit := func() {
		p := agentListParams{view: legacyAgentListView(query)}
		if sorted {
			var ok bool
			if p, ok = parseAgentListParamsAfterSortDir(w, query, agentListLimit(query), sortParam, dirParam); !ok {
				return
			}
		}
		s.writeAgentList(ctx, w, p.view, agentListIncludes{}, sortedShortCircuitResponse(p))
	}

	// RS2: Unauthenticated callers get an empty list immediately.
	if identity == nil {
		writeShortCircuit()
		return
	}

	// RS2: Resolve authorization scope FIRST — before building filter or cursor
	// binding. This is the single authoritative scope decision for the request.
	scopeDone := perfPhaseStart(ctx, perfPhaseListScopeAuthz)
	scopeResult, err := s.authzService.ResolveListScopes(ctx, identity, "agent.list")
	scopeDone()
	if err != nil {
		if errors.Is(err, authz.ErrUnresolvablePrincipalScope) {
			// ptone/scion#3441: a principal whose ID cannot be resolved in the
			// local store (e.g. a federated user/agent with an "issuer:subject"
			// ID) holds no local grants and cannot read any row. Fail closed
			// with an empty 200 without querying the store, matching listSkills
			// (ptone/scion#1954). Log principal type only — never raw ID.
			logAuthzCheckFault(ctx, nil, "list_agents_scope",
				"listAgents: unresolvable principal scope; failing closed with empty list", err,
				"principal_type", identity.Type())
			writeShortCircuit()
			return
		}
		logAuthzCheckFault(ctx, nil, "list_agents_scope",
			"listAgents: authorization scope resolution failed (fail-closed)", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"unable to resolve authorization", nil)
		return
	}

	if scopeResult.Scopes.IsNone() {
		// Legitimate no-authority result. Return empty list without querying
		// the store. No broad resource query is issued for None.
		writeShortCircuit()
		return
	}

	filter, queryScope, ok := s.agentListQueryFilter(ctx, w, query, identity, scopeResult.Scopes.Contains)
	if !ok {
		return
	}

	// RS2: Push the authorized project predicate into the store filter.
	// This INTERSECTS with all other caller filters — it never replaces
	// or unions with them. For All, AuthorizedProjectIDs remains nil, but
	// project-scoped constraint exclusions still apply.
	if !scopeResult.Scopes.IsAll() {
		filter.AuthorizedProjectIDs = canonicalizeStringSlice(scopeResult.Scopes.ProjectIDs())
	}
	if len(scopeResult.ExcludedProjectIDs) > 0 {
		filter.ExcludedProjectIDs = canonicalizeStringSlice(append([]string{}, scopeResult.ExcludedProjectIDs...))
	}

	scopeParam := query.Get("scope")
	legacyMine := query.Get("mine") == "true"
	if queryScope != store.AgentQueryScopeNone {
		effectiveLegacy := scopeParam
		if effectiveLegacy != "mine" && effectiveLegacy != "shared" {
			if legacyMine {
				effectiveLegacy = "mine"
			} else {
				effectiveLegacy = ""
			}
		}
		if queryScope == store.AgentQueryScopeConflict || (effectiveLegacy != "" && effectiveLegacy != string(queryScope)) {
			// Contradictory scope terms (e.g. is:mine -is:mine, or is:mine with legacy scope=shared)
			// intersect to empty.
			filter.ProjectID = store.ImpossibleFilterUUID
			scopeParam = ""
			legacyMine = false
		} else {
			scopeParam = string(queryScope)
			legacyMine = false
		}
	}

	classifyDone := perfPhaseStart(ctx, perfPhaseListScopeAuthz)
	classification, err := s.resolveProjectListClassification(
		ctx, identity, scopeParam, legacyMine, scopeResult, "listAgents")
	classifyDone()
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"unable to resolve authorization", nil)
		return
	}
	filter.MemberOrOwnerProjectIDs = classification.OwnedProjectIDs
	filter.MemberProjectIDs = classification.SharedProjectIDs
	filter.ExcludedProjectIDs = append(filter.ExcludedProjectIDs, classification.ExcludedOwnedProjectIDs...)

	limit := agentListLimit(query)

	// Finding 8: Canonicalize all set-like filter fields before hashing.
	if len(filter.ExcludedProjectIDs) > 0 {
		filter.ExcludedProjectIDs = canonicalizeStringSlice(filter.ExcludedProjectIDs)
	}
	if len(filter.MemberOrOwnerProjectIDs) > 1 {
		filter.MemberOrOwnerProjectIDs = canonicalizeStringSlice(filter.MemberOrOwnerProjectIDs)
	}
	if len(filter.MemberProjectIDs) > 1 {
		filter.MemberProjectIDs = canonicalizeStringSlice(filter.MemberProjectIDs)
	}

	if sorted {
		// Sorted mode: the SQL scope predicate baked into filter above
		// (AuthorizedProjectIDs, classification, etc.) narrows the
		// candidates, and listAgentsSorted applies the same per-agent read
		// rule as the legacy branch below. Dispatched after every gate and
		// filter-building step above, so caps/messageability for returned
		// rows run through the same identity and filter the legacy branch
		// uses.
		// sort and dir were already validated above; only the remaining
		// parameters are parsed here, at the same point in the request as
		// before, so the order of 400s is unchanged.
		params, ok := parseAgentListParamsAfterSortDir(w, query, limit, sortParam, dirParam)
		if !ok {
			return
		}
		s.listAgentsSorted(w, r, filter, params, identity)
		return
	}

	// RS2: Cursor binding computed AFTER authorization scope and all caller
	// filters are set. The binding includes the authorization predicate and
	// principal/credential context so a cursor minted before an authority,
	// group, constraint, or credential-scope change cannot be replayed.
	cursorBinding := scopedCursorBinding("agents", filter, identity)
	cursor := query.Get("cursor")
	if cursor != "" {
		if err := validateAuthorizedListCursor(cursor, cursorBinding); err != nil {
			writeInvalidCursor(w)
			return
		}
	}

	// Agent-list rule (ptone/scion#3346): for a user caller, an agent appears
	// in an agent list, its pages and its totalCount only if the caller can
	// read that agent. listAgents and listProjectAgents both apply it, so the
	// two endpoints return the same set for the same project. The SQL scope
	// predicate above narrows the candidates; listAgentsLegacyPage then
	// keeps only the readable ones.
	result, err := s.listAgentsLegacyPage(ctx, identity, filter, cursor, cursorBinding, limit)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	agents, scopeCap := s.buildGlobalAgentPage(ctx, identity, result.Items)

	s.writeAgentList(ctx, w, legacyAgentListView(query), parseAgentListIncludes(query), ListAgentsResponse{
		Agents:                agents,
		NextCursor:            result.NextCursor,
		TotalCount:            result.TotalCount,
		TotalCountApproximate: result.TotalCountApproximate,
		ServerTime:            time.Now().UTC(),
		Capabilities:          scopeCap,
	})
}

// agentListQueryFilter builds the caller filters of a hub agent list
// request from query: the projectId filter (a slug resolves only to a
// project inside the caller's list scope, reported by projectInScope),
// broker, phase, deleted, attribute, relationship and label filters. It
// adds no authorization predicate. On a malformed filter it writes the 400
// and reports false.
func (s *Server) agentListQueryFilter(ctx context.Context, w http.ResponseWriter, query url.Values, identity Identity, projectInScope func(projectID string) bool) (store.AgentFilter, store.AgentQueryScope, bool) {
	// RS2: Slug-to-ID resolution for projectId filter.
	// If projectId looks like a slug (not a UUID), resolve it to a project ID.
	// The resolution must not reveal whether a project outside the caller's
	// scope exists: nonexistent and unauthorized slugs are externally
	// indistinguishable — both silently produce an unmatched filter that
	// returns zero results.
	projectID := query.Get("projectId")
	if projectID != "" && gouuid.Validate(projectID) != nil {
		// Looks like a slug. Resolve within the authorized scope to prevent
		// the slug lookup from disclosing projects outside the caller's authority.
		project, lookupErr := s.store.GetProjectBySlug(ctx, projectID)
		if lookupErr != nil || project == nil {
			// Slug not found — indistinguishable from unauthorized.
			projectID = ""
		} else if !projectInScope(project.ID) {
			// Project exists but is outside the caller's authorized scope.
			// Treat identically to "not found", so existence is not revealed.
			projectID = ""
		} else {
			projectID = project.ID
		}
		// When slug resolution fails (not found or unauthorized), leave
		// projectID empty. The store filter will return all authorized agents
		// (no project restriction), which is correct: it prevents the caller
		// from distinguishing "slug doesn't exist" from "slug exists but I
		// can't see it".
		if projectID == "" {
			// Force empty result: filter to an impossible project ID so the
			// caller cannot infer slug existence from result count changes.
			projectID = store.ImpossibleFilterUUID
		}
	}

	filter := store.AgentFilter{
		ProjectID:       projectID,
		RuntimeBrokerID: query.Get("runtimeBrokerId"),
		Phase:           query.Get("phase"),
		IncludeDeleted:  query.Get("includeDeleted") == "true",
	}
	if err := applyAgentAttributeAndRelationshipFilters(&filter, query); err != nil {
		BadRequest(w, err.Error())
		return store.AgentFilter{}, store.AgentQueryScopeNone, false
	}

	if labelParams := query["label"]; len(labelParams) > 0 {
		parsed, err := parseLabelFilters(labelParams)
		if err != nil {
			BadRequest(w, err.Error())
			return store.AgentFilter{}, store.AgentQueryScopeNone, false
		}
		filter.Labels = parsed
	}

	var queryScope store.AgentQueryScope
	if rawQ := query.Get("q"); rawQ != "" {
		parsed, fqErr := filterquery.Parse(rawQ, schemas.Agents.HasKey)
		if fqErr != nil {
			writeInvalidFilterQuery(w, fqErr)
			return store.AgentFilter{}, store.AgentQueryScopeNone, false
		}
		if vErr := schemas.Agents.Validate(parsed); vErr != nil {
			writeInvalidFilterQuery(w, vErr)
			return store.AgentFilter{}, store.AgentQueryScopeNone, false
		}
		translated := store.TranslateAgentQuery(parsed, s.buildAgentQueryResolver(ctx, identity, projectInScope))
		filter.Query = translated.Terms
		queryScope = translated.Scope
	}
	return filter, queryScope, true
}

func (s *Server) buildAgentQueryResolver(ctx context.Context, identity Identity, projectInScope func(projectID string) bool) store.AgentQueryResolver {
	return store.AgentQueryResolver{
		ResolveProject: func(raw string) (string, bool) {
			if projectInScope == nil {
				return "", false
			}
			lower := strings.ToLower(raw)
			if gouuid.Validate(lower) == nil {
				if projectInScope(lower) {
					return lower, true
				}
				return "", false
			}
			project, err := s.store.GetProjectBySlugCaseInsensitive(ctx, lower)
			if err != nil || project == nil || !projectInScope(project.ID) {
				return "", false
			}
			return project.ID, true
		},
		ResolveBroker: func(raw string) ([]string, bool) {
			if broker, err := s.store.GetRuntimeBroker(ctx, raw); err == nil && broker != nil {
				return []string{broker.ID}, true
			}
			var ids []string
			cursor := ""
			for {
				res, err := s.store.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{Name: raw}, store.ListOptions{Limit: 200, Cursor: cursor})
				if err != nil || res == nil || len(res.Items) == 0 {
					break
				}
				for _, b := range res.Items {
					ids = append(ids, b.ID)
				}
				if res.NextCursor == "" {
					break
				}
				cursor = res.NextCursor
			}
			if len(ids) > 0 {
				sort.Strings(ids)
				return ids, true
			}
			return nil, false
		},
		ResolveOwner: func(raw string) (string, bool) {
			if strings.EqualFold(raw, "me") {
				if identity != nil && gouuid.Validate(identity.ID()) == nil {
					return identity.ID(), true
				}
				return "", false
			}
			if gouuid.Validate(raw) == nil {
				return raw, true
			}
			if strings.Contains(raw, "@") {
				if user, err := s.resolveUserByEmail(ctx, raw); err == nil && user != nil && gouuid.Validate(user.ID) == nil {
					return user.ID, true
				}
			}
			return "", false
		},
	}
}

func writeInvalidFilterQuery(w http.ResponseWriter, fqErr *filterquery.Error) {
	writeError(w, http.StatusBadRequest, ErrCodeInvalidFilterQuery, fqErr.Message, map[string]interface{}{
		"offset": fqErr.Offset,
		"length": fqErr.Length,
	})
}

// addAgentCreateIfAnyProjectAllows adds "create" to the agents list's
// scope-level capabilities when the caller may create an agent in at least one
// project they can reach.
//
// Agent creation is inherently project-scoped: `POST /api/v1/agents` decides
// against the target project via authorizeAgentCreate, and `agent.create` lives
// in project-scoped roles rather than in hub-member or hub-admin. A hub-scope
// capability check therefore answers "no" for every principal except a
// super-admin (who passes via the Decide step-1 bypass), which hid the
// "New Agent" button from the page whose subject is agents.
//
// This reports what the enforcement point would decide, on behalf of a page
// that has no project in hand. It grants nothing: creation is still authorized
// per project at the API, so a caller who gets "create" here and then targets a
// project they may not create in is still refused.
//
// Skipped entirely when the caller already has create, which is both the
// super-admin case and any future role that carries it at hub scope.
//
// Uses a batch approach (3 queries total, independent of project count) that
// also correctly handles group-derived permissions:
//  1. Resolve the user's effective groups.
//  2. Fetch all role bindings for the user and their groups in one query.
//  3. Batch-load the corresponding role definitions and check for agent.create.
func (s *Server) addAgentCreateIfAnyProjectAllows(
	ctx context.Context,
	identity Identity,
	caps *Capabilities,
) {
	if caps == nil {
		return
	}
	for _, a := range caps.Actions {
		if a == string(ActionCreate) {
			return
		}
	}

	// An agent delegated credential gets no create hint
	// (.design/agent-delegation.md §11.7).
	if isDelegatedAgentIdentity(identity) {
		return
	}
	// Only human callers. Agents create agents through the delegation path,
	// which has its own ceiling checks, and this page is not their surface.
	user, isUser := identity.(UserIdentity)
	if !isUser {
		return
	}

	// Resolve the user's direct and group-derived principals.
	principals := []store.PrincipalRef{{Type: store.RoleBindingPrincipalUser, ID: user.ID()}}
	groups, err := s.store.GetEffectiveGroups(ctx, user.ID())
	if err != nil {
		// GetEffectiveGroups may return ErrNotFound for users with no groups.
		// Only warn on unexpected errors.
		logAuthzCheckFault(ctx, nil, "agent_create_capability_groups",
			"listAgents: could not resolve groups for agent-create capability", err)
		// Fall through with just the direct user principal.
	}
	for _, g := range groups {
		principals = append(principals, store.PrincipalRef{Type: store.RoleBindingPrincipalGroup, ID: g})
	}

	// Fetch all role bindings for these principals in a single query.
	bindings, err := s.store.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		// Advisory only — the button stays hidden and the per-project create
		// path still works. Not worth failing the list response.
		logAuthzCheckFault(ctx, nil, "agent_create_capability_bindings",
			"listAgents: could not resolve role bindings for agent-create capability", err)
		return
	}

	// Filter to active project-scoped bindings and collect unique role definition IDs.
	now := time.Now()
	roleDefIDsMap := make(map[string]struct{})
	hasActiveProjectBinding := false
	for _, rb := range bindings {
		if rb.ScopeType != store.RoleScopeProject || rb.ScopeID == "" {
			continue
		}
		if !isBindingActive(rb, now) {
			continue
		}
		hasActiveProjectBinding = true
		roleDefIDsMap[rb.RoleDefinitionID] = struct{}{}
	}

	if !hasActiveProjectBinding {
		return
	}

	// Batch-load the role definitions.
	roleDefIDs := make([]string, 0, len(roleDefIDsMap))
	for id := range roleDefIDsMap {
		roleDefIDs = append(roleDefIDs, id)
	}
	roleDefs, err := s.store.GetRoleDefinitionsByIDs(ctx, roleDefIDs)
	if err != nil {
		logAuthzCheckFault(ctx, nil, "agent_create_capability_roles",
			"listAgents: could not resolve role definitions for agent-create capability", err)
		return
	}

	// Check if any of the active roles grant the "agent.create" permission.
	targetPermission, err := resolveResourcePermission("agent", ActionCreate)
	if err != nil {
		slog.WarnContext(ctx, "listAgents: agent-create permission is not resolvable", "error", err)
		return
	}
	for _, rd := range roleDefs {
		if rd == nil {
			continue
		}
		for _, perm := range rd.Permissions {
			if perm == targetPermission {
				caps.Actions = append(caps.Actions, string(ActionCreate))
				return
			}
		}
	}
}

func (s *Server) createAgent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Pre-body authorization for callers whose target project is fixed by their
	// credential or whose identity kind can never create agents (ptone/scion#9658).
	// Unauthenticated callers, unknown/broker identities, and unauthorized agent
	// identities are rejected before reading any bytes from r.Body.
	var preAuthProjectID string
	if preProjectID, authorizeNow := preBodyAgentCreateProject(GetIdentityFromContext(ctx)); authorizeNow {
		if !s.authorizeAgentCreate(w, r, preProjectID) {
			return
		}
		preAuthProjectID = preProjectID
	}

	resolveProjectID := func(raw string) (string, bool) {
		if gouuid.Validate(raw) == nil {
			return raw, true
		}
		project, err := s.store.GetProjectBySlug(ctx, raw)
		if err != nil {
			if err == store.ErrNotFound {
				NotFound(w, "Project")
				return "", false
			}
			writeErrorFromErr(w, err, "")
			return "", false
		}
		return project.ID, true
	}

	// Stream-scan the bounded request body to extract and authorize projectId
	// before decoding the full CreateAgentRequest object graph. Duplicate
	// top-level projectId keys are rejected by the scanner, so this callback
	// executes at most once per request.
	var authorizedRawProjectID string
	var authorizedProjectID string
	var req CreateAgentRequest
	if !readBoundedCreateAgentRequest(w, r, &req, func(rawProjectID string) error {
		resolvedID, ok := resolveProjectID(rawProjectID)
		if !ok {
			return errCreateAgentScanAborted
		}
		if resolvedID != preAuthProjectID {
			if !s.authorizeAgentCreate(w, r, resolvedID) {
				return errCreateAgentScanAborted
			}
		}
		authorizedRawProjectID = rawProjectID
		authorizedProjectID = resolvedID
		return nil
	}) {
		return
	}

	if req.ProjectID == "" {
		ValidationError(w, "projectId is required", nil)
		return
	}

	// Defense in depth: verify the decoded projectId matches the scanned one.
	if req.ProjectID != authorizedRawProjectID || authorizedProjectID == "" {
		resolvedID, ok := resolveProjectID(req.ProjectID)
		if !ok {
			return
		}
		if resolvedID != authorizedProjectID && resolvedID != preAuthProjectID {
			if !s.authorizeAgentCreate(w, r, resolvedID) {
				return
			}
		}
		req.ProjectID = resolvedID
	} else {
		req.ProjectID = authorizedProjectID
	}

	// Validate required fields
	if req.Name == "" {
		ValidationError(w, "name is required", nil)
		return
	}

	if req.CleanupMode != "" && req.CleanupMode != "strict" && req.CleanupMode != "force" {
		ValidationError(w, "cleanupMode must be 'strict' or 'force'", nil)
		return
	}

	// Validate GCP identity assignment structure (field-level; SA resolution happens in createAgentInProject)
	if req.GCPIdentity != nil {
		switch req.GCPIdentity.MetadataMode {
		case store.GCPMetadataModeBlock, store.GCPMetadataModePassthrough:
			if req.GCPIdentity.ServiceAccountID != "" {
				ValidationError(w, "service_account_id must be empty when metadata_mode is '"+req.GCPIdentity.MetadataMode+"'", nil)
				return
			}
		case store.GCPMetadataModeAssign:
			if req.GCPIdentity.ServiceAccountID == "" {
				ValidationError(w, "service_account_id is required when metadata_mode is 'assign'", nil)
				return
			}
		default:
			ValidationError(w, "metadata_mode must be 'block', 'passthrough', or 'assign'", nil)
			return
		}
	}

	if req.AgentRole != "" && !ValidAgentRole(AgentRole(req.AgentRole)) {
		ValidationError(w, fmt.Sprintf("invalid agentRole %q: must be one of none, readonly, baseline, full", req.AgentRole), nil)
		return
	}

	if err := labels.Validate(req.Labels); err != nil {
		ValidationError(w, "Invalid labels: "+err.Error(), nil)
		return
	}

	// Attribution only (CreatedBy, creator name, ancestry, --notify subscriber).
	// Authorization is done above; nothing below this point is a gate.
	attr, err := s.resolveAgentCreateAttribution(ctx)
	if err != nil {
		writeAgentCreateAttributionError(ctx, w, err)
		return
	}

	s.createAgentInProject(w, r, req, req.ProjectID, attr.CreatedBy, attr.CreatorName, attr.Ancestry, attr.NotifySubscriberType, attr.NotifySubscriberID)
}

// agentCreateAttribution is the creator attribution of an agent create:
// CreatedBy (and OwnerID), the creator's display name, the new agent's
// ancestry and the --notify subscriber.
type agentCreateAttribution struct {
	CreatedBy            string
	CreatorName          string
	Ancestry             []string
	NotifySubscriberType string
	NotifySubscriberID   string
}

// errAgentCreatorUnreadable marks an agent create refused because the
// calling agent's row could not be read. When the row is missing the error
// also wraps store.ErrNotFound.
var errAgentCreatorUnreadable = errors.New("the creating agent could not be read")

// resolveAgentCreateAttribution returns the creator attribution for an
// agent create by the request's principal. Both create routes use it.
//
// For an agent caller the new agent's ancestry is the caller's ancestry
// plus the caller. If the caller's row cannot be read the create fails:
// it used to go ahead with an empty ancestry, which left a sub-agent with
// no lineage (and, with it, no provenance root).
func (s *Server) resolveAgentCreateAttribution(ctx context.Context) (agentCreateAttribution, error) {
	var attr agentCreateAttribution
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		attr.CreatedBy = agentIdent.ID()
		creatorAgent, err := s.store.GetAgent(ctx, agentIdent.ID())
		if err != nil {
			return agentCreateAttribution{}, fmt.Errorf("%w: %s: %w", errAgentCreatorUnreadable, agentIdent.ID(), err)
		}
		attr.CreatorName = creatorAgent.Name
		attr.NotifySubscriberType = store.SubscriberTypeAgent
		attr.NotifySubscriberID = creatorAgent.Slug
		// Build ancestry: creator's ancestry + creator's ID
		attr.Ancestry = append(attr.Ancestry, creatorAgent.Ancestry...)
		attr.Ancestry = append(attr.Ancestry, creatorAgent.ID)
	} else if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
		attr.CreatedBy = userIdent.ID()
		attr.CreatorName = userIdent.Email()
		attr.NotifySubscriberType = store.SubscriberTypeUser
		attr.NotifySubscriberID = userIdent.ID()
		// User-created agents: ancestry is [userID]
		attr.Ancestry = []string{userIdent.ID()}
	}
	return attr, nil
}

// writeAgentCreateAttributionError answers an agent create whose creator
// attribution failed: 409 when the calling agent no longer exists, 500
// otherwise.
func writeAgentCreateAttributionError(ctx context.Context, w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			"cannot create the agent: the agent creating it no longer exists", nil)
		return
	}
	slog.ErrorContext(ctx, "agent create: creator attribution failed", "error", err)
	InternalError(w)
}

// validateGCPIdentityRequest performs the field-level validation of a requested
// GCP identity assignment: the mode must be one of the three known modes, and
// the service account ID must be present exactly for "assign". It writes a
// ValidationError and returns false when the request is malformed.
//
// It lives here, on the path both create routes funnel through, rather than in
// each route. It used to be in createAgent only, so POST
// /api/v1/projects/{id}/agents — the route the CLI actually uses — accepted an
// unrecognised metadata_mode outright and accepted a service_account_id
// alongside "block" (#591, design §3.3). Duplicating the block per route would
// reproduce the drift that caused that; one chokepoint cannot drift, and a
// future third caller of createAgentInProject is covered by construction.
//
// It rejects rather than normalises. An unknown mode is a malformed request and
// saying so is the signal; coercing it to "block" would hide exactly the
// cross-layer disagreement documented in design §8.4. (The broker and sidecar
// correctly fall back to "block" — they only know the value is unusable,
// whereas here we know the caller's intent is malformed.)
func validateGCPIdentityRequest(w http.ResponseWriter, cfg *GCPIdentityAssignment) bool {
	if cfg == nil {
		return true
	}
	switch cfg.MetadataMode {
	case store.GCPMetadataModeBlock, store.GCPMetadataModePassthrough:
		if cfg.ServiceAccountID != "" {
			ValidationError(w, "service_account_id must be empty when metadata_mode is '"+cfg.MetadataMode+"'", nil)
			return false
		}
	case store.GCPMetadataModeAssign:
		if cfg.ServiceAccountID == "" {
			ValidationError(w, "service_account_id is required when metadata_mode is 'assign'", nil)
			return false
		}
	default:
		// Covers the empty mode, i.e. `"gcp_identity": {}`, which previously
		// fell through the config-building switch below and silently dropped
		// the project's configured default mode.
		ValidationError(w, "metadata_mode must be 'block', 'passthrough', or 'assign'", nil)
		return false
	}
	return true
}

// checkAndReserveQuota performs a single named quota check-and-reserve via
// s.quotaService, translating the result into an HTTP response. It reports
// whether the caller may proceed (true) or has already written an error
// response and must return (false).
//
// Factored out because createAgentInProject chains two independent limits
// (the per-broker agent ceiling, then the per-project agent cap) and both
// need identical ErrQuotaExceeded / ErrQuotaLockContention / other-error
// mapping — inlining it twice would let the two drift apart silently.
func (s *Server) checkAndReserveQuota(ctx context.Context, w http.ResponseWriter, limitName, subjectID, scopeType, scopeID, resourceID string) bool {
	ok, _ := s.reserveQuotaHTTP(ctx, w, limitName, subjectID, scopeType, scopeID, resourceID)
	return ok
}

// quotaExceededMessage is the error message for a request refused because
// limitName is at its cap. Every path that refuses a request over a quota
// uses it, so callers see the same text regardless of the path.
func quotaExceededMessage(limitName string) string {
	return "quota exceeded: " + limitName
}

// quotaRefusal returns the message and details of a request refused at a
// quota. The limit is the one the error names (a *QuotaExceededError), else
// limitName. A project agent limit names the project, its count and limit,
// and how to free a slot (ptone/scion#6033); a broker agent limit names the
// broker, its active agent count (starting, running, stopping, or
// stop-queued) and limit, and how to free a slot (ptone/scion#8682,
// ptone/scion#8696); every other limit keeps quotaExceededMessage and
// quotaExceededDetails.
func quotaRefusal(limitName string, err error) (string, map[string]interface{}) {
	var exceeded *QuotaExceededError
	if !errors.As(err, &exceeded) {
		return quotaExceededMessage(limitName), quotaExceededDetails(err)
	}
	if exceeded.Limit == store.LimitMaxAgentsPerProject && exceeded.ScopeType == store.QuotaScopeProject {
		return fmt.Sprintf("%s (project %s: %d of %d agents in use); stop or delete an agent in this project to free a slot",
				quotaExceededMessage(exceeded.Limit), exceeded.ScopeID, exceeded.Count, exceeded.Max),
			map[string]interface{}{"projectId": exceeded.ScopeID, "count": exceeded.Count, "limit": exceeded.Max}
	}
	if exceeded.Limit == store.LimitMaxNeverSuspendAgentsPerProject && exceeded.ScopeType == store.QuotaScopeProject {
		return fmt.Sprintf("%s (project %s: %d of %d never-suspend agents in use); clear suspendPolicy or delete a never-suspend agent in this project to free a slot",
				quotaExceededMessage(exceeded.Limit), exceeded.ScopeID, exceeded.Count, exceeded.Max),
			map[string]interface{}{"projectId": exceeded.ScopeID, "count": exceeded.Count, "limit": exceeded.Max}
	}
	if exceeded.Limit == store.LimitMaxAgentsPerBroker && exceeded.ScopeType == store.QuotaScopeBroker {
		if exceeded.Max > 0 {
			details := map[string]interface{}{"count": exceeded.Count, "limit": exceeded.Max}
			if exceeded.ScopeID != "" {
				details["runtimeBrokerId"] = exceeded.ScopeID
				return fmt.Sprintf("%s (broker %s: %d of %d active agents (starting, running, stopping, or stop-queued)); stop, suspend, or delete an active agent on this broker to free a slot",
						quotaExceededMessage(exceeded.Limit), exceeded.ScopeID, exceeded.Count, exceeded.Max),
					details
			}
			return fmt.Sprintf("%s (%d of %d active agents (starting, running, stopping, or stop-queued)); stop, suspend, or delete an active agent on this broker to free a slot",
					quotaExceededMessage(exceeded.Limit), exceeded.Count, exceeded.Max),
				details
		}
		return quotaExceededMessage(exceeded.Limit), quotaExceededDetails(err)
	}
	if exceeded.Limit != "" {
		limitName = exceeded.Limit
	}
	return quotaExceededMessage(limitName), quotaExceededDetails(err)
}

// reserveQuotaHTTP is checkAndReserveQuota that also reports whether this
// call created a new reservation (see QuotaService.Reserve). created is
// only meaningful when ok is true.
func (s *Server) reserveQuotaHTTP(ctx context.Context, w http.ResponseWriter, limitName, subjectID, scopeType, scopeID, resourceID string) (ok, created bool) {
	if s.quotaService == nil {
		return true, false
	}
	created, err := s.quotaService.Reserve(ctx, limitName, subjectID, scopeType, scopeID, resourceID)
	if err == nil {
		return true, created
	}
	writeQuotaReserveError(w, limitName, err)
	return false, false
}

// writeQuotaReserveError writes the response for a failed quota reservation
// of limitName: 409 broker_reservation_scope_conflict when the resource
// holds an active reservation on another Runtime Broker, 429 at the limit
// (an exhausted shared budget included: *brokerbudget.ExceededError unwraps
// to store.ErrQuotaExceeded) or on lock contention, the classified status
// and fixed text of a shared-budget refusal (*agentBudgetError: 400
// validation_error, 409 conflict, 503 broker_draining or 503
// broker_budget_unavailable; never the ledger's own error text, which is
// logged at the refusal), 500 otherwise.
func writeQuotaReserveError(w http.ResponseWriter, limitName string, err error) {
	var conflict *ReservationScopeConflictError
	var budgetErr *agentBudgetError
	switch {
	case errors.As(err, &conflict):
		writeError(w, http.StatusConflict, ErrCodeBrokerReservationScopeConflict,
			fmt.Sprintf("agent %s already holds capacity on Runtime Broker %s; it cannot be admitted on %s",
				conflict.ResourceID, conflict.HeldScopeID, conflict.RequestedScopeID), nil)
	case errors.As(err, &budgetErr):
		writeError(w, budgetErr.Status, budgetErr.Code, budgetErr.Message, nil)
	case errors.Is(err, store.ErrQuotaExceeded):
		message, details := quotaRefusal(limitName, err)
		writeError(w, http.StatusTooManyRequests, ErrCodeQuotaExceeded, message, details)
	case errors.Is(err, ErrQuotaLockContention):
		writeError(w, http.StatusTooManyRequests, ErrCodeQuotaExceeded,
			"quota check temporarily unavailable, please retry", nil)
	default:
		writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, "quota check failed", nil)
	}
}

// releaseAgentQuotas releases resourceID's create-time quota reservations:
// the per-broker agent ceiling (#1303), when a runtime broker was assigned,
// and the per-project agent limit. Both are released explicitly rather than
// relying on Release being resourceID-scoped and clearing every reservation
// tied to resourceID regardless of limitName — that behavior is an
// implementation detail of the store today, not a contract. Release is a
// no-op for a limit that was never reserved, so this is safe to call even
// when only one of the two reservations was ever made (ptone/scion#1986).
//
// The release runs on a context detached from ctx's cancellation, under its
// own quotaReleaseTimeout (ptone/scion#2087). Every caller is a cleanup or
// rollback step: on a create-failure path ctx is often the request's context,
// which is already canceled by the time the failure is handled (the client
// disconnected, or a dispatch hit its control-channel timeout). Releasing on
// that ctx would fail with "context canceled" and strand the reservation —
// and when store.DeleteAgent already succeeded there is no agent row left
// for the normal delete path to reclaim it from.
func (s *Server) releaseAgentQuotas(ctx context.Context, resourceID, runtimeBrokerID string) {
	if s.quotaService == nil {
		return
	}
	ctx, cancel := detachedCleanupContext(ctx, quotaReleaseTimeout)
	defer cancel()
	if runtimeBrokerID != "" {
		releaseBrokerQuotaByID(ctx, s, resourceID, runtimeBrokerID)
	}
	s.quotaService.Release(ctx, store.LimitMaxAgentsPerProject, resourceID)
}

// releaseAgentQuotasIf conditionally releases agent's per-broker (when
// runtimeBrokerID is non-empty) and per-project quota reservations inside
// ReleaseReservationIfAgent's store transaction under cond. Each release
// detaches from ctx cancellation and is idempotent on retry (ptone/scion#4121).
func (s *Server) releaseAgentQuotasIf(ctx context.Context, agent *store.Agent, runtimeBrokerID string, cond store.AgentReleaseCond) {
	if s.quotaService == nil || agent == nil {
		return
	}
	target := agent
	if runtimeBrokerID != agent.RuntimeBrokerID {
		cp := *agent
		cp.RuntimeBrokerID = runtimeBrokerID
		target = &cp
	}
	if runtimeBrokerID != "" {
		_, _ = s.releaseBrokerQuotaIf(ctx, target, cond)
	}
	_, _ = s.releaseProjectQuotaIf(ctx, target, cond)
}

// errCreateRowAbsentAfterError is returned by deleteFailedCreateRow when an
// earlier attempt failed with a non-held error (whose commit may have landed)
// and a subsequent retry found the row gone (n == 0). The caller must not
// treat that as a concurrent delete without checking the row atomically in
// ReleaseReservationIfAgent(OnlyIfAgentAbsent: true) (ptone/scion#4121).
var errCreateRowAbsentAfterError = errors.New("agent row absent after prior rollback delete error")

// compensationAuditLanded reports whether this rollback's own
// agent_create_dispatch_failed audit record with opID is present in the store,
// proving compensateAgentCreate's transaction committed even though it
// reported an error (ptone/scion#4121). Fails closed (false) on any store
// error or empty opID.
func (s *Server) compensationAuditLanded(ctx context.Context, agentID, opID string) bool {
	if agentID == "" || opID == "" {
		return false
	}
	rctx, cancel := detachedCleanupContext(ctx, createCleanupStoreTimeout)
	defer cancel()
	recs, _, err := s.store.ListMutationAudits(rctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentCreateDispatchFailed,
		TargetType:   "agent",
		TargetID:     agentID,
		Limit:        10,
	})
	if err != nil {
		s.agentLifecycleLog.Warn("Create-failure cleanup: reading compensation audit failed",
			"agent_id", agentID, "op_id", opID, "error", err)
		return false
	}
	for _, rec := range recs {
		var summary struct {
			OpID string `json:"op_id"`
		}
		if json.Unmarshal([]byte(rec.AfterSummary), &summary) == nil && summary.OpID == opID {
			return true
		}
	}
	return false
}

// Budgets for best-effort cleanup that must outlive the request that
// triggered it (ptone/scion#2087). Each step gets its own budget on a fresh
// detached context, so a slow runtime delete cannot starve the store delete
// or the quota release that follow it.
const (
	// quotaReleaseTimeout bounds releaseAgentQuotas (two store writes).
	quotaReleaseTimeout = 5 * time.Second

	// createCleanupStoreTimeout bounds each store step of a failed
	// create's cleanup (the conditional row delete included).
	createCleanupStoreTimeout = 5 * time.Second

	// createCleanupRuntimeTimeout bounds the runtime-side delete of a failed
	// create (DispatchAgentDelete / managedAgentDelete). It is deliberately
	// longer than dispatchDeleteTimeout (15s): a cross-node delete is routed
	// to a deferred dispatch whose rolling wait is dispatchDeleteTimeout, and
	// this budget must leave that wait intact rather than cut it short.
	createCleanupRuntimeTimeout = 30 * time.Second
)

// detachedCleanupContext returns a context that keeps ctx's values but not
// its cancellation or deadline, bounded instead by timeout. It is for cleanup
// that must run to completion even when the request that triggered it has
// been canceled.
func detachedCleanupContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// createRollback describes a committed create to roll back with
// cleanupFailedCreate.
type createRollback struct {
	Agent           *store.Agent
	RuntimeBrokerID string
	// CreateAuditID is the ID of the create's audit record; empty when
	// unknown.
	CreateAuditID string
	// Stage is the create stage that failed (one of the createStage*
	// values); it is recorded in the compensation audit record.
	Stage string
	// Cause is the failure that triggered the rollback.
	Cause error
	// RevokeCredentials controls the pre-teardown best-effort revoke (step 1 of
	// cleanupFailedCreate). It must be false when the failure surfaced as an
	// error from a dispatcher call that minted the credential: those calls
	// (DispatchAgentCreateWithGather and friends) revoke on their own error
	// return. It is true for a failure the dispatcher reported as success
	// (missing env vars), where no such revoke fired — covering both the window
	// before runtime teardown and rollbacks that end up keeping the row
	// (refused or delete-held). When the row is removed in step 3 (or its
	// fallback), agentHardDeleteWork always revokes any remaining active
	// credentials in the row-delete transaction (a no-op when none is active).
	RevokeCredentials bool
	// DeleteRuntime deletes the agent's runtime-side resources; nil when
	// the create has none.
	DeleteRuntime func(context.Context) error
	// DeleteWon, when non-nil, receives the outcome of the conditional row
	// removal (ptone/scion#3557, ptone/scion#3958). The removal is always
	// conditional: a delete that holds the row when the compensation runs
	// keeps it, and the cleanup leaves the row, its edge and its quotas to
	// that delete; *DeleteWon is then set. The other steps (revoke,
	// DeleteRuntime) have run by then. When the fallback's conditional row
	// deletes give up because the row kept changing
	// (store.ErrVersionConflict), the row, its phase, its edge and its
	// quotas are likewise left alone, but the compensation failure is
	// reported (correlation ID) and *DeleteWon stays false.
	DeleteWon *bool
}

// cleanupFailedCreate is the single best-effort cleanup for a create that
// failed after commitAgentCreate wrote its rows and its quota reservations
// were taken (ptone/scion#2087, ptone/scion#1986). In order it:
//
//  1. revokes the agent's credentials, when rb.RevokeCredentials is set;
//  2. deletes the agent's runtime-side resources via rb.DeleteRuntime, when
//     non-nil (DispatchAgentDelete for a broker agent, managedAgentDelete for
//     a managed one);
//  3. compensates the committed create (compensateAgentCreate): one
//     transaction that deletes the agent row unless a delete holds it
//     (createRowHeldCheck), revokes any remaining active credentials with
//     reason create_failed, deactivates its delegation edges and its
//     service-account assignments with cause create_compensation, runs the
//     hard-delete hooks and writes an agent_create_dispatch_failed audit
//     record naming rb.CreateAuditID and rb.Stage; and
//  4. releases its quota reservations, unless the row was left to a delete
//     that holds it or to a concurrent writer (the conditional row delete
//     gave up with store.ErrVersionConflict).
//
// Every step runs on a context detached from ctx with its own short budget,
// so a canceled request cannot skip any of them. The cleanup runs
// synchronously, before the caller writes its error response, so it may delay
// that response by up to ~45s in the worst case (5s revoke + 30s runtime
// delete + 5s compensation + 5s release), plus about 20s for the fallback
// below (up to three row-delete attempts with backoff, then marking the row
// failed).
// That can exceed a client's own timeout (the CLI's is 30s), in which case
// the client sees a timeout rather than the create error — a deliberate
// trade for not leaking the agent's row, runtime resources and reservations.
//
// Failures of steps 1, 2 and 4 are logged and otherwise ignored, with two
// exceptions: when the broker refuses step 2 because it holds a different
// run of the agent (ptone/scion#3080) and refuseDeleteRunMismatch refuses,
// or when the dispatcher refuses it because the agent's saved placement is
// inconsistent (placementRefusalOf), steps 3 and 4 are skipped, and the
// row is left in phase error with its quotas held
// (markCreateCleanupRefused). When the
// compensation transaction fails, the failure is logged at ERROR with a
// correlation ID and the compensation's op ID, and a fallback runs: a
// delete of the agent row without the audit record, in one transaction
// with active credential revocation, the deactivation of the agent's
// delegation edges and service-account assignments, and the hard-delete
// hooks (same cause and op ID; deleteFailedCreateRow). The correlation ID is
// returned so the caller can report it (writeCreateFailure). The return
// value is "" when the compensation committed.
func (s *Server) cleanupFailedCreate(ctx context.Context, rb createRollback) (compensationFailureCorrelationID string) {
	agent := rb.Agent
	if agent == nil {
		// Nothing identifies the records to roll back. Report it like a
		// failed compensation, so writeCreateFailure answers 500 with the
		// correlation ID.
		compensationFailureCorrelationID = compensationFailureID(ctx)
		logCompensationFailure(ctx, "", compensationFailureCorrelationID, "",
			fmt.Errorf("%w: no agent in create rollback (stage %q)", errAgentCreateWriteInvalid, rb.Stage))
		return compensationFailureCorrelationID
	}
	if rb.RevokeCredentials {
		// Detaches from ctx and applies its own timeout internally.
		revokeAgentCredentialsBestEffort(ctx, s.store, agent.ID, agentCredentialRevokeReasonCreateFailed)
	}
	// Each step's detached context is scoped to its own closure so its
	// deferred cancel fires when that step ends, not when the whole cleanup
	// does.
	if rb.DeleteRuntime != nil {
		func() {
			sctx, cancel := detachedCleanupContext(ctx, createCleanupStoreTimeout)
			defer cancel()
			if _, err := s.recordRunIntent(sctx, agent, store.RunIntentStopped); err != nil {
				s.agentLifecycleLog.Warn("Create-failure cleanup: run intent write failed", "agent_id", agent.ID, "error", err)
			}
		}()
		var refused *DeleteRunMismatchError
		var deleteErr error
		func() {
			rctx, cancel := detachedCleanupContext(ctx, createCleanupRuntimeTimeout)
			defer cancel()
			if err := rb.DeleteRuntime(rctx); err != nil {
				s.agentLifecycleLog.Warn("Create-failure cleanup: runtime delete failed", "agent_id", agent.ID, "error", err)
				errors.As(err, &refused)
				deleteErr = err
			}
		}()
		// The agent's saved placement is inconsistent, so the dispatcher
		// refused the delete before sending anything: as for a run
		// mismatch, removing the row could leave a workload running with
		// no row and release its capacity with no evidence of teardown.
		// The row is kept in phase error with the placement guidance and
		// its quotas stay held, as the delete engine keeps it
		// (rollbackPlacement).
		if refusal, ok := placementRefusalOf(deleteErr); ok {
			s.agentLifecycleLog.Warn("Create-failure cleanup: agent placement is inconsistent; nothing was dispatched, keeping the agent row",
				"agent_id", agent.ID, "code", refusal.Code, "stage", rb.Stage)
			runID := createCleanupTargetRun(deleteErr)
			if runID == "" {
				runID = agent.RunID
			}
			s.markCreateCleanupRefused(lifecycleCreateFailed(ctx, rb.Stage), agent.ID, runID, createCleanupRefusedPrefix+refusal.Message)
			return ""
		}
		// The broker holds a different run of the agent than the row
		// records and deleted nothing (ptone/scion#3080): removing the row
		// would leave that run with no row. The row is kept in phase error
		// and its quotas stay held (ptone's ruling on ptone/scion#2550 P5
		// Q1); deleting the agent later goes through the delete engine.
		// The cleanup is best-effort, and whether that overrides the
		// refusal is decided in one place, refuseDeleteRunMismatch.
		if refused != nil && refuseDeleteRunMismatch(false, true) {
			s.agentLifecycleLog.Warn("Create-failure cleanup: broker holds a different run than the hub recorded; keeping the agent row",
				"agent_id", agent.ID, "hub_run_id", refused.RequestedRunID, "broker_run_id", refused.CurrentRunID, "stage", rb.Stage)
			s.markCreateCleanupRefused(lifecycleCreateFailed(ctx, rb.Stage), agent.ID, refused.RequestedRunID, createCleanupRefusedMessage(refused))
			return ""
		}
	}
	// deleteWon: a delete holds the row, or removed it; the row, its edge
	// and its quotas are left to that delete.
	deleteWon := false
	// leftContended: the row was left to a concurrent writer after the
	// fallback's conditional deletes gave up (ErrVersionConflict).
	leftContended := false
	// markedError: fallback row delete failed and the kept row was marked
	// PhaseError; release quotas only if the row remains idle on its run.
	markedError := false
	func() {
		sctx, cancel := detachedCleanupContext(ctx, createCleanupStoreTimeout)
		defer cancel()
		opID := api.NewUUID()
		err := s.compensateAgentCreate(sctx, createCompensation{
			Agent:           agent,
			OriginalAuditID: rb.CreateAuditID,
			OpID:            opID,
			Stage:           rb.Stage,
			Cause:           rb.Cause,
		})
		if err == nil {
			return
		}
		if errors.Is(err, errCreateRowDeleteHeld) {
			s.agentLifecycleLog.Info("Create-failure cleanup: a delete holds the agent row; leaving it to the delete",
				"agent_id", agent.ID, "stage", rb.Stage)
			deleteWon = true
			return
		}
		compensationFailureCorrelationID = compensationFailureID(ctx)
		logCompensationFailure(ctx, agent.ID, compensationFailureCorrelationID, opID, err)
		// Fallback: remove the row so a failed compensation does not also
		// leave the agent in place. The row delete commits only together
		// with the deactivation of the agent's edges and service-account
		// assignments under the same cause and op ID, without the audit
		// record (this succeeds when the compensation failed on the audit
		// insert). When it fails, the row keeps its active edge and
		// assignment, so it stays held to its recorded ceiling.
		// The row delete is retried a few times; if it still fails, the row
		// is left visibly failed rather than in phase created with no
		// message.
		derr := s.deleteFailedCreateRow(lifecycleCreateRollback(ctx, rb.Stage), agent, opID)
		if errors.Is(derr, errCreateRowDeleteHeld) {
			// Distinguish our own compensation transaction having committed
			// before reporting an error from a concurrent delete owning the
			// row (ptone/scion#4121): when our opID's audit record landed,
			// the row was removed by this rollback, so release quotas
			// conditionally (OnlyIfAgentAbsent) below.
			if s.compensationAuditLanded(ctx, agent.ID, opID) {
				s.agentLifecycleLog.Info("Create-failure cleanup: compensation audit landed despite error; releasing quotas if row is absent",
					"agent_id", agent.ID, "op_id", opID, "stage", rb.Stage)
				return
			}
			// A delete claimed the row since: it owns the row and its
			// edge. The failed compensation's correlation ID is logged
			// above (logCompensationFailure) and returned, but a caller
			// that answers 409 for a delete that won does not put it in
			// the response.
			deleteWon = true
			return
		}
		if errors.Is(derr, errCreateRowAbsentAfterError) {
			// A prior fallback delete attempt reported an error and a later
			// retry saw the row gone: proceed to conditional quota release
			// (OnlyIfAgentAbsent), which releases only if no row exists.
			return
		}
		if errors.Is(derr, store.ErrVersionConflict) {
			// The row kept changing under the conditional deletes (the
			// fallback's retries included) until FinalizeAgentDeletion
			// gave up: something else, most likely a delete, is writing it.
			// Leave the row, its phase, its edge and its quotas to that
			// writer; the correlation ID is still reported
			// (ptone/scion#3557).
			leftContended = true
			return
		}
		if derr != nil {
			s.agentLifecycleLog.Warn("Create-failure cleanup: agent row delete failed", "agent_id", agent.ID, "error", derr)
			mctx, mcancel := detachedCleanupContext(lifecycleCreateFailed(ctx, rb.Stage), createCleanupStoreTimeout)
			defer mcancel()
			if err := s.store.UpdateAgentStatus(mctx, agent.ID, store.AgentStatusUpdate{
				Phase:   string(state.PhaseError),
				Message: createRowRemoveFailedMessage,
			}); err != nil {
				s.agentLifecycleLog.Warn("Create-failure cleanup: marking the row failed also failed", "agent_id", agent.ID, "error", err)
			} else {
				markedError = true
				s.expireHeldMessagesForAgent(mctx, agent.ID, holdFailReasonAgentStopped)
			}
			return
		}
	}()
	if rb.DeleteWon != nil {
		*rb.DeleteWon = deleteWon
	}
	if leftContended || deleteWon {
		// The delete releases the quotas when it finishes.
		return compensationFailureCorrelationID
	}
	// Conditional release inside the store transaction (ptone/scion#4121,
	// ptone/scion#2028): when the row was kept and marked PhaseError, release
	// only if it remains idle on its run with no start-kind claim; otherwise
	// release only if the row is absent (hard-deleted), failing closed if any
	// live or delete-held row still exists.
	if markedError {
		s.releaseAgentQuotasIf(ctx, agent, rb.RuntimeBrokerID, store.AgentReleaseCond{
			ExpectedRunID:    agent.RunID,
			NoStartKindClaim: true,
			NotCounted:       true,
		})
		return compensationFailureCorrelationID
	}
	s.releaseAgentQuotasIf(ctx, agent, rb.RuntimeBrokerID, store.AgentReleaseCond{
		OnlyIfAgentAbsent: true,
	})
	return compensationFailureCorrelationID
}

// markCreateCleanupRefused leaves a failed create's row, whose runtime
// delete was refused, in phase error with message: the broker holds
// another run (ptone/scion#3080, createCleanupRefusedMessage), or the
// agent's saved placement is inconsistent (createCleanupRefusedPrefix and
// the placement guidance).
//
// The write is guarded on the run the refused delete named
// (IfRunID: runID, ptone/scion#2550): when the row has moved on since (to
// the broker's run, or any newer one), it records a live run, which must
// not be marked failed, so nothing is written. Failures are logged.
func (s *Server) markCreateCleanupRefused(ctx context.Context, agentID, runID, message string) {
	mctx, cancel := detachedCleanupContext(ctx, createCleanupStoreTimeout)
	defer cancel()
	err := s.store.UpdateAgentStatus(mctx, agentID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseError),
		Message: message,
		IfRunID: runID,
	})
	switch {
	case errors.Is(err, store.ErrRunChanged):
		current := ""
		if a, gerr := s.store.GetAgent(mctx, agentID); gerr == nil {
			current = a.RunID
		}
		s.agentLifecycleLog.Warn("Create-failure cleanup: the agent moved to another run after the refused delete; not marking it failed",
			"agent_id", agentID, "hub_run_id", runID, "current_run_id", current)
	case err != nil:
		s.agentLifecycleLog.Warn("Create-failure cleanup: marking the kept row failed also failed", "agent_id", agentID, "error", err)
	default:
		s.expireHeldMessagesForAgent(mctx, agentID, holdFailReasonAgentStopped)
	}
}

// createCleanupRefusedPrefix starts every createCleanupRefusedMessage. It is
// the stable marker isCreateCleanupRefusedRow detects; change both together.
const createCleanupRefusedPrefix = "Create failed and its cleanup was refused: "

// createCleanupRefusedMessage is the kept row's message after a refused
// create-failure cleanup. It names force delete only when a force delete
// would remove the run the broker holds (reportedRunDeletable,
// ptone/scion#5016).
func createCleanupRefusedMessage(refused *DeleteRunMismatchError) string {
	msg := createCleanupRefusedPrefix + deleteRunMismatchMessage(refused) + ". Delete the agent to retry"
	if reportedRunDeletable(refused) {
		msg += "; force delete removes run " + refused.CurrentRunID + " that the broker holds, then the agent"
	}
	return msg + "."
}

// isCreateCleanupRefusedRow reports whether a is a row markCreateCleanupRefused
// left behind: phase error with a createCleanupRefusedMessage.
func isCreateCleanupRefusedRow(a *store.Agent) bool {
	return a != nil && a.Phase == string(state.PhaseError) &&
		strings.HasPrefix(a.Message, createCleanupRefusedPrefix)
}

// deleteFailedCreateRow removes a failed create's agent row, trying
// createCleanupDeleteAttempts times with a growing backoff, each attempt on
// its own detached context.
//
// The row is removed only if no delete holds it (createRowHeldCheck, checked
// in the delete's transaction; ptone/scion#3557, ptone/scion#3958); a row a
// delete holds, or one already gone or soft-deleted, returns
// errCreateRowDeleteHeld.
//
// Each attempt runs agentHardDeleteWork in the row delete's transaction:
// the agent's active credentials are revoked and its delegation edges and
// service-account assignments are deactivated with cause create_compensation
// under opID, and the hard-delete hooks run, so the row is removed only
// together with them. A failure there rolls the attempt back and keeps the row.
func (s *Server) deleteFailedCreateRow(ctx context.Context, agent *store.Agent, opID string) error {
	agentID := agent.ID
	actor := auditActorFromContext(ctx)
	var err error
	hadUncertainErr := false
	for attempt := 0; attempt < createCleanupDeleteAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * createCleanupDeleteBackoff)
		}
		func() {
			sctx, cancel := detachedCleanupContext(ctx, createCleanupStoreTimeout)
			defer cancel()
			now := time.Now()
			var n int
			n, err = s.withAgentSecretCleanupOnCompensation(sctx, agentID, func(txCtx context.Context) (int, error) {
				return s.store.FinalizeAgentDeletion(txCtx, agentID, createRowCompensable(), store.DeletionFinalizeHard, store.DeletionFields{},
					createRowHeldCheck(func(tx store.Store) error {
						_, _, werr := s.agentHardDeleteWork(txCtx, tx, agent, actor, store.Deactivation{
							Cause: store.EdgeDeactivationCreateCompensation,
							At:    &now,
							OpID:  opID,
						}, "compensation fallback")
						return werr
					}))
			})
			if err == nil && n == 0 {
				if hadUncertainErr {
					err = errCreateRowAbsentAfterError
				} else {
					err = errCreateRowDeleteHeld
				}
			}
		}()
		if errors.Is(err, errCreateRowDeleteHeld) || errors.Is(err, errCreateRowAbsentAfterError) {
			return err
		}
		if err == nil || errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if !errors.Is(err, store.ErrVersionConflict) {
			hadUncertainErr = true
		}
	}
	return err
}

// Create-failure cleanup: when the compensation fails, the fallback row
// delete is tried createCleanupDeleteAttempts times, backing off
// createCleanupDeleteBackoff more each time; a row that could not be removed
// is left in phase error with createRowRemoveFailedMessage.
const (
	createCleanupDeleteAttempts  = 3
	createCleanupDeleteBackoff   = 200 * time.Millisecond
	createRowRemoveFailedMessage = "Create failed and the agent record could not be removed; delete the agent to retry."
)

// errWorkspaceUploadURLs is the rollback cause recorded when the workspace
// bootstrap's signed upload URLs could not be generated. It is fixed text:
// the object-store detail is logged, never persisted in the audit record.
var errWorkspaceUploadURLs = errors.New("failed to generate workspace upload URLs")

// writeCreateFailure writes a create-failure response. When the create's
// compensation failed (correlationID != ""), it writes a 500 that carries the
// correlation ID, because the create's records may be left behind;
// otherwise it writes the failure's own response.
//
// The 500 takes precedence over every original response, including a 409
// delete_in_progress: when the rollback is incomplete, the caller needs the
// correlation ID to report the leftover records.
//
// When a delete holds the row, failCreate answers 409 delete_in_progress
// before this is reached (ptone/scion#4061): the delete owns the records,
// so there are none for the caller to report.
func writeCreateFailure(w http.ResponseWriter, correlationID string, writeOriginal func()) {
	if correlationID == "" {
		writeOriginal()
		return
	}
	writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
		"The agent could not be created, and rolling back its records did not complete; report the correlation ID to an administrator",
		map[string]interface{}{"correlation_id": correlationID})
}

// dispatchDeleteFailedCreate returns cleanupFailedCreate's deleteRuntime step
// for a broker-dispatched create: remove the agent's provisioned files and
// branch on the broker so orphaned local state doesn't trigger spurious
// sync-registration attempts.
//
// The delete names the run the agent's row records when the cleanup runs,
// and its previous runs (failedCreateDeleteTarget), not the caller's copy:
// a create handed to another node mints its own run there, so the copy can
// name a run that never reached the broker (ptone/scion#2550).
func dispatchDeleteFailedCreate(st store.Store, dispatcher AgentDispatcher, agent *store.Agent) func(context.Context) error {
	return func(ctx context.Context) error {
		target := failedCreateDeleteTarget(ctx, st, agent)
		err := dispatcher.DispatchAgentDelete(ctx, target, true, true, false, time.Time{})
		if _, ok := placementRefusalOf(err); ok {
			return &createCleanupDeleteError{runID: target.RunID, err: err}
		}
		return err
	}
}

// createCleanupDeleteError is a failed create's refused runtime delete,
// with the run it named, so the cleanup can guard its write of the kept
// row on that run (markCreateCleanupRefused). It wraps the refusal.
type createCleanupDeleteError struct {
	runID string
	err   error
}

func (e *createCleanupDeleteError) Error() string { return e.err.Error() }

func (e *createCleanupDeleteError) Unwrap() error { return e.err }

// createCleanupTargetRun is the run a failed create's refused runtime
// delete named (createCleanupDeleteError), or "" (no run guard) when err
// does not carry it.
func createCleanupTargetRun(err error) string {
	var ce *createCleanupDeleteError
	if errors.As(err, &ce) {
		return ce.runID
	}
	return ""
}

// failedCreateDeleteTarget returns the agent a failed create's cleanup
// deletes: a copy of agent with the run ID and previous runs its row records
// now. The row is the failed create's own, still in place (the compensation
// that removes it runs after the delete), so its run is the one the create
// left there: this node's minted run, the owning node's for a cross-node
// create, or the broker's after a settle. The delete sends that run and is
// itself run-scoped, so it never removes a newer run of the same name. When
// the row cannot be read (gone, or a store error), agent is used as is, as
// before.
func failedCreateDeleteTarget(ctx context.Context, st store.Store, agent *store.Agent) *store.Agent {
	if st == nil || agent.ID == "" {
		return agent
	}
	row, err := st.GetAgent(ctx, agent.ID)
	if err != nil {
		return agent
	}
	target := *agent
	target.RunID = row.RunID
	target.PreviousRunIDs = append([]string(nil), row.PreviousRunIDs...)
	return &target
}

// errInvalidDisplayName is returned by commitAgentCreate when slug
// fails api.ValidateDisplayName. It is deliberately distinct from
// store.ErrInvalidInput: the transaction that follows can also fail with
// store.ErrInvalidInput for unrelated reasons (e.g. a foreign-key violation
// if the project row disappears under a concurrent delete), and that error's
// text comes from the store layer, not from validating the display name --
// it must not be reported to the caller as if it were one.
var errInvalidDisplayName = errors.New("invalid display name")

// applyCreateEffectCeiling computes the source credential's frozen ceiling
// and provenance for an interactive agent create, and caps role to what the
// ceiling covers (childRoleWithinCeiling). roleExplicit is true when the
// request named a role. On a denial it writes the response (403 with
// details.denied_by="delegation_ceiling", or 503 for a lookup fault) and
// returns ok=false; nothing has been written to the store at that point.
func (s *Server) applyCreateEffectCeiling(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	role AgentRole,
	roleExplicit bool,
) (ceiling store.EffectCeiling, prov store.AuthorityProvenance, capped AgentRole, capWarning string, ok bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	resource := Resource{Type: "agent", ParentType: "project", ParentID: projectID}

	ceiling, prov, err := s.authzService.SourceEffectCeiling(ctx, identity)
	if err != nil {
		cause, structural := ceilingDenyCauseForError(err)
		if !structural {
			slog.ErrorContext(ctx, "agent create: effect ceiling lookup failed",
				"project_id", projectID, "error", err)
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
				"Unable to evaluate the credential's delegation ceiling; retry later", nil)
			return store.EffectCeiling{}, store.AuthorityProvenance{}, "", "", false
		}
		logAuthzDenial(r, identity, resource, ActionCreate,
			"effect ceiling denied: "+string(cause)+": "+err.Error())
		writeForbiddenDenial(w, ceilingSourceDenialMessage(cause), DeniedByDelegationCeiling)
		return store.EffectCeiling{}, store.AuthorityProvenance{}, "", "", false
	}

	// The role cap reads the hop's ceiling as every walk does
	// (uatHopEffectCeiling); the stored ceiling stays the token's verbatim.
	capped, cause, allowed := childRoleWithinCeiling(uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling), role, roleExplicit)
	if !allowed {
		if roleExplicit {
			msg, missing := roleCeilingDenialMessage(uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling), role, "agent role")
			msg = s.appendUATSecretReadGateOffHint(msg, missing)
			logAuthzDenial(r, identity, resource, ActionCreate,
				"effect ceiling denied: "+string(cause)+": "+msg)
			writeForbiddenDenialMissingSelectors(w, msg, DeniedByDelegationCeiling, missing)
			return store.EffectCeiling{}, store.AuthorityProvenance{}, "", "", false
		}
		msg := noUsableRoleMessage(uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling))
		logAuthzDenial(r, identity, resource, ActionCreate,
			"effect ceiling denied: "+string(cause)+": "+msg)
		writeForbiddenDenial(w, msg, DeniedByDelegationCeiling)
		return store.EffectCeiling{}, store.AuthorityProvenance{}, "", "", false
	}
	if !roleExplicit && capped != role && prov.SourceCredentialKind == store.SourceCredentialUAT {
		warn, missing := roleCapWarning(uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling), role, capped)
		capWarning = s.appendUATSecretReadGateOffHint(warn, missing)
	}
	return ceiling, prov, capped, capWarning, true
}

// ceilingSourceDenialMessage is the neutral response message for a source
// credential whose ceiling cannot be recorded.
func ceilingSourceDenialMessage(cause DenyCause) string {
	switch cause {
	case DenyCauseCeilingSourceNotAllowed:
		return "This credential kind cannot delegate agent authority"
	case DenyCauseCeilingUnrecorded:
		return "The credential's scope ceiling version is not supported; reissue the token"
	default:
		return "The creating agent's delegation record is missing or inconsistent"
	}
}

// projectMaxAgentRole returns the project's maximum agent role annotation,
// or full when it is unset or invalid. Shared by create and by reincarnate
// --role, so both cap a requested role against the same value.
func projectMaxAgentRole(project *store.Project) AgentRole {
	if project != nil && project.Annotations != nil {
		if maxStr, ok := project.Annotations[projectSettingMaxAgentRole]; ok && maxStr != "" {
			if ValidAgentRole(AgentRole(maxStr)) {
				return AgentRole(maxStr)
			}
		}
	}
	return AgentRoleFull
}

// callerAgentRoleCeiling returns the stored role of the calling agent
// (the no-escalation ceiling for any role it grants) and its message mode.
// It fails closed: a lookup failure or an invalid stored role yields
// baseline, so a transient error never grants maximum privileges. Shared by
// create and by reincarnate --role.
func (s *Server) callerAgentRoleCeiling(ctx context.Context, callerAgentID string) (role AgentRole, messageMode string) {
	callerAgent, err := s.store.GetAgent(ctx, callerAgentID)
	if err != nil {
		// Fail-closed: default to baseline on lookup failure so that
		// transient errors do not grant maximum privileges. On create, the
		// standing check (ptone/scion#3433) already refuses a calling agent
		// whose row is missing or unreadable, so this branch is reached
		// there only if the row disappears between the two reads; it stays
		// as a second fail-closed layer.
		slog.Warn("Failed to read parent agent for role ceiling",
			"parent_agent_id", callerAgentID, "error", err)
		return AgentRoleBaseline, ""
	}
	role, _ = agentRoleAndScopes(callerAgent)
	messageMode = callerAgent.MessageMode

	// Validate stored role to guard against corrupted data.
	if !ValidAgentRole(role) {
		slog.Warn("Parent agent has invalid stored role, defaulting to baseline",
			"parent_agent_id", callerAgentID, "stored_role", role)
		role = AgentRoleBaseline
	}
	return role, messageMode
}

func (s *Server) createAgentInProject(
	w http.ResponseWriter,
	r *http.Request,
	req CreateAgentRequest,
	projectID string,
	createdBy string,
	creatorName string,
	ancestry []string,
	notifySubscriberType string,
	notifySubscriberID string,
) {
	ctx := r.Context()
	ctx, span := tracer.Start(ctx, "hub.agent.create")
	defer span.End()
	// Note: HTTP error status is recorded by the otelhttp parent span.
	span.SetAttributes(
		attribute.String("scion.agent.name", req.Name),
		attribute.String("scion.project.id", projectID),
	)
	hubCreateStart := time.Now()

	// Field-level GCP identity validation, before any persistence or SA
	// resolution. Both create routes reach it here.
	if !validateGCPIdentityRequest(w, req.GCPIdentity) {
		return
	}

	// Validate optional explicit avatar selection before any persistence.
	if req.Avatar != nil && s.avatarService != nil {
		if _, err := s.avatarService.ValidateExplicit(*req.Avatar); err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "avatar"})
			return
		}
	}

	// Validate create-time agent secrets before any persistence or existing-agent
	// mutation (design §4.5 step 1). Both create routes reach it here.
	validatedSecrets, secErr := s.validateCreateAgentSecrets(req.Secrets)
	if secErr != nil {
		writeError(w, secErr.status, secErr.code, secErr.message, secErr.details)
		return
	}

	// Validate create-time suspendPolicy before any persistence or existing-agent
	// mutation (ptone/scion#9178). Both create routes reach it here.
	if req.SuspendPolicy != "" {
		if !s.experimentEnabled(experiments.NeverSuspend) {
			writeError(w, http.StatusBadRequest, ErrCodeExperimentDisabled,
				"experiment_disabled: "+experiments.NeverSuspend+" is off; suspendPolicy cannot be set on this hub",
				map[string]interface{}{"experiment": experiments.NeverSuspend})
			return
		}
		if !store.IsValidSuspendPolicy(req.SuspendPolicy) {
			ValidationError(w, "invalid suspend policy: "+req.SuspendPolicy, nil)
			return
		}
	}

	// Normalize bounded legacy Profile == ManagedAgentsProfile ("managed-agents")
	// into req.ManagedAgent = true (clearing req.Profile) and reject contradictory
	// managed-agent + Runtime Broker placement combinations before any broker
	// resolution, flat placement check, or store write. Both create routes reach it here.
	if !normalizeManagedAgentCreateRequest(w, &req) {
		return
	}
	if req.ManagedAgent {
		ctx = withManagedAgentCreate(ctx)
	}

	// The request's template, before any persistence or the existing-agent
	// handling below: a template name or ID, never a host directory or a
	// remote source (templateRefAllowed). Defaults are checked where they
	// are filled in.
	if !templateRefAllowed(req.Template) {
		ValidationError(w, templateRefRefusal, nil)
		return
	}
	// Likewise the request's harness-config names: one path component each.
	if !createRequestHarnessConfigAllowed(&req) {
		ValidationError(w, harnessConfigNameRefusal, nil)
		return
	}

	// Verify project exists and get its configuration
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Reject agent creation in template projects
	if project.IsTemplate() {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"cannot create agents in a template project", nil)
		return
	}

	// Empty-per-agent projects give every agent its own private directory
	// (design #2703 §2.4). A relative workspace path would otherwise resolve
	// against the shared project dir, so it is not accepted.
	if project.IsEmptyPerAgent() && req.Workspace != "" {
		ValidationError(w, `"Empty directory per agent" (empty-per-agent) projects do not take a workspace path`, nil)
		return
	}

	// Hosted hubs do not accept caller-supplied absolute workspace paths for
	// any project type; callers pass a project-relative subdirectory instead.
	if !s.workstation && req.Workspace != "" && isAbsWorkspace(req.Workspace) {
		ValidationError(w, "absolute workspace paths are not accepted on this hub; pass a project-relative subdirectory", map[string]interface{}{
			"field": "workspace",
		})
		return
	}

	// When telemetry is enforced by the hub operator, refuse requester-level
	// attempts to disable it (config.telemetry.enabled=false or
	// SCION_TELEMETRY_ENABLED=false) up front at create.
	if s.telemetryEnforced() {
		if field, disabled := configDisablesTelemetry(req.Config); disabled {
			writeTelemetryEnforcedRefusal(w, field)
			return
		}
	}

	// Resolve effective agent role using the authority lattice.
	// Computed early (before broker resolution) so that fail-loud 403 on
	// role over-requests fires before resource-intensive operations.
	var effectiveRole AgentRole
	var parentRole AgentRole     // empty for user-created agents; set in agent-caller branch
	var parentMessageMode string // parent's message_mode for inheritance (D10)
	var parentGitHubTokenPref string
	var agentRoleSource string
	var roleLadder string
	var tokenSource string
	requestedRole := AgentRole(req.AgentRole)

	// Read project max agent role from annotations (default: full)
	projectMax := projectMaxAgentRole(project)

	// Read default agent role: project annotation → hub default → full.
	// Applied only when no explicit role is requested.
	defaultAgentRole := AgentRoleFull
	foundProjectDefault := false
	if project != nil && project.Annotations != nil {
		if defStr, ok := project.Annotations[projectSettingDefaultAgentRole]; ok && defStr != "" {
			if ValidAgentRole(AgentRole(defStr)) {
				defaultAgentRole = AgentRole(defStr)
				foundProjectDefault = true
			}
		}
	}
	if !foundProjectDefault {
		// No project-level default set; fall back to hub-level default
		if hubDefault := s.hubAgentDefaults().DefaultAgentRole; hubDefault != "" {
			if ValidAgentRole(AgentRole(hubDefault)) {
				defaultAgentRole = AgentRole(hubDefault)
			}
		}
	}

	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		// Agent caller: read parent agent's stored role for no-escalation ceiling.
		parentRole, parentMessageMode = s.callerAgentRoleCeiling(ctx, agentIdent.ID())
		parentUsesInst, err := s.agentHasInstallationGitHubTokenPreference(ctx, agentIdent.ID())
		if err != nil {
			slog.Warn("Agent create refused: failed to verify parent GitHub token preference",
				"parent_agent_id", agentIdent.ID(), "error", err)
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
				"Could not verify parent agent GitHub token preference; retry", nil)
			return
		}
		if parentUsesInst {
			parentGitHubTokenPref = DispatchAgentGitHubTokenInstallation
			roleLadder = roleLadderInstallation
			tokenSource = tokenSourceParentPreference
		}
		effectiveMax := projectMax
		if parentUsesInst {
			effectiveMax = s.effectiveMaxAgentRole(project)
		}

		// Log the parent role for audit trail
		slog.Info("Agent creating sub-agent",
			"parent_agent_id", agentIdent.ID(),
			"parent_role", parentRole,
			"requested_role", requestedRole,
			"project_max", projectMax,
			"effective_max", effectiveMax,
		)

		if requestedRole == "" {
			if parentUsesInst {
				// ptone/scion#10515 L-2: interactive sub-agent creation by an
				// installation-preference parent uses the installation ladder
				// for defaulted roles without ever raising above parentRole.
				requestedRole = minRole(parentRole, s.projectDefaultInstallationAgentRole(project))
				agentRoleSource = AgentRoleSourceInstallationDefault
			} else {
				requestedRole = parentRole // default: inherit parent's role
			}
		} else if parentUsesInst {
			agentRoleSource = AgentRoleSourceExplicit
		}

		// Enforce no-escalation: sub-agent role cannot exceed parent's role.
		// Fail-loud so template misconfiguration is visible (a template requesting
		// "full" for a sub-agent under a "baseline" parent is almost certainly wrong).
		if req.AgentRole != "" && CompareRoles(AgentRole(req.AgentRole), parentRole) > 0 {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				fmt.Sprintf("Cannot grant sub-agent role %q: parent agent role is %q",
					req.AgentRole, parentRole), nil)
			return
		}
		if parentUsesInst && req.AgentRole != "" && CompareRoles(AgentRole(req.AgentRole), effectiveMax) > 0 {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				fmt.Sprintf("Cannot grant agent role %q: maximum agent role is %q",
					req.AgentRole, effectiveMax), nil)
			return
		}

		effectiveRole = minRole(requestedRole, parentRole, effectiveMax)
	} else if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
		// User caller: project max is the creation-time limiter.
		// The live delegation ceiling (Phase 1G) handles user authority bounding
		// at decision time rather than at role resolution time.
		if requestedRole == "" {
			requestedRole = defaultAgentRole
		}

		// Fail-loud: reject explicit over-request against project max.
		if req.AgentRole != "" && CompareRoles(AgentRole(req.AgentRole), projectMax) > 0 {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				fmt.Sprintf("Cannot grant agent role %q: project maximum is %q",
					req.AgentRole, projectMax), nil)
			return
		}

		effectiveRole = minRole(requestedRole, projectMax)
	} else {
		// No identity (should not happen in practice) - default to configured default
		if requestedRole == "" {
			requestedRole = defaultAgentRole
		}
		effectiveRole = requestedRole
	}

	// CanDelegate check (Phase 1F): ensure the actor has sufficient authority
	// to delegate the effective agent role and scopes.
	var delegateDecision Decision
	if s.authzService != nil {
		actorIdentity := GetIdentityFromContext(ctx)
		if actorIdentity != nil {
			// Resolve additional scopes from the template (if any).
			var additionalScopes []AgentTokenScope
			// The effective role determines the scopes the agent will get.
			grantDesc := GrantDescriptor{
				Type:        GrantTypeAgentDelegation,
				AgentRole:   string(effectiveRole),
				AgentScopes: additionalScopes,
				ProjectID:   projectID,
				ScopeType:   store.RoleScopeProject,
				ScopeID:     projectID,
			}
			delegateDecision = s.authzService.CanDelegate(ctx, actorIdentity, grantDesc)
			if !delegateDecision.Allowed {
				logAuthzDenial(r, actorIdentity, Resource{
					Type:       "agent",
					ParentType: "project",
					ParentID:   projectID,
				}, ActionCreate, "CanDelegate denied: "+delegateDecision.Reason)
				writeForbidden(w, "Cannot delegate agent authority you do not hold: "+delegateDecision.Reason)
				return
			}
		}
	}

	// Effect ceiling: freeze the source credential's ceiling and provenance
	// for the delegation edge, and cap the child's role to what the ceiling
	// covers. This runs after CanDelegate and before the role→NoAuth mapping
	// so that the stored role, the edge role and NoAuth derive from the same
	// value.
	var edgeCeiling store.EffectCeiling
	var edgeProvenance store.AuthorityProvenance
	var roleCapWarn string
	if s.authzService != nil {
		var ok bool
		edgeCeiling, edgeProvenance, effectiveRole, roleCapWarn, ok = s.applyCreateEffectCeiling(w, r, projectID, effectiveRole, req.AgentRole != "")
		if !ok {
			return
		}
	}

	// Map role=none to NoAuth behavior
	if effectiveRole == AgentRoleNone {
		req.NoAuth = true
	}

	// Resolve the runtime broker unless this is a hub-direct managed agent,
	// which executes directly via the Hub's managed backend without a Runtime Broker.
	var brokerSel brokerSelectionResult
	var runtimeBrokerID string
	if !req.ManagedAgent {
		brokerSel, err = s.resolveRuntimeBroker(ctx, w, req.RuntimeBrokerID, project)
		if err != nil {
			// Error response already written by resolveRuntimeBroker
			return
		}
		runtimeBrokerID = brokerSel.BrokerID

		// Enforce broker-level dispatch authorization: an auto-provide broker, a
		// broker associated with this project with its owner's consent, or
		// broker.dispatch on the broker (canUseBrokerForProject).
		if runtimeBrokerID != "" {
			if !s.checkBrokerDispatchAccess(ctx, w, runtimeBrokerID, project) {
				return
			}
		}

		// Gate workspace sharing modes that the target broker/profile cannot run
		// (empty-per-agent without emptyPerAgentWorkspace, or worktree-per-agent
		// on Cloud Run): 412 before anything is persisted.
		if !s.requireWorkspaceModeBrokerCapability(ctx, w, project, runtimeBrokerID, "", nil) {
			return
		}
	}

	// Validate GCP passthrough mode. Two independent checks:
	//  1. Broker-owner/admin restriction.
	//  2. actAs on the broker host service account (requires the broker to
	//     have its host SA registered).
	//
	// Both are enforced by authorizePassthroughIdentity. The ownership check
	// is deliberately a hand-rolled comparison rather than policy-based
	// authorization — see passthrough_gate.go for the reasoning.
	if req.GCPIdentity != nil && req.GCPIdentity.MetadataMode == store.GCPMetadataModePassthrough && runtimeBrokerID != "" {
		broker, err := s.store.GetRuntimeBroker(ctx, runtimeBrokerID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if !s.authorizePassthroughIdentity(w, r, broker, projectID, SurfacePassthroughCreate) {
			return
		}
	}

	// Validate GCP identity SA assignment: resolve the reference (id, email or
	// display name; see resolveGCPServiceAccountRef), then verify the SA
	// belongs to this project and is verified.
	var resolvedGCPSA *store.GCPServiceAccount
	if req.GCPIdentity != nil && req.GCPIdentity.MetadataMode == store.GCPMetadataModeAssign {
		sa, err := s.resolveGCPServiceAccountRef(ctx, projectID, req.GCPIdentity.ServiceAccountID)
		if err != nil {
			if writeGCPSAAmbiguous(w, err) {
				return
			}
			// errors.Is, not ==, and that is load-bearing rather than style. A
			// wrapped ErrNotFound would miss a == comparison and fall through to
			// writeErrorFromErr, which answers ErrNotFound with 404 — reopening
			// the existence oracle this branch exists to close, silently and from
			// a change in another package. See msgSANotAvailableInProject.
			if errors.Is(err, store.ErrNotFound) {
				ValidationError(w, msgSANotAvailableInProject, nil)
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		// Scope-aware admissibility (P4 item F). This was `sa.ScopeID != projectID`,
		// which never read sa.Scope and so was not a scope check at all: it
		// compared a hub-scoped account's hub instance ID against a project ID and
		// rejected it. ReachableFromProject keeps project-scoped accounts confined
		// to their own project and admits hub-scoped ones from anywhere, which is
		// what makes a hub-wide account assignable.
		if !sa.ReachableFromProject(projectID) {
			ValidationError(w, msgSANotAvailableInProject, nil)
			return
		}
		if !gcpServiceAccountVerified(sa) {
			writeIdentityNotVerified(w, sa)
			return
		}

		// Authorization: ActionAssign in Hub policy, plus iam.serviceAccounts.actAs
		// on the caller in GCP. "Can see it" is no longer sufficient — reading a
		// service account and being allowed to run as it are different grants.
		// SA management (create/mint/delete) is gated on ActionManage elsewhere.
		//
		// The whole gate lives in authorizeSAAssignment, including the ordering of
		// the two layers, so the create and PATCH paths cannot drift apart on the
		// part that matters. Read it there before changing either call.
		if !s.authorizeSAAssignment(w, r, sa, projectID, SurfaceAgentCreate) {
			return
		}

		resolvedGCPSA = sa
	}

	// Check if the agent already exists (e.g. created via "scion create" for later start).
	// If it exists in "created" status, start it instead of creating a duplicate.
	// If it doesn't exist, fall through to create it.
	slug, err := api.ValidateAgentName(req.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_name", err.Error(), nil)
		return
	}
	existingAgent, err := s.store.GetAgentBySlug(ctx, projectID, slug)
	if err != nil && err != store.ErrNotFound {
		writeErrorFromErr(w, err, "")
		return
	}

	// Collect warnings the dispatcher raises (hub-side TZ drops and the
	// broker's hub-only env warnings) so they reach this response, including
	// when an existing agent is started, resumed or recovered below.
	ctx, dispatchWarns := withDispatchWarnings(ctx)

	// Flat Runtime Broker new-create checks (after dispatch authorization
	// and the step-2 checks above, before any write). An existing agent's
	// branch is checked inside handleExistingAgent, after its lifecycle
	// authorization and before its own writes, including the
	// delete-and-recreate delete.
	var resolvedBroker *store.RuntimeBroker
	if runtimeBrokerID != "" {
		if b, err := s.store.GetRuntimeBroker(ctx, runtimeBrokerID); err == nil {
			resolvedBroker = b
		} else if !errors.Is(err, store.ErrNotFound) {
			writeErrorFromErr(w, err, "")
			return
		}
	}
	var placement store.PinnedPlacement
	if !req.ManagedAgent && existingAgent == nil {
		if placement, err = s.flatCreatePlacement(ctx, resolvedBroker, req.ExpectedRuntimeTargetID); err != nil {
			writeRuntimeTargetRefusal(w, err)
			return
		}
	}

	var carriedAgentSecrets []*secret.SecretWithValue
	switch s.handleExistingAgent(ctx, w, existingAgent, project, runtimeBrokerID, req, notifySubscriberType, notifySubscriberID, createdBy, &carriedAgentSecrets, validatedSecrets) {
	case existingAgentStarted, existingAgentErrored:
		return // Response already written.
	case existingAgentConflict:
		Conflict(w, fmt.Sprintf("agent %q already exists in this project", slug))
		return
	case existingAgentDeleted:
		// Fall through to create a new agent below. handleExistingAgent ran
		// the same new-create checks before the delete.
		if !req.ManagedAgent {
			if placement, err = s.flatCreatePlacement(ctx, resolvedBroker, req.ExpectedRuntimeTargetID); err != nil {
				writeRuntimeTargetRefusal(w, err)
				return
			}
		}
	case existingAgentNone:
		// No existing agent — fall through to create.
	}

	// Track whether the caller explicitly requested a template before any
	// defaulting rung (project annotation, hub default, implicit "default")
	// fills req.Template. Shell execution containers refuse explicit templates
	// and drop defaulted ones.
	templateExplicit := req.Template != ""

	// Apply project-level default template if no template specified in request
	templateFromProjectDefault := false
	if req.Template == "" && project != nil && project.Annotations != nil {
		if dt := project.Annotations[projectSettingDefaultTemplate]; dt != "" {
			req.Template = dt
			templateFromProjectDefault = true
		}
	}

	// Hub operational default template — lowest tier. Below the request and
	// below the project annotation, both of which have already had their chance
	// above. In file mode hubAgentDefaults() is always the zero value, so this
	// rung never fires there and file-mode dispatch is unchanged (design
	// §3.2.4). The scheduler-dispatch path in server.go carries the identical
	// rung; design §5.2 risk (d) is the two paths diverging again.
	templateFromHubDefault := false
	if req.Template == "" {
		if d := s.hubAgentDefaults(); d.DefaultTemplate != "" {
			req.Template = d.DefaultTemplate
			templateFromHubDefault = true
		}
	}

	// Global fallback: when no template name arrived from the request, the
	// project annotation, or the hub operational defaults, try resolving a
	// template named "default". This ensures a fresh hosted hub with no
	// agent_defaults configured can still resolve its built-in template.
	// Like templateFromHubDefault, a missing "default" template degrades
	// (warn + continue with no template) rather than failing the create.
	templateFromImplicitDefault := false
	if req.Template == "" {
		req.Template = "default"
		templateFromImplicitDefault = true
	}

	// Resolve template if specified - the client may pass either a template ID or name
	//
	// DEGRADATION RULE (design §3.2.2) — when, and only when, the name came
	// from the hub operational default, an unusable template must log a warning
	// and continue with no template instead of failing the create. A hub-wide
	// default naming a template that has since been deleted would otherwise
	// mean "nobody in this deployment can create an agent" — an operational
	// setting turned into an outage. Provenance comes from the
	// templateFromHubDefault flag set above and is never inferred by re-reading
	// the setting, which cannot distinguish a hub default from a user who
	// happened to name the same template.
	//
	// TWO of the three unusable-template exits below degrade — not-found, and
	// the file-less (still-pending) template. The design named the 404 as the
	// instance; the file-less case is the same thing, because a stale hub
	// default pointing at a pending template blocks every create in the
	// deployment exactly as one pointing at a deleted template does.
	//
	// The store-error exit deliberately does NOT degrade, and the asymmetry is
	// the point rather than an oversight — do not "finish the job" by adding it:
	//
	//   - The other two are DETERMINISTIC. The template genuinely is unusable,
	//     it will still be unusable on the next create, and the operator gets
	//     the same self-describing warning every time until they fix the
	//     setting. That trades a permanent outage for a permanent, visible
	//     warning.
	//
	//   - A store error is TRANSIENT, and it is an I-don't-know rather than a
	//     this-is-broken. A DB blip is no evidence that the setting is stale.
	//     Degrading it would mean some creates silently get no template and
	//     others get one depending on store weather — intermittent silent
	//     misconfiguration, harder to diagnose than the clean failure it
	//     replaced, because the agent comes up looking fine and then behaves
	//     differently from its siblings for a reason its own record cannot
	//     explain.
	//
	//   - The deployment-outage argument does not carry here either: if
	//     resolveTemplate is returning store errors then creates are already
	//     failing for infrastructure reasons, and failing loudly is correct in
	//     that state. This rule exists for stale SETTINGS, not unhealthy stores.
	//
	// This is a house convention, not a local judgement call. The pre-start hook
	// resolution in handlers_agent_create_helpers.go draws the same line and
	// writes down the same reasoning: "The hub fallback is entered only on a
	// definitive 'no project hook' (ErrNotFound). Any other project-lookup
	// failure (DB blip, duplicate rows) is ambiguous [...] On an ambiguous error
	// we log and stage nothing." Same principle — never treat an ambiguous error
	// as evidence — with one honest difference: that code can only log and do
	// nothing, whereas here the caller is still on the other end of an HTTP
	// request, so the ambiguous branch can and should return a real error.
	// The template after defaults are filled in, checked again before the
	// lookup, so an unmatched value can never reach a broker with local
	// access as anything but a template name. A hub-default value that fails
	// degrades like an unusable hub default; a project-default value is
	// refused naming the setting; any other is refused.
	if !templateRefAllowed(req.Template) {
		if templateFromProjectDefault {
			ValidationError(w, projectDefaultTemplateRefusal, nil)
			return
		}
		if !templateFromHubDefault {
			ValidationError(w, templateRefRefusal, nil)
			return
		}
		s.warnHubDefaultTemplateUnusable(ctx, req.Template, projectID, "not a template name")
		req.Template = ""
	}

	var resolvedTemplate *store.Template
	if req.Template != "" {
		resolvedTemplate, err = s.resolveTemplateForIdentity(ctx, GetIdentityFromContext(ctx), req.Template, projectID)
		// SECURITY-GATE (ptone/scion#1916): a resolved candidate is not yet
		// known to be one the caller may read — resolveTemplate's by-ID arm
		// looks across every scope. Fold a denial into the same "not found"
		// branch immediately below so a template that exists but is unreadable
		// degrades exactly like one that does not exist.
		if err == nil && resolvedTemplate != nil && !s.authorizeResolvedTemplate(ctx, GetIdentityFromContext(ctx), resolvedTemplate) {
			resolvedTemplate = nil
			err = store.ErrNotFound
		}
		switch {
		case err != nil && err != store.ErrNotFound:
			// Always hard-fails, hub-default provenance included. See above.
			writeErrorFromErr(w, err, "")
			return

		case resolvedTemplate == nil:
			// Template was requested but not found — check if the broker has
			// local access and can resolve it from its own filesystem.
			brokerHasLocal := false
			if runtimeBrokerID != "" {
				provider, err := s.store.GetProjectProvider(ctx, projectID, runtimeBrokerID)
				if err == nil && provider.LocalPath != "" {
					brokerHasLocal = true
				}
			}
			switch {
			case brokerHasLocal:
				// Template will be resolved locally by the broker
			case templateFromHubDefault:
				s.warnHubDefaultTemplateUnusable(ctx, req.Template, projectID, "not found")
				req.Template = ""
			case templateFromImplicitDefault:
				// The implicit "default" fallback template doesn't exist — this
				// is normal on hubs that haven't created one. Continue with no
				// template. No warning: unlike a hub default (which is operator-
				// configured and should resolve), the implicit fallback is
				// speculative.
				req.Template = ""
			default:
				NotFound(w, "Template")
				return
			}

		case len(resolvedTemplate.Files) == 0 && resolvedTemplate.ContentHash == "":
			// Guard: reject dispatch when the resolved template has no files and
			// no content hash. This catches templates stuck in 'pending' state
			// before they reach broker hydration (where the failure is opaque).
			name := resolvedTemplate.Slug
			if name == "" {
				name = resolvedTemplate.Name
			}
			if !templateFromHubDefault && !templateFromImplicitDefault {
				ValidationError(w, "template "+name+" has no files — sync template files first with: scion template sync "+name, nil)
				return
			}
			s.warnHubDefaultTemplateUnusable(ctx, req.Template, projectID,
				"template "+name+" has no files — sync template files first with: scion template sync "+name)
			req.Template, resolvedTemplate = "", nil
		}
	}

	agent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            slug,
		Name:            slug,
		Template:        req.Template,
		ProjectID:       projectID,
		RuntimeBrokerID: runtimeBrokerID,
		Phase:           string(state.PhaseCreated),
		Labels:          req.Labels,
		CreatedBy:       createdBy,
		OwnerID:         createdBy,
		Ancestry:        ancestry,
		// Async agent create (design §3.2): persisted so a later env/workspace
		// finalize request can still see the client's opt-in. Read by
		// dispatchLaunching (launch_dispatch.go).
		LaunchAsyncOptIn: req.AcceptAsyncLaunch,
	}

	// The flat placement is written in the CreateAgent transaction.
	applyPinnedPlacement(agent, placement)

	// Store human-friendly slug instead of UUID for display
	if resolvedTemplate != nil && resolvedTemplate.Slug != "" {
		agent.Template = resolvedTemplate.Slug
	}

	if req.ManagedAgent && len(createHomeFilesFromContext(ctx)) > 0 {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, "homeFiles are not supported for hub-direct managed agents", nil)
		return
	}

	if req.Config != nil && req.Config.ThinkingLevel != nil {
		if tl := *req.Config.ThinkingLevel; tl < 0 || tl > 100 {
			BadRequest(w, "thinking_level must be between 0 and 100")
			return
		}
	}
	// On a hosted hub, the requester's config may not name host
	// resources (hostedguard); refused before anything is stored.
	if !s.workstation && req.Config != nil {
		if err := hostedConfigRefusal(req.Config, ""); err != nil {
			writeRuntimeTargetRefusal(w, err)
			return
		}
	}
	// Count limits are unset, 0 (no limit) or positive (ptone/scion#5605), and
	// max_duration must parse strictly as a non-negative duration ("" or "0"
	// for unset/no limit) whether or not a hub ceiling is configured.
	if req.Config != nil {
		issues := map[string]interface{}{}
		if err := api.ValidateCountLimit("max_turns", req.Config.MaxTurns); err != nil {
			issues["max_turns"] = err.Error()
		}
		if err := api.ValidateCountLimit("max_model_calls", req.Config.MaxModelCalls); err != nil {
			issues["max_model_calls"] = err.Error()
		}
		if len(issues) > 0 {
			ValidationError(w, "Config contains invalid count limits", map[string]interface{}{"fields": issues})
			return
		}
		if err := api.ValidateDurationLimit("max_duration", req.Config.MaxDuration); err != nil {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, err.Error(), map[string]interface{}{
				"field":  "max_duration",
				"fields": map[string]interface{}{"max_duration": err.Error()},
			})
			return
		}
		if len(req.Config.MCPServers) > 0 {
			if err := api.ValidateMCPServers(req.Config.MCPServers); err != nil {
				writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, err.Error(), map[string]interface{}{
					"field":  "mcp_servers",
					"fields": map[string]interface{}{"mcp_servers": err.Error()},
				})
				return
			}
		}
		if err := api.ValidateSparsePaths(req.Config.SparsePaths); err != nil {
			ValidationError(w, "Config contains invalid sparse_paths", map[string]interface{}{
				"fields": map[string]interface{}{"sparse_paths": err.Error()},
			})
			return
		}
		if ceilings := s.agentLimitCeilings(); !ceilings.IsEmpty() {
			if v := validateScionConfigAgainstCeilings(req.Config, ceilings); v != nil {
				writeLimitCeilingRefusal(w, v)
				return
			}
		}
		if len(req.Config.Skills) > 0 {
			multiProvider := s.experimentEnabled(experiments.SCMMultiProvider)
			skillIssues := map[string]interface{}{}
			var firstErr error
			for i, ref := range req.Config.Skills {
				norm, err := api.NormalizeAgentSkillURI(ref.URI, multiProvider)
				if err != nil {
					skillIssues[fmt.Sprintf("skills[%d]", i)] = err.Error()
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				req.Config.Skills[i].URI = norm
			}
			if len(skillIssues) > 0 {
				msg := fmt.Sprintf("invalid skill URI: %v", firstErr)
				if len(skillIssues) > 1 {
					msg = fmt.Sprintf("config contains %d invalid skill URIs: %v", len(skillIssues), firstErr)
				}
				ValidationError(w, msg, map[string]interface{}{"fields": skillIssues})
				return
			}
		}
	}

	// Harness-config resolution (request > project annotation > template
	// default) happens later, in deriveAgentConfig, along with the rest of
	// create's config-resolution pipeline — not here.
	agent.AppliedConfig = s.buildAppliedConfig(req, creatorName, effectiveRole)
	pinResolvedCreateProfile(agent, project, resolvedBroker, req.ManagedAgent)
	if parentGitHubTokenPref == DispatchAgentGitHubTokenInstallation {
		agent.AppliedConfig.GitHubTokenPreference = DispatchAgentGitHubTokenInstallation
		if agent.AppliedConfig.CreateInputs != nil {
			agent.AppliedConfig.CreateInputs.GitHubTokenPreference = DispatchAgentGitHubTokenInstallation
		}
	}

	// Resolve message_mode (D10 spawn defaults):
	//   1. Explicit req.MessageMode from CLI flag → use it (after validation).
	//   2. Template specifies message_mode → use it. Read from the
	//      template's job config (its stripped AgentConfig snapshot,
	//      ptone/scion#4222), the template's own scion-agent.yaml.
	//   3. Parent agent exists → inherit parent's message_mode.
	//   4. Otherwise → the hub default (server.hub.default_message_mode),
	//      "project" when unset (defaultAgentMessageMode).
	var templateMessageMode string
	if jc := s.templateJobConfig(ctx, resolvedTemplate); jc != nil {
		templateMessageMode = jc.MessageMode
	}
	if req.MessageMode != "" {
		if !store.IsValidMessageMode(req.MessageMode) {
			ValidationError(w, "invalid message mode: "+req.MessageMode+retiredMessageModeHintSuffix(req.MessageMode, false), nil)
			return
		}
		agent.MessageMode = req.MessageMode
	} else if templateMessageMode != "" {
		if !store.IsValidMessageMode(templateMessageMode) {
			ValidationError(w, "invalid template message mode: "+templateMessageMode+retiredMessageModeHintSuffix(templateMessageMode, true), nil)
			return
		}
		agent.MessageMode = templateMessageMode
	} else if parentMessageMode != "" {
		agent.MessageMode = parentMessageMode
	} else {
		agent.MessageMode = s.defaultAgentMessageMode()
	}

	// Message-mode ceiling guard: for creation, enforce the monotonic ceiling
	// (and hub-mode grant rules) after effective mode resolution across
	// explicit, template, parent-inherited, and default modes.
	identity := GetIdentityFromContext(ctx)
	decision := s.AuthorizeMessageModeGrant(ctx, identity, projectID, agent.MessageMode)
	if !decision.Allowed {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			fmt.Sprintf("Cannot grant %s message mode: %s", agent.MessageMode, decision.Reason), nil)
		return
	}

	if req.SuspendPolicy != "" {
		agent.SuspendPolicy = req.SuspendPolicy
	} else {
		agent.SuspendPolicy = store.SuspendPolicyAuto
	}

	// Persistence (ptone/scion#7780): resolved and stamped here, before the
	// row is stored and so before the first dispatch.
	var reqPersistence api.Persistence
	if req.Config != nil {
		reqPersistence = req.Config.Persistence
	}
	persistence, persistenceSource, refusal := resolveAgentPersistence(persistenceInput{
		Request:        reqPersistence,
		BrokerName:     persistenceBrokerName(resolvedBroker),
		BrokerSupports: brokerSupportsEphemeral(resolvedBroker),
		GateOn:         s.experimentEnabled(experiments.CloudRunEphemeralAgents),
	})
	if refusal != nil {
		writeError(w, refusal.Status, refusal.Code, refusal.Message, refusal.Details)
		return
	}
	stampAgentPersistence(agent, persistence, persistenceSource)

	// Substrate source_tag (GoogleCloudPlatform/scion#7085): gated behind
	// hub.substrate_snapshots and validated syntactically before storing or
	// dispatching the agent (checking both inline config and template config).
	effectiveSourceTag := ""
	if jc := s.templateJobConfig(ctx, resolvedTemplate); jc != nil && jc.Substrate != nil && jc.Substrate.SourceTag != "" {
		effectiveSourceTag = jc.Substrate.SourceTag
	}
	if req.Config != nil && req.Config.Substrate != nil && req.Config.Substrate.SourceTag != "" {
		effectiveSourceTag = req.Config.Substrate.SourceTag
	}
	if effectiveSourceTag != "" {
		if !s.experimentEnabled(experiments.SubstrateSnapshots) {
			writeError(w, http.StatusPreconditionFailed, ErrCodeExperimentDisabled,
				fmt.Sprintf("Substrate source_tag is not enabled on this Hub (experiment %s is off)", experiments.SubstrateSnapshots),
				map[string]interface{}{"experiment": experiments.SubstrateSnapshots})
			return
		}
		if err := api.ValidateSubstrateTagRef(effectiveSourceTag); err != nil {
			ValidationError(w, "invalid config.substrate.source_tag: "+err.Error(), nil)
			return
		}
	}

	// Structured git identity (ptone/scion#8832): inline config overrides
	// template job config; validated and stamped onto AppliedConfig so dispatch
	// resolves it on create, start, and restart without re-reading templates.
	var effectiveGitIdentity *api.GitIdentityConfig
	if jc := s.templateJobConfig(ctx, resolvedTemplate); jc != nil && jc.GitIdentity != nil {
		effectiveGitIdentity = jc.GitIdentity.Clone()
	}
	if req.Config != nil && req.Config.GitIdentity != nil {
		effectiveGitIdentity = req.Config.GitIdentity.Clone()
	}
	if effectiveGitIdentity != nil {
		if errs := api.ValidateGitIdentityConfig(effectiveGitIdentity); len(errs) > 0 {
			ValidationError(w, "invalid git_identity: "+errs[0].Error(), nil)
			return
		}
		agent.AppliedConfig.GitIdentity = effectiveGitIdentity
	}

	// Populate GCP identity in applied config.
	// When no GCP identity is specified anywhere in the ladder below, the
	// applied config is left unset (see the final default: arm) rather than
	// an explicit "block" record, so the broker applies its own
	// runtime-aware default — "block" on every runtime except Kubernetes
	// (unchanged; agents still cannot access the underlying compute identity
	// via the GCE metadata server unless explicitly opted into "passthrough"
	// or "assign"), "passthrough" on Kubernetes, which does not support
	// "block" (ptone/scion#2328 phase 1).
	//
	// saOrigin names the rung that chose an assign-mode account. It is
	// recorded on the service-account assignment as a description only: the
	// assignment's source is this request's principal, never the
	// administrator who configured a default.
	var saOrigin store.SAAssignmentOrigin
	var defaultIdentityTier *defaultTier
	var defaultIdentityMode string
	if req.GCPIdentity != nil {
		switch req.GCPIdentity.MetadataMode {
		case store.GCPMetadataModeAssign:
			agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
				MetadataMode:        store.GCPMetadataModeAssign,
				ServiceAccountID:    resolvedGCPSA.ID,
				ServiceAccountEmail: resolvedGCPSA.Email,
				ProjectID:           resolvedGCPSA.ProjectID,
			}
			saOrigin = store.SAAssignmentOriginCreateExplicit
		case store.GCPMetadataModePassthrough:
			agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
				MetadataMode: store.GCPMetadataModePassthrough,
			}
		case store.GCPMetadataModeBlock:
			agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
				MetadataMode: store.GCPMetadataModeBlock,
			}
		default:
			// Unreachable: validateGCPIdentityRequest rejects any other mode at
			// the top of this function. Asserted rather than assumed — before
			// the hoist this switch had no default arm, and on the project
			// route that accident was the *only* thing standing between an
			// unrecognised mode and the agent container (design §8.4). An
			// unrecognised mode reaching here now means the validation was
			// removed or bypassed, which is a server bug, not a client one.
			slog.Error("unreachable: unvalidated GCP metadata mode reached agent config build",
				"metadata_mode", req.GCPIdentity.MetadataMode, "project_id", projectID)
			InternalError(w)
			return
		}
	} else if s.willBeShellAgent(agent, project) {
		// Execution containers (shell harness) never inherit project-broker,
		// project-profile, project-wide, or hub default GCP service accounts,
		// nor Kubernetes default passthrough. Force explicit "block" unless
		// the owner explicitly requested a GCP identity in req.GCPIdentity
		// above (ptone/scion#8812 §14).
		forceShellGCPBlock(agent)
	} else if brokerSAID, brokerLookupErr := s.brokerDefaultSA(ctx, agent, runtimeBrokerID, project); brokerLookupErr != nil || brokerSAID != "" {
		if brokerLookupErr != nil {
			writeErrorFromErr(w, brokerLookupErr, "")
			return
		}
		// No explicit GCP identity, and the project sets a default service
		// account for the flat Runtime Broker this agent targets. It wins over
		// the project-wide and hub defaults below.
		tier := s.brokerDefaultTierFor(ctx, runtimeBrokerID, resolvedBroker)
		cfg, ok := s.resolveDefaultSAAssignment(ctx, w, r, projectID, brokerSAID, SurfaceProjectDefault, tier)
		if !ok {
			return
		}
		agent.AppliedConfig.GCPIdentity = cfg
		saOrigin = store.SAAssignmentOriginCreateProjectBrokerDefault
		defaultIdentityTier = &tier
		defaultIdentityMode = cfg.MetadataMode
		slog.Debug("GCP identity chosen by default", "source", "project-broker-default",
			"project_id", projectID, "agent", agent.Name, "broker_id", runtimeBrokerID, "broker", tier.BrokerLabel(), "sa_id", cfg.ServiceAccountID)
	} else {
		// No explicit GCP identity — check project default, then fall back to
		// the hub default, then to unset (the broker applies its runtime
		// default) if the hub has none either.
		projectSettings := projectSettingsFromAnnotations(project)
		switch projectSettings.DefaultGCPIdentityMode {
		case store.GCPMetadataModePassthrough:
			// Project-default passthrough gets the hub default's
			// confinement plus the passthrough authority for this caller
			// (see projectDefaultPassthroughAllowed). Effective profile,
			// pin-back and RequireLocalRuntime mirror the hub-default arm
			// below; on denial GCPIdentity is left unset, as there.
			effectiveProfile := effectiveRuntimeProfileName(agent.AppliedConfig.Profile, project)
			if allowed, resolvedProfile := s.projectDefaultPassthroughAllowed(ctx, r, runtimeBrokerID, projectID, agent.Name, effectiveProfile); allowed {
				if agent.AppliedConfig.Profile == "" {
					agent.AppliedConfig.Profile = resolvedProfile
				}
				if agent.AppliedConfig.CreateInputs != nil && agent.AppliedConfig.CreateInputs.Profile == "" {
					agent.AppliedConfig.CreateInputs.Profile = resolvedProfile
				}
				agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
					MetadataMode:        store.GCPMetadataModePassthrough,
					RequireLocalRuntime: true,
				}
				tier := gcp.DefaultTierProject
				defaultIdentityTier = &tier
				defaultIdentityMode = store.GCPMetadataModePassthrough
			}
		case store.GCPMetadataModeAssign:
			if projectSettings.DefaultGCPIdentityServiceAccountID != "" {
				cfg, ok := s.resolveDefaultSAAssignment(ctx, w, r, projectID,
					projectSettings.DefaultGCPIdentityServiceAccountID, SurfaceProjectDefault, gcp.DefaultTierProject)
				if !ok {
					return
				}
				agent.AppliedConfig.GCPIdentity = cfg
				saOrigin = store.SAAssignmentOriginCreateProjectDefault
				tier := gcp.DefaultTierProject
				defaultIdentityTier = &tier
				defaultIdentityMode = cfg.MetadataMode
				slog.Debug("GCP identity chosen by default", "source", "project-default",
					"project_id", projectID, "agent", agent.Name, "sa_id", cfg.ServiceAccountID)
			} else {
				agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModeBlock,
				}
				tier := gcp.DefaultTierProject
				defaultIdentityTier = &tier
				defaultIdentityMode = store.GCPMetadataModeBlock
			}
		case store.GCPMetadataModeBlock:
			// Project explicitly set "block" — that is the operator's decision
			// and it stops the ladder here. Do NOT fall through to the hub
			// default: an explicit "block" is different from "no project
			// setting at all", and only the latter defers further down the
			// chain.
			agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
				MetadataMode: store.GCPMetadataModeBlock,
			}
			tier := gcp.DefaultTierProject
			defaultIdentityTier = &tier
			defaultIdentityMode = store.GCPMetadataModeBlock
		default:
			// No project default configured (empty string) — fall back to the
			// hub-level operational default, then to unset (the broker
			// applies its runtime default) if the hub has none either.
			// Mirrors the project-default case above one rung down the
			// ladder: explicit request -> project default -> hub default ->
			// unset (see hub_agent_defaults.go).
			hubDefaults := s.hubAgentDefaults()
			switch hubDefaults.DefaultGCPIdentityMode {
			case store.GCPMetadataModePassthrough:
				// Hub-default passthrough is confined to the embedded broker
				// (see hubDefaultPassthroughAllowed for why).
				//
				// The effective profile is computed here, before
				// deriveAgentConfig would otherwise stamp AppliedConfig.Profile
				// from the project's active-profile annotation: the gate must
				// see the same profile the agent will actually dispatch under,
				// not just what the request named (see
				// effectiveRuntimeProfileName).
				effectiveProfile := effectiveRuntimeProfileName(agent.AppliedConfig.Profile, project)
				// Only write an explicit record when the grant is allowed.
				// On denial, leave AppliedConfig.GCPIdentity unset instead of
				// an explicit "block" (ptone/scion#2328): the operator never
				// chose "block" here — they chose "passthrough" and it was
				// denied — so this is treated exactly like "no hub default at
				// all", letting the broker apply its own runtime-aware
				// default (unchanged "block" on every runtime except
				// Kubernetes; "passthrough" on Kubernetes, since Kubernetes
				// does not support "block"). An explicit per-agent
				// passthrough request that fails its own equivalent check
				// still errors clearly elsewhere (translatePassthroughForSandbox
				// / the passthrough authorization gate) — this arm only
				// covers the hub-wide default, which has no caller to report
				// an error to.
				if allowed, resolvedProfile := s.hubDefaultPassthroughAllowed(ctx, runtimeBrokerID, projectID, agent.Name, effectiveProfile); allowed {
					// Pin the exact profile the gate checked so the broker
					// cannot dispatch under a different one later: once
					// AppliedConfig.Profile is set, deriveAgentConfig's
					// applyProjectDefaults leaves it alone.
					if agent.AppliedConfig.Profile == "" {
						agent.AppliedConfig.Profile = resolvedProfile
					}
					// CreateInputs.Profile is captured a few lines up in
					// buildAppliedConfig, before this gate runs, so the pin
					// above never reaches it on its own. scion reincarnate
					// replays CreateInputs, not the live AppliedConfig
					// (design §3.3 Amendment A1), and would otherwise
					// re-derive an empty profile against whatever the
					// project's active profile is *at reincarnate time* —
					// silently losing the pin while keeping the carried-over
					// passthrough grant. Only fill it when still empty, so an
					// explicit request profile (already captured there) is
					// never overwritten.
					if agent.AppliedConfig.CreateInputs != nil && agent.AppliedConfig.CreateInputs.Profile == "" {
						agent.AppliedConfig.CreateInputs.Profile = resolvedProfile
					}
					agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
						MetadataMode: store.GCPMetadataModePassthrough,
						// RequireLocalRuntime asks the broker to re-check the
						// resolved runtime itself once it knows it: the hub
						// resolves runtimeBrokerID's profile from the broker's
						// own registration data (resolveAgentRuntimeProfileType),
						// which the broker's own dispatch-time settings can
						// differ from. Only ever set on a hub-default grant —
						// this whole block only runs when
						// hubDefaultPassthroughAllowed returned true. Explicit
						// passthrough is never flagged; the project-default
						// arm above sets it the same way.
						RequireLocalRuntime: true,
					}
					tier := gcp.DefaultTierHub
					defaultIdentityTier = &tier
					defaultIdentityMode = store.GCPMetadataModePassthrough
				}
			case store.GCPMetadataModeAssign:
				if hubDefaults.DefaultGCPIdentityServiceAccountID != "" {
					cfg, ok := s.resolveDefaultSAAssignment(ctx, w, r, projectID,
						hubDefaults.DefaultGCPIdentityServiceAccountID, SurfaceHubDefault, gcp.DefaultTierHub)
					if !ok {
						return
					}
					agent.AppliedConfig.GCPIdentity = cfg
					saOrigin = store.SAAssignmentOriginCreateHubDefault
					tier := gcp.DefaultTierHub
					defaultIdentityTier = &tier
					defaultIdentityMode = cfg.MetadataMode
					slog.Debug("GCP identity chosen by default", "source", "hub-default",
						"project_id", projectID, "agent", agent.Name, "sa_id", cfg.ServiceAccountID)
				} else {
					agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
						MetadataMode: store.GCPMetadataModeBlock,
					}
					tier := gcp.DefaultTierHub
					defaultIdentityTier = &tier
					defaultIdentityMode = store.GCPMetadataModeBlock
				}
			case store.GCPMetadataModeBlock:
				// Hub explicitly configured "block" as its own default — an
				// explicit choice, kept as an explicit record (rejected on
				// the Kubernetes runtime by the broker, ptone/scion#2328
				// phase 1, same as an explicit per-agent or project-default
				// "block").
				agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModeBlock,
				}
				tier := gcp.DefaultTierHub
				defaultIdentityTier = &tier
				defaultIdentityMode = store.GCPMetadataModeBlock
			default:
				// No hub default configured at all (empty) — leave
				// AppliedConfig.GCPIdentity unset rather than writing an
				// explicit "block" record. This lets the broker apply its
				// own runtime-aware default: "block" on every runtime except
				// Kubernetes (unchanged), "passthrough" on Kubernetes, since
				// Kubernetes does not support "block" (ptone/scion#2328
				// phase 1). Distinguishing "nothing configured" from
				// "explicitly block" here is what makes that possible — see
				// the store.GCPMetadataModeBlock case above and the project
				// rung's explicit-block case earlier in this function, both
				// of which still write an explicit record.
			}
		}
	}

	// Passthrough-to-assign translation for cloudrun-sandbox runtimes.
	//
	// gVisor sandboxes cannot reach the real GCE metadata server at
	// 169.254.169.254, so passthrough mode produces no credentials. When
	// the agent's resolved runtime profile on the target broker is a
	// cloudrun-sandbox profile, translate passthrough to assign using the
	// broker's host service account —
	// semantically equivalent (same identity) and the assign machinery
	// works inside the sandbox.
	//
	// The translation runs after both the explicit and project-default
	// identity paths, so it covers every surface that sets passthrough.
	if agent.AppliedConfig != nil &&
		agent.AppliedConfig.GCPIdentity != nil &&
		agent.AppliedConfig.GCPIdentity.MetadataMode == store.GCPMetadataModePassthrough &&
		runtimeBrokerID != "" {
		if err := s.translatePassthroughForSandbox(ctx, r, agent, runtimeBrokerID, project); err != nil {
			slog.ErrorContext(ctx, "passthrough-to-assign translation failed",
				"agent", agent.Name, "broker", runtimeBrokerID, "error", err)
			writePassthroughTranslationError(w, err)
			return
		}
		if agentHasAssignModeIdentity(agent) {
			// The translated host account is recorded like any other
			// assignment, with this request's principal as its source.
			saOrigin = store.SAAssignmentOriginHostPassthroughTranslation
		}
	}

	if req.Config != nil {
		agent.Image = req.Config.Image
		if req.Config.Detached != nil {
			agent.Detached = *req.Config.Detached
		} else {
			agent.Detached = true
		}
	} else {
		agent.Detached = true
	}

	// Track whether the resolved template itself is what supplies the "shell"
	// harness config (when neither request nor project annotation set one).
	templateSuppliedShellHC := templateSuppliesShellHarnessConfig(resolvedTemplate, agent, project)

	// Apply project-level defaults, hub operational defaults, and the
	// template/harness-config derivation pipeline. See deriveAgentConfig.
	// It fails only when workspace storage did not respond; that is answered
	// with 503 here, before any quota reservation or agent row exists.
	if err := s.deriveAgentConfig(ctx, agent, project, resolvedTemplate); err != nil {
		if writeHarnessConfigNotActive(w, err) {
			return
		}
		if errors.Is(err, errNoAuthFallbackRefused) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, errNoAuthFallbackRefused.Error(), nil)
			return
		}
		if !writeWorkspaceStorageUnavailable(w, err) {
			InternalError(w)
		}
		return
	}

	edgeDelegatorType := store.DelegationPrincipalUser
	if GetAgentIdentityFromContext(ctx) != nil {
		edgeDelegatorType = store.DelegationPrincipalAgent
	}

	// Shell execution container admission (ptone/scion#8812 §3.2, §3.4 S6, §7).
	if denial := s.checkShellAgentCreateAdmission(agent, shellAgentCreateOpts{
		IsHumanPrincipal:        isHumanShellCreatePrincipal(GetIdentityFromContext(ctx), edgeDelegatorType),
		TemplateExplicit:        templateExplicit,
		TemplateSuppliedShellHC: templateSuppliedShellHC,
	}); denial != nil {
		denial.write(w)
		return
	}

	// Post-derivation GCP identity override (ptone/scion#8812 §14): after
	// deriveAgentConfig has resolved every harness-config tier (request,
	// project annotation, hub default), discard any defaulted GCP identity on
	// an execution container and force explicit "block" unless the owner
	// explicitly requested req.GCPIdentity.
	if isShellAgent(agent) && req.GCPIdentity == nil {
		forceShellGCPBlock(agent)
		saOrigin = ""
		defaultIdentityTier = nil
		defaultIdentityMode = ""
	}

	// Raw-token budget & unmeasured-harness admission gate (Tokenomics P3.2 B1).
	// Checked before reserving broker/project slots or committing the agent row;
	// skipped for ProvisionOnly=true since no container is launched yet.
	if !req.ProvisionOnly {
		if err := s.checkTokenBudgetAdmission(ctx, agent, project); err != nil {
			if !writeTokenBudgetAdmissionError(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
	}

	// Quota enforcement, in order:
	//  1. Per-broker agent ceiling (ptone/scion#1303). Exceeding the ceiling
	//     must reject the create outright — before any per-project
	//     reservation, before store.CreateAgent, and well before broker
	//     dispatch — so a caller past the ceiling never gets a 201 that host
	//     resource exhaustion (OOM/SIGBUS cascade destroying the whole
	//     Instance the broker runs on) then makes good on seconds later. This
	//     is a safety gate on the infrastructure that spawns agent
	//     containers, so it is scoped to the resolved runtime broker
	//     (QuotaScopeBroker) rather than to the creator or the project: every
	//     create dispatched to the same broker competes for the same
	//     counter, regardless of who created it or which project it lands
	//     in, and a different broker (a different host, with its own
	//     capacity) has its own independent counter. Skipped entirely when
	//     runtimeBrokerID is empty (hub-direct managed agents that run
	//     without a runtime broker) — there is no broker capacity to guard,
	//     and reserving against scope_id="" would create a bogus shared
	//     bucket that every hub-direct agent competes for.
	//  2. Per-project agent limit, as before — a fairness quota, unrelated in
	//     scope and purpose to the safety gate above.
	// If step 2 fails we must roll back step 1's reservation ourselves: we
	// have not reached store.CreateAgent yet, so its failure-path Release
	// below never runs for this response.
	// Once every live hub replica advertises launch_commit_quota_v1
	// (ptone/scion#2028), non-managed broker creates reserve quota at launch
	// commit inside createUnderClaim instead of at create time, so
	// ProvisionOnly, WorkspaceBootstrap, GatherEnv 202, and no-dispatcher
	// rows hold zero slots until launched. Hub-direct managed agents never
	// enter createUnderClaim and still reserve project quota here.
	if req.ManagedAgent || !s.launchCommitQuotaAllowed(ctx) {
		if runtimeBrokerID != "" {
			if !s.checkAndReserveQuota(ctx, w, store.LimitMaxAgentsPerBroker, runtimeBrokerID, store.QuotaScopeBroker, runtimeBrokerID, agent.ID) {
				return
			}
			// The broker's shared budget is charged with the count slot
			// (checkAndReserveBrokerQuota does both for launch-commit
			// reserves); a refusal rolls the slot back.
			if _, err := agentBudgetAdmit(ctx, s, withBroker(agent, runtimeBrokerID)); err != nil {
				s.releaseAgentQuotas(ctx, agent.ID, runtimeBrokerID)
				writeQuotaReserveError(w, store.LimitMaxAgentsPerBroker, err)
				return
			}
		}
		if !s.checkAndReserveQuota(ctx, w, store.LimitMaxAgentsPerProject, createdBy, store.QuotaScopeProject, projectID, agent.ID) {
			s.releaseAgentQuotas(ctx, agent.ID, runtimeBrokerID)
			return
		}
	}

	// The agent row, identity keys, delegation edge (with the frozen
	// provenance and ceiling), the create audit record and the optional
	// notification subscription commit in one transaction, or none do.
	createAudit := &store.MutationAuditRecord{
		MutationType:      mutationTypeAgentDelegation,
		CanDelegateResult: "allow",
		CanDelegateReason: delegateDecision.Reason,
		AfterSummary:      createAuditAfterSummaryWithSecrets(validatedSecrets),
	}
	if (agent.AppliedConfig != nil && agent.AppliedConfig.GitHubTokenPreference != "") ||
		agentRoleSource != "" || roleLadder != "" || tokenSource != "" {
		summary := map[string]any{}
		if createAudit.AfterSummary != "" {
			_ = json.Unmarshal([]byte(createAudit.AfterSummary), &summary)
		}
		if agent.AppliedConfig != nil && agent.AppliedConfig.GitHubTokenPreference != "" {
			summary["github_token_preference"] = agent.AppliedConfig.GitHubTokenPreference
		}
		if effectiveRole != "" {
			summary["agent_role"] = string(effectiveRole)
		}
		if agentRoleSource != "" {
			summary["agent_role_source"] = agentRoleSource
		}
		if roleLadder != "" {
			summary["role_ladder"] = roleLadder
		}
		if tokenSource != "" {
			summary["token_source"] = tokenSource
		}
		if summaryBytes, mErr := json.Marshal(summary); mErr == nil {
			createAudit.AfterSummary = string(summaryBytes)
		}
	}
	var subscription *store.NotificationSubscription
	if req.Notify {
		subscription = newNotifySubscription(projectID, notifySubscriberType, notifySubscriberID, createdBy)
	}
	if err := s.commitAgentCreate(ctx, agentCreateWrite{
		Ceiling:    edgeCeiling,
		Provenance: edgeProvenance,
		Agent:      agent,
		Slug:       slug,
		Edge: &store.DelegationEdge{
			DelegatorType: edgeDelegatorType,
			DelegatorID:   createdBy,
			DelegateType:  store.DelegationPrincipalAgent,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       projectID,
			Role:          string(effectiveRole),
			Active:        true,
		},
		Audit:        createAudit,
		Subscription: subscription,
		SAOrigin:     saOrigin,
	}); err != nil {
		s.releaseAgentQuotas(ctx, agent.ID, runtimeBrokerID)
		if errors.Is(err, store.ErrQuotaExceeded) || errors.Is(err, ErrQuotaLockContention) {
			writeQuotaReserveError(w, store.LimitMaxNeverSuspendAgentsPerProject, err)
			return
		}
		if errors.Is(err, store.ErrStaleParentRun) {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"cannot create child agent: parent run credentials are stale or mismatched", nil)
			return
		}
		if errors.Is(err, store.ErrInvalidParentOrigin) {
			BadRequest(w, "cannot create child agent: invalid parent quota origin")
			return
		}
		if errors.Is(err, errInvalidDisplayName) {
			writeError(w, http.StatusBadRequest, "invalid_name", err.Error(), nil)
			return
		}
		if errors.Is(err, errAgentOwnerUserMissing) {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"cannot create the agent: the user or agent it belongs to no longer exists", nil)
			return
		}
		if errors.Is(err, errAgentOwnerUserDeleting) {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"cannot create the agent: the user it belongs to is being deleted", nil)
			return
		}
		if errors.Is(err, errAgentGuardUserLookup) {
			slog.ErrorContext(ctx, "agent create: guard user lookup failed", "error", err)
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Could not verify the agent's owner; retry", nil)
			return
		}
		if errors.Is(err, errAgentCreateWriteInvalid) {
			slog.ErrorContext(ctx, "agent create: incomplete create write", "error", err)
			InternalError(w)
			return
		}
		if writeFixtureRootError(w, err) {
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	// cleanup rolls back the committed create through compensateAgentCreate
	// (see cleanupFailedCreate) and reports a compensation correlation ID,
	// or "" when the rollback succeeded.
	// The caller supplies the stage, the cause and the per-site steps.
	// The row is removed only if no delete holds it (ptone/scion#3958); when
	// one does, the row, its edge and its quotas are left to that delete.
	// Sites that write a plain create answer use failCreate below; the
	// managed and workspace-record sites pass DeleteWon themselves.
	cleanup := func(rb createRollback) string {
		rb.Agent = agent
		rb.RuntimeBrokerID = runtimeBrokerID
		rb.CreateAuditID = createAudit.ID
		return s.cleanupFailedCreate(ctx, rb)
	}
	// failCreate rolls back the committed create (cleanup) and writes the
	// create's answer. When a delete holds the row, or removed it, the
	// delete owns the agent and the create answers 409 delete_in_progress
	// with details.agentId (writeDeletedDuringCreate), as the managed and
	// workspace-record sites do, also when the rollback's fallback ran
	// (ptone/scion#4061). A failure that is itself the delete's claim
	// (store.ErrDeleteInProgress) keeps its own delete_in_progress answer
	// (deleteInProgressRefusal). Otherwise the answer is writeOriginal, or
	// the 500 with a correlation ID when the rollback did not complete
	// (writeCreateFailure).
	failCreate := func(rb createRollback, writeOriginal func()) {
		deleteWon := false
		rb.DeleteWon = &deleteWon
		corrID := cleanup(rb)
		if deleteWon {
			if errors.Is(rb.Cause, store.ErrDeleteInProgress) {
				deleteInProgressRefusal(agent.ID).write(w)
				return
			}
			writeDeletedDuringCreate(w, agent.ID, nil)
			return
		}
		writeCreateFailure(w, corrID, writeOriginal)
	}

	if req.Avatar != nil && s.avatarService != nil {
		if _, err := s.avatarService.SetExplicit(ctx, agent.ProjectID, agent.ID, *req.Avatar); err != nil {
			failCreate(createRollback{Stage: createStageStorage, Cause: err}, func() {
				writeErrorFromErr(w, err, "")
			})
			return
		}
	} else if resolvedTemplate != nil && resolvedTemplate.AgentConfig != nil && resolvedTemplate.AgentConfig.Avatar != nil && s.avatarService != nil {
		if _, _, err := s.avatarService.ApplyTemplateAvatar(ctx, agent.ProjectID, agent.ID, createdBy, resolvedTemplate.AgentConfig.Avatar); err != nil {
			slog.WarnContext(ctx, "agent create: template avatar application failed; falling back to Hub assignment",
				"agent_id", agent.ID, "template", resolvedTemplate.Slug, "error", err)
		}
	}
	agent.Avatar = resolveAgentAvatar(ctx, s, agent)

	// Carry over any agent-scoped secrets from an env-gather recreated agent
	// onto the new agent ID before dispatch. On failure, restoreCarriedAgentSecrets
	// cleans up any partially written secrets and failCreate rolls back the
	// new agent row so no orphaned values remain.
	if len(carriedAgentSecrets) > 0 {
		if err := s.restoreCarriedAgentSecrets(ctx, agent, carriedAgentSecrets); err != nil {
			failCreate(createRollback{Stage: createStageStorage, Cause: err}, func() {
				writeErrorFromErr(w, err, "")
			})
			return
		}
	}

	// Store create-time agent secrets after commit and before dispatch (design
	// §4.5 steps 3–4). On any write failure, best-effort delete what was
	// written, hard-delete the new agent via failCreate, and return 503.
	if len(validatedSecrets) > 0 {
		if err := s.storeCreateAgentSecrets(ctx, agent, validatedSecrets, secretCreatorAttribution(ctx, createdBy), true); err != nil {
			if errors.Is(err, errAgentDeletedDuringSecretWrite) {
				// Agent was deleted while create-time secrets were being written.
				// storeCreateAgentSecrets already compensated the written secrets;
				// answer as a lost delete race (409 delete_in_progress).
				writeDeletedDuringCreate(w, agent.ID, nil)
				return
			}
			slog.ErrorContext(ctx, "agent create: failed to store create-time agent secrets; rolling back agent",
				"agent_id", agent.ID, "error", err)
			failCreate(createRollback{Stage: createStageSecrets, Cause: err}, func() {
				writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, createAgentSecretsStoreFailedMessage, nil)
			})
			return
		}
	}

	// Empty-per-agent agents start in an empty private directory (design
	// #2703), so a workspace bootstrap upload from the CLI's local directory
	// is ignored with a warning rather than rejected: a 400 would break
	// `scion start` run from a linked non-git directory.
	var warnings []string
	if brokerSel.HubDefaultFallback != "" {
		warnings = append(warnings, brokerSel.HubDefaultFallback)
	}
	if roleCapWarn != "" {
		s.agentLifecycleLog.Info("Agent role capped by UAT delegation ceiling",
			"agent_id", agent.ID, "project_id", project.ID, "effective_role", effectiveRole, "warning", roleCapWarn)
		warnings = append(warnings, roleCapWarn)
	}
	if project.IsEmptyPerAgent() {
		if len(req.WorkspaceFiles) > 0 {
			s.agentLifecycleLog.Warn("Ignoring workspace files for empty-per-agent project",
				"agent_id", agent.ID, "project_id", project.ID, "files", len(req.WorkspaceFiles))
			warnings = append(warnings, api.WarningEmptyPerAgentWorkspaceFilesIgnored)
			req.WorkspaceFiles = nil
		}
		req.WorkspaceBootstrapCapable = false
	}

	// Start the optional, fail-open template drift check concurrently so it
	// overlaps with the remaining create/dispatch work under its 2s budget.
	driftCh, driftCancel := s.startTemplateDriftCheck(ctx, project, resolvedTemplate, agent.ID)
	defer driftCancel()

	// Workspace bootstrap mode:
	//   - Two-phase (preferred): CLI sends WorkspaceBootstrapCapable: true
	//     without walking or sending WorkspaceFiles. If the target broker
	//     cannot access the workspace directly, Hub creates the agent in
	//     PhaseProvisioning and returns WorkspaceUploadRequired: true so the
	//     CLI walks and uploads via sync-to / sync-to/finalize.
	//   - Legacy inline: older CLIs send WorkspaceFiles directly on create,
	//     and Hub returns signed UploadURLs immediately.
	//
	// Exception: if the target broker has a LocalPath for this project, is the
	// embedded co-located broker, or shares the Hub's configured shared
	// workspace storage backend, the broker can access the workspace directly
	// — skip bootstrap upload and fall through to normal dispatch. Hub-direct
	// managed agents also skip workspace bootstrap.
	needsInlineBootstrap := len(req.WorkspaceFiles) > 0
	needsTwoPhaseBootstrap := !needsInlineBootstrap && req.WorkspaceBootstrapCapable && project.GitRemote == ""
	if !req.ManagedAgent && req.Task != "" && (needsInlineBootstrap || needsTwoPhaseBootstrap) {
		// Check if the target broker has direct filesystem access to this project
		hasLocalPath := false
		if runtimeBrokerID != "" {
			provider, err := s.store.GetProjectProvider(ctx, projectID, runtimeBrokerID)
			if err == nil && provider.LocalPath != "" {
				hasLocalPath = true
				s.agentLifecycleLog.Debug("Workspace bootstrap: broker has local path, skipping upload",
					"agent_id", agent.ID,
					"broker", runtimeBrokerID, "localPath", provider.LocalPath)
			}
		}
		sharesBackend := brokerSharesWorkspaceBackend(ctx, s, runtimeBrokerID)
		if sharesBackend {
			s.agentLifecycleLog.Debug("Workspace bootstrap: broker shares workspace backend, skipping upload",
				"agent_id", agent.ID,
				"broker", runtimeBrokerID)
		}

		// On a shared-backend Hub, a remote broker without the shared backend
		// for a project that mounts the Hub workspace must fall through to
		// remoteBrokerWorkspaceRefusal (409) instead of entering two-phase upload.
		sharedBackendMismatch := needsTwoPhaseBootstrap && s.workspaceBackendShared() && mountsHubProjectWorkspace(project)

		if !hasLocalPath && !s.isEmbeddedBroker(runtimeBrokerID) && !sharesBackend && !sharedBackendMismatch {
			if len(createHomeFilesFromContext(ctx)) > 0 {
				failCreate(createRollback{Stage: createStageStorage, Cause: ErrHomeFilesCreateNotDeferrable}, func() {
					writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, "homeFiles create cannot defer to workspace bootstrap upload", nil)
				})
				return
			}
			stor := s.GetStorage()
			// Both failures below come after the row and reservations were
			// written but before any dispatch: nothing to delete on a broker
			// (nil deleteRuntime) and no credential minted yet (minting happens
			// in the dispatcher), so no revoke.
			if stor == nil {
				failCreate(createRollback{Stage: createStageStorage, Cause: errors.New("storage not configured for workspace bootstrap")}, func() { RuntimeError(w, "Storage not configured for workspace bootstrap") })
				return
			}

			var (
				uploadURLs    []transfer.UploadURLInfo
				existingFiles []string
				expires       *time.Time
			)
			if needsInlineBootstrap {
				storagePath := storage.WorkspaceStoragePath(s.HubID(), agent.ProjectID, agent.ID)
				var err error
				uploadURLs, existingFiles, err = generateWorkspaceUploadURLs(ctx, stor, storagePath, req.WorkspaceFiles)
				if err != nil {
					// The object-store detail goes to the server log only; the
					// response and the persisted rollback record carry fixed text.
					slog.ErrorContext(ctx, "agent create: workspace upload URLs failed", "agent_id", agent.ID, "error", upstreamText(err.Error()))
					failCreate(createRollback{Stage: createStageUploadURL, Cause: errWorkspaceUploadURLs}, func() { RuntimeError(w, "Failed to generate upload URLs") })
					return
				}
				exp := time.Now().Add(SignedURLExpiry)
				expires = &exp
			}

			// Set agent to provisioning phase (not dispatched yet)
			agent.Phase = string(state.PhaseProvisioning)
			if err := s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase: string(state.PhaseProvisioning),
			}); err != nil {
				s.agentLifecycleLog.Warn("Failed to update agent status to provisioning", "agent_id", agent.ID, "error", err)
			}

			// A delete that won the race answers 409, as the synchronous
			// broker create does (ptone/scion#3099, ptone/scion#3454): no
			// agent body and no upload URLs, so the client does not upload
			// to a deleted agent. Nothing was dispatched, so there is
			// nothing to compensate; the signed URLs simply go unused.
			if !s.publishAgentCreatedIfLive(ctx, agent) {
				s.agentLifecycleLog.Info("Hub: agent was deleted while it was being created (workspace bootstrap); answering 409",
					"agent_id", agent.ID, "agent", agent.Name)
				writeDeletedDuringCreate(w, agent.ID, nil)
				return
			}

			s.enrichAgent(ctx, agent, project, nil)

			if len(existingFiles) > 0 {
				s.agentLifecycleLog.Debug("Workspace bootstrap: files already in storage", "agent_id", agent.ID, "count", len(existingFiles))
			}

			if w := awaitTemplateDriftWarning(driftCh); w != "" {
				warnings = append(warnings, w)
			}

			writeJSON(w, http.StatusCreated, CreateAgentResponse{
				Agent:                   redactedAgentCopy(ctx, s, agent),
				Warnings:                warnings,
				UploadURLs:              uploadURLs,
				Expires:                 expires,
				WorkspaceUploadRequired: needsTwoPhaseBootstrap,
				TrajectoryCapture:       s.trajectoryCaptureStatusForProject(ctx, project),
				BrokerSelectionTier:     brokerSel.Tier,
			})
			return
		}
	}

	// Linked non-git projects on a local-backend hub dispatched to a remote
	// broker without a linked local path require workspace bootstrap upload.
	// If there is nothing to upload (no workspace files or no task), refuse
	// before dispatching so no broker-side state is created (ptone/scion#6935).
	if !req.ManagedAgent && !project.IsEmptyPerAgent() && s.workspaceOnRemoteBrokers(project) &&
		runtimeBrokerID != "" && !s.isEmbeddedBroker(runtimeBrokerID) &&
		(len(req.WorkspaceFiles) == 0 || req.Task == "") {
		hasLocalPath := false
		if provider, err := s.store.GetProjectProvider(ctx, projectID, runtimeBrokerID); err == nil && provider.LocalPath != "" {
			hasLocalPath = true
		}
		if !hasLocalPath {
			const msg = "This project is not a git repository and the selected broker has no local copy of it, " +
				"so the workspace must be uploaded from your machine. " +
				"Run `scion start <agent> \"<task>\"` from the project directory, " +
				"link the project on that broker, or use a per-agent workspace mode."
			s.agentLifecycleLog.Warn("Linked non-git project on remote broker without local path has nothing to upload; failing agent create",
				"agent_id", agent.ID, "project_id", project.ID, "broker_id", runtimeBrokerID,
				"has_task", req.Task != "", "workspace_files", len(req.WorkspaceFiles))
			// The agent row and quotas exist, nothing has been dispatched
			// (nil DeleteRuntime) and no credential has been minted (no
			// revoke), as for the other pre-dispatch failures.
			failCreate(createRollback{Stage: createStageWorkspaceStorage, Cause: errors.New("linked non-git project on remote broker without local path has nothing to upload")}, func() {
				ValidationError(w, msg, nil)
			})
			return
		}
	}

	// Hub-managed and shared-workspace projects: agents mount the project
	// workspace the hub serves, which lives on the hub's workspace storage.
	// A remote broker can reach it only through the same shared storage.
	// A remote broker without it is refused with 409 before dispatch;
	// clone-per-agent and empty-per-agent are unaffected.
	if !req.ManagedAgent && mountsHubProjectWorkspace(project) && runtimeBrokerID != "" && !s.isEmbeddedBroker(runtimeBrokerID) {
		if msg, refused := s.remoteBrokerWorkspaceRefusal(ctx, project, runtimeBrokerID); refused {
			s.agentLifecycleLog.Warn("Remote runtime broker cannot reach the project workspace; failing agent create",
				"agent_id", agent.ID, "project_id", project.ID, "broker_id", runtimeBrokerID)
			// The agent row and quotas exist, nothing has been dispatched
			// (nil DeleteRuntime) and no credential has been minted (no
			// revoke), as for the other pre-dispatch failures.
			failCreate(createRollback{Stage: createStageWorkspaceStorage, Cause: errors.New(msg)}, func() {
				writeError(w, http.StatusConflict, ErrCodeConflict, msg, nil)
			})
			return
		}
	}

	// Managed agent path: bypass broker dispatch entirely and handle directly.
	if req.ManagedAgent {
		logAttrs := []any{"agent_id", agent.ID, "agent", agent.Name, "elapsed", time.Since(hubCreateStart).String()}
		if parentRole != "" {
			logAttrs = append(logAttrs, "parent_agent_role", string(parentRole))
		}
		s.agentLifecycleLog.Info("Hub: managed agent create (hub-direct)",
			logAttrs...)

		task := ""
		if agent.AppliedConfig != nil {
			task = agent.AppliedConfig.Task
		}
		if err := s.managedAgentCreate(ctx, agent, task); err != nil {
			// managedAgentCreate mints no agent credential: nothing to revoke.
			// The row is removed only if no delete holds it (DeleteWon); a
			// delete that holds it or removed it wins, and the create
			// answers 409 as a delete that won does (ptone/scion#3454). No
			// interaction ID was recorded, so there is nothing to report.
			deleteWon := false
			corrID := cleanup(createRollback{Stage: createStageManaged, Cause: err, DeleteWon: &deleteWon, DeleteRuntime: func(cctx context.Context) error {
				return s.managedAgentDelete(cctx, agent)
			}})
			if deleteWon {
				writeDeletedDuringCreate(w, agent.ID, nil)
				return
			}
			writeCreateFailure(w, corrID, func() { RuntimeError(w, "Failed to create managed agent: "+err.Error()) })
			return
		}

		agent.Phase = string(state.PhaseRunning)
		if task == "" {
			agent.Activity = "waiting_for_input"
		} else {
			agent.Activity = "working"
		}
		stored, err := s.updateManagedAgentAfterCreate(ctx, agent)
		if err != nil {
			s.agentLifecycleLog.Warn("Failed to update managed agent after create", "agent_id", agent.ID, "error", err)
			// Without this write the row has neither the managed Runtime
			// nor the interaction ID, so a later delete could not stop the
			// interaction (ptone/scion#3557). Fail the create: stop the
			// interaction, then roll back the row, its edge and its quotas.
			// The row is removed only if no delete holds it, decided in the
			// rollback's own transaction (DeleteWon); a delete that holds it
			// or removed it wins, and the create answers 409 as below.
			var stop managedCreateStop
			deleteWon := false
			corrID := cleanup(createRollback{Stage: createStageManagedRecord, Cause: err, DeleteWon: &deleteWon, DeleteRuntime: func(cctx context.Context) error {
				stop = s.stopManagedCreateInteraction(cctx, agent, false)
				return nil
			}})
			if deleteWon {
				// Nothing of the create's records was removed: the delete
				// owns them.
				writeDeletedDuringCreate(w, agent.ID, stop.warnings(managedCreateDeleteWon))
				return
			}
			writeManagedCreateUnrecorded(w, agent.ID, corrID, stop.warnings(managedCreateUnrecorded))
			return
		}
		// After a retried write, continue with the row as stored: the
		// created publish and the 201 body answer from it.
		agent = stored

		// A delete that won the race answers 409 with no agent body, as
		// the synchronous broker create does (ptone/scion#3099,
		// ptone/scion#3454).
		if !s.publishAgentCreatedIfLive(ctx, agent) {
			s.agentLifecycleLog.Info("Hub: managed agent was deleted while it was being created; answering 409",
				"agent_id", agent.ID, "agent", agent.Name)
			// recorded=true: a failed post-create write returned above, so
			// the write landed before the delete's claim and the delete's
			// row names the interaction; the delete stops it.
			writeDeletedDuringCreate(w, agent.ID, s.compensateManagedCreate(ctx, agent, true))
			return
		}
		// A concurrent stop or error landed before the post-create write
		// recorded the interaction, so its own stop could not find it:
		// only a retried write keeps such a terminal phase (mergeManagedCreate).
		// Stop the interaction here, after the write, so a failed stop
		// still leaves a row that names it (ptone/scion#3746).
		if isTerminalAgentPhase(agent.Phase) {
			if agent.Annotations[annotationInteractionID] != "" {
				s.agentLifecycleLog.Info("Hub: managed agent was stopped while it was being created; stopping its interaction",
					"agent_id", agent.ID, "agent", agent.Name, "phase", agent.Phase)
			}
			s.stopManagedCreateInteraction(ctx, agent, false)
		}
		s.enrichAgent(ctx, agent, project, nil)

		if w := awaitTemplateDriftWarning(driftCh); w != "" {
			warnings = append(warnings, w)
		}

		writeJSON(w, http.StatusCreated, CreateAgentResponse{
			Agent:             redactedAgentCopy(ctx, s, agent),
			Warnings:          warnings,
			TrajectoryCapture: s.trajectoryCaptureStatusForProject(ctx, project),
		})
		return
	}

	// Dispatch to runtime broker if available.
	// Unless provision-only is requested, do a full create+start via DispatchAgentCreate.
	// Otherwise provision only — set up dirs, worktree, templates without launching the container.
	preDispatchAttrs := []any{"agent_id", agent.ID, "agent", agent.Name, "elapsed", time.Since(hubCreateStart).String()}
	if parentRole != "" {
		preDispatchAttrs = append(preDispatchAttrs, "parent_agent_role", string(parentRole))
	}
	s.agentLifecycleLog.Info("Hub: pre-dispatch setup complete",
		preDispatchAttrs...)
	// From here the launch no longer follows the client (ptone/scion#1961):
	// a client that gives up mid-dispatch must not cancel the broker launch,
	// the post-dispatch phase writes, or a real failure's rollback. Each
	// dispatch below is bounded by syncDispatch instead.
	ctx = detachLaunchFromClient(ctx)
	// On the synchronous outcome the response waits on that dispatch for up
	// to syncDispatchTimeout, longer than the default WriteTimeout of the
	// serving listener: extend this request's write deadline to cover it,
	// so a slow launch that succeeds is not answered with a dropped
	// connection (ptone/scion#3850). The extension also runs when the
	// broker accepts the create for asynchronous launch; that response is
	// written promptly, so the longer deadline is harmless there.
	if s.GetDispatcher() != nil {
		extendWriteDeadlineForSyncDispatch(ctx, w, s.config.WriteTimeout)
	}
	// acceptedLaunch is set when the broker accepted the create for
	// asynchronous launch; the launch then reports back to the hub, which
	// handles a delete that won the race (see compensateLandedRun).
	acceptedLaunch := false
	var provisioned *bool
	if dispatcher := s.GetDispatcher(); dispatcher != nil {
		// A create is a start, unless it only provisions. A create-and-start
		// runs under a start claim (createUnderClaim), which records run
		// intent running; a provision-only create records stopped.
		if req.ProvisionOnly {
			if _, err := s.recordRunIntent(ctx, agent, store.RunIntentStopped); err != nil {
				failCreate(createRollback{Stage: createStageRunIntent, Cause: err}, func() { writeRunIntentError(w, err, agent.ID) })
				return
			}
		}
		if !req.ProvisionOnly {
			// Use env-gather dispatch if requested
			if req.GatherEnv {
				s.agentLifecycleLog.Debug("Hub: env-gather requested, using DispatchAgentCreateWithGather",
					"agent_id", agent.ID,
					"agent", agent.Name, "broker", agent.RuntimeBrokerID)
				// The create runs under its start claim; the dispatch is bounded
				// by syncDispatch, derived from the claim's context.
				// An unknown outcome keeps the agent (keepUnknownOutcomeStart),
				// so the dispatch keeps the credential it mints on one.
				created, err := s.createUnderClaim(withKeepCredentialOnUnknownOutcome(ctx), agent, createClaimOpts{
					ReserveQuota:     true,
					GatherEnv:        true,
					PreserveTerminal: true,
				}, func(ctx context.Context) (out *CreateDispatchResult, err error) {
					err = syncDispatch(ctx, func(dctx context.Context) error {
						out, err = dispatcher.DispatchAgentCreateWithGather(dctx, agent)
						return err
					})
					return out, err
				})
				envReqs := created.EnvRequirements()
				if errors.Is(err, ErrLaunchInvalidPhase) {
					// A stop or delete reached the record before the launch
					// began. Nothing was sent to the broker; the record is
					// left to that operation.
					writeLaunchInvalidPhase(w, err, agent.ID)
					return
				} else if errors.Is(err, errStartClaimWrite) {
					// The start claim (this create's run-intent write)
					// failed, or a delete holds the row: nothing was
					// dispatched. Rolled back as a failed intent write.
					failCreate(createRollback{Stage: createStageRunIntent, Cause: err}, func() { writeRunIntentError(w, err, agent.ID) })
					return
				} else if !errors.Is(err, store.ErrDeleteInProgress) && s.writeStartClaimError(ctx, w, err, agent.ID) {
					// Refused by the start claim before dispatch (held, or
					// not eligible), or the claim was lost while the create
					// ran: a stop superseded it, and whatever was
					// dispatched now belongs to that stop and the
					// start-claim reaper. Either way the record is kept,
					// not cleaned up as a failed create. A delete that
					// claimed the row during the dispatch is a dispatch
					// failure, cleaned up below.
					return
				} else if isUnknownDispatchOutcome(err) && !errors.Is(err, store.ErrDeleteInProgress) {
					// The broker may still be starting the agent (the
					// dispatch deadline, or no answer to a sent request):
					// keep it for the start-claim reaper instead of
					// rolling it back (ptone/scion#4817).
					s.keepUnknownOutcomeStart(ctx, w, agent, createStageDispatchEnvGather, err, createAudit.ID, true, dispatchWarns.Warnings())
					return
				} else if isStartQuotaError(err) {
					failCreate(createRollback{Stage: createStageDispatchEnvGather, Cause: err, DeleteRuntime: nil}, func() {
						writeStartQuotaError(w, err)
					})
					return
				} else if err != nil {
					// Dispatch failed — clean up provisioned files on the broker
					// and delete the agent record so orphaned local files don't
					// trigger spurious sync-registration attempts. No revoke here:
					// DispatchAgentCreateWithGather already revoked any credential
					// it minted on this error return.
					failCreate(createRollback{Stage: createStageDispatchEnvGather, Cause: err, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
						if !s.relayProjectPathRefusal(ctx, w, agent, err) {
							dispatchCreateErrorResponseForBroker(w, err, agent.ID, defaultIdentityTier, defaultIdentityMode, resolvedBroker)
						}
					})
					return
				} else if created.AcceptedLaunch() != nil {
					// Accepted for asynchronous launch: the row is already
					// provisioning; persist only the non-status fields.
					acceptedLaunch = true
					warnings = append(warnings, s.adoptAcceptedLaunch(ctx, agent)...)
				} else if envReqs != nil {
					if len(envReqs.Needs) > 0 && len(filterInstallationEnvGatherKeys(agent, envReqs.Needs)) == 0 {
						// Broker answered 202 (agent not started, waiting on finalize-env)
						// requesting only blocked GitHub token keys for an installation-only
						// agent. Fail closed rather than returning an empty needs list.
						failCreate(createRollback{Stage: createStageMissingEnv, Cause: ErrBrokerRequestedBlockedGitHubEnv, RevokeCredentials: true, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
							writeError(w, http.StatusBadGateway, ErrCodeRuntimeError, ErrBrokerRequestedBlockedGitHubEnv.Error(), nil)
						})
						return
					}
					// Broker returned 202: needs env gather
					agent.Phase = string(state.PhaseProvisioning)
					if err := s.updateAgentAfterDispatch(ctx, agent); err != nil {
						s.agentLifecycleLog.Warn("Failed to update agent phase for env-gather", "agent_id", agent.ID, "error", err)
					}

					// A delete that won the race answers 409, as the
					// final publish below does (ptone/scion#3099): no
					// env should be gathered for a deleted agent.
					if !s.publishAgentCreatedIfLive(ctx, agent) {
						s.agentLifecycleLog.Info("Hub: agent was deleted while it was being created; answering 409",
							"agent_id", agent.ID, "agent", agent.Name)
						writeDeletedDuringCreate(w, agent.ID, dispatchWarns.Warnings())
						return
					}

					s.enrichAgent(ctx, agent, project, nil)
					hubEnvGather := s.buildEnvGatherResponse(ctx, agent, envReqs)

					if w := awaitTemplateDriftWarning(driftCh); w != "" {
						warnings = append(warnings, w)
					}

					writeJSON(w, http.StatusAccepted, CreateAgentResponse{
						Agent:               redactedAgentCopy(ctx, s, agent),
						Warnings:            append(warnings, dispatchWarns.Warnings()...),
						EnvGather:           hubEnvGather,
						TrajectoryCapture:   s.trajectoryCaptureStatusForProject(ctx, project),
						BrokerSelectionTier: brokerSel.Tier,
					})
					return
				}
			} else {
				// The create runs under its start claim; the dispatch is bounded
				// by syncDispatch, derived from the claim's context.
				// An unknown outcome keeps the agent (keepUnknownOutcomeStart),
				// so the dispatch keeps the credential it mints on one.
				created, err := s.createUnderClaim(withKeepCredentialOnUnknownOutcome(ctx), agent, createClaimOpts{
					ReserveQuota:     true,
					PreserveTerminal: true,
				}, func(ctx context.Context) (out *CreateDispatchResult, err error) {
					err = syncDispatch(ctx, func(dctx context.Context) error {
						out, err = dispatcher.DispatchAgentCreateWithGather(dctx, agent)
						return err
					})
					return out, err
				})
				envReqs := created.EnvRequirements()
				if errors.Is(err, ErrLaunchInvalidPhase) {
					// A stop or delete reached the record before the launch
					// began. Nothing was sent to the broker; the record is
					// left to that operation.
					writeLaunchInvalidPhase(w, err, agent.ID)
					return
				} else if errors.Is(err, errStartClaimWrite) {
					// The start claim (this create's run-intent write)
					// failed, or a delete holds the row: nothing was
					// dispatched. Rolled back as a failed intent write.
					failCreate(createRollback{Stage: createStageRunIntent, Cause: err}, func() { writeRunIntentError(w, err, agent.ID) })
					return
				} else if !errors.Is(err, store.ErrDeleteInProgress) && s.writeStartClaimError(ctx, w, err, agent.ID) {
					// Refused by the start claim before dispatch (held, or
					// not eligible), or the claim was lost while the create
					// ran: a stop superseded it, and whatever was
					// dispatched now belongs to that stop and the
					// start-claim reaper. Either way the record is kept,
					// not cleaned up as a failed create. A delete that
					// claimed the row during the dispatch is a dispatch
					// failure, cleaned up below.
					return
				} else if isUnknownDispatchOutcome(err) && !errors.Is(err, store.ErrDeleteInProgress) {
					// The broker may still be starting the agent (the
					// dispatch deadline, or no answer to a sent request):
					// keep it for the start-claim reaper instead of
					// rolling it back (ptone/scion#4817).
					s.keepUnknownOutcomeStart(ctx, w, agent, createStageDispatch, err, createAudit.ID, true, dispatchWarns.Warnings())
					return
				} else if isStartQuotaError(err) {
					failCreate(createRollback{Stage: createStageDispatch, Cause: err, DeleteRuntime: nil}, func() {
						writeStartQuotaError(w, err)
					})
					return
				} else if err != nil {
					// Dispatch failed — clean up provisioned files on the broker
					// and delete the agent record so orphaned local files don't
					// trigger spurious sync-registration attempts. No revoke here:
					// DispatchAgentCreateWithGather already revoked any credential
					// it minted on this error return.
					failCreate(createRollback{Stage: createStageDispatch, Cause: err, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
						if !s.relayProjectPathRefusal(ctx, w, agent, err) {
							dispatchCreateErrorResponseForBroker(w, err, agent.ID, defaultIdentityTier, defaultIdentityMode, resolvedBroker)
						}
					})
					return
				} else if created.AcceptedLaunch() != nil {
					// Accepted for asynchronous launch: the row is already
					// provisioning; persist only the non-status fields.
					acceptedLaunch = true
					warnings = append(warnings, s.adoptAcceptedLaunch(ctx, agent)...)
				} else if envReqs != nil && len(envReqs.Needs) > 0 {
					filteredNeeds := filterInstallationEnvGatherKeys(agent, envReqs.Needs)
					if len(filteredNeeds) == 0 {
						// Broker answered 202 (agent not started, waiting on finalize-env)
						// requesting only blocked GitHub token keys for an installation-only
						// agent. Fail closed rather than treating the unstarted response as
						// success; rollback revokes any minted credential and removes the row.
						failCreate(createRollback{Stage: createStageMissingEnv, Cause: ErrBrokerRequestedBlockedGitHubEnv, RevokeCredentials: true, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
							writeError(w, http.StatusBadGateway, ErrCodeRuntimeError, ErrBrokerRequestedBlockedGitHubEnv.Error(), nil)
						})
						return
					}
					// Broker reported missing required env vars — fail the dispatch.
					// Clean up the provisioning agent and its files so orphaned
					// local state doesn't trigger spurious sync-registration.
					//
					// DispatchAgentCreateWithGather returned this as a value, not
					// an error, so its own revoke-on-failure defer did not fire —
					// the cleanup revokes the credential it minted instead
					// (RevokeCredentials), before the row is deleted
					// (ptone/scion#1956: a create that fails after the mint must
					// not leave the credential valid for its full TTL).
					failCreate(createRollback{Stage: createStageMissingEnv, Cause: errors.New("broker reported missing required environment variables"), RevokeCredentials: true, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
						hubEnvGather := s.buildEnvGatherResponse(ctx, agent, envReqs)
						MissingEnvVars(w, hubEnvGather.Needs, hubEnvGather)
					})
					return
				}
			}
		} else {
			// Provision-only: set up agent filesystem without starting
			if err := syncDispatch(ctx, func(dctx context.Context) error {
				return dispatcher.DispatchAgentProvision(dctx, agent)
			}); err != nil {
				if errors.Is(err, errAgentTokenRecord) {
					// The agent's token could not be recorded, so it was not
					// handed to the broker. Fail the create and roll it back,
					// as a full create does.
					s.agentLifecycleLog.Warn("Provision-only create failed: agent token not issued",
						"agent_id", agent.ID, "agent", agent.Name, "broker", agent.RuntimeBrokerID, "error", err)
					failCreate(createRollback{Stage: createStageProvision, Cause: err, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
						dispatchCreateErrorResponseWithDefaultTier(w, err, agent.ID, defaultIdentityTier, defaultIdentityMode)
					})
					return
				}
				if isSkillResolutionDispatchError(err) {
					// A required skill could not be resolved, so the agent
					// can never start from this provision. Fail the create the
					// same way a full create does: remove the broker files and
					// the agent row, and relay the broker's status. No revoke
					// here: DispatchAgentProvision already revoked any
					// credential it minted on this error return. Other
					// provision failures stay warnings.
					s.agentLifecycleLog.Warn("Provision-only create failed: required skill could not be resolved",
						"agent_id", agent.ID, "agent", agent.Name, "broker", agent.RuntimeBrokerID, "error", err)
					failCreate(createRollback{Stage: createStageProvision, Cause: err, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
						dispatchCreateErrorResponseForBroker(w, err, agent.ID, defaultIdentityTier, defaultIdentityMode, resolvedBroker)
					})
					return
				}
				if isBrokerRuntimeUnavailable(err) || isBrokerDraining(err) {
					// An unresolvable profile or unavailable runtime on the broker
					// refuses provisioning: fail the create, roll back the row and
					// quotas, and relay via the runtime_unavailable path instead of
					// leaving an unstartable created row (ptone/scion#3817).
					// DispatchAgentProvision already revoked any credential it
					// minted on this error return.
					s.agentLifecycleLog.Warn("Provision-only create failed: runtime unavailable on broker",
						"agent_id", agent.ID, "agent", agent.Name, "broker", agent.RuntimeBrokerID, "error", err)
					failCreate(createRollback{Stage: createStageProvision, Cause: err, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
						dispatchCreateErrorResponseForBroker(w, err, agent.ID, defaultIdentityTier, defaultIdentityMode, resolvedBroker)
					})
					return
				}
				if errors.Is(err, errProvisionReplayFailed) {
					// The broker reported env needs and the replay request
					// failed: fail the create and roll back the row, broker
					// files, and any create-time quotas instead of returning
					// 201 with a startable created row (ptone/scion#6096).
					// DispatchAgentProvision already revoked any credential it
					// minted on this error return.
					s.agentLifecycleLog.Warn("Provision-only create failed: replay after needs-reporting failed",
						"agent_id", agent.ID, "agent", agent.Name, "broker", agent.RuntimeBrokerID, "error", err)
					failCreate(createRollback{Stage: createStageProvision, Cause: err, DeleteRuntime: dispatchDeleteFailedCreate(s.store, dispatcher, agent)}, func() {
						dispatchCreateErrorResponseForBroker(w, err, agent.ID, defaultIdentityTier, defaultIdentityMode, resolvedBroker)
					})
					return
				}
				// A Kubernetes identity mapping refusal reads as the
				// hub's coded message, not the raw broker body
				// (ptone/scion#4024).
				warnings = append(warnings, api.ProvisionFailedWarningPrefix+dispatchFailureTextWithDefaultTier(err, defaultIdentityTier, defaultIdentityMode))
				v := false
				provisioned = &v
				if updateErr := s.setAgentProvisionFailed(ctx, agent, true); updateErr != nil {
					warnings = append(warnings, "Failed to record provision failure: "+updateErr.Error())
				}
			} else {
				v := true
				provisioned = &v
				if agent.AppliedConfig != nil {
					agent.AppliedConfig.ProvisionFailed = false
				}
				agent.Phase = string(state.PhaseCreated)
				if err := s.updateAgentAfterDispatch(ctx, agent); err != nil {
					warnings = append(warnings, "Failed to update agent phase: "+err.Error())
				}
			}
		}
	}

	dispatchAttrs := []any{"agent_id", agent.ID, "agent", agent.Name, "totalElapsed", time.Since(hubCreateStart).String()}
	if parentRole != "" {
		dispatchAttrs = append(dispatchAttrs, "parent_agent_role", string(parentRole))
	}
	s.agentLifecycleLog.Info("Hub: dispatch complete",
		dispatchAttrs...)

	// Re-read the agent from the database before publishing the "created" event.
	// A concurrent status update (e.g. sciontool reporting a clone error) may have
	// changed the phase between our last UpdateAgent and now. Publishing the stale
	// in-memory object would send a "created" SSE event with the wrong phase,
	// and since the frontend may have already dropped the earlier "status" event
	// (it ignores status events for agents not yet in state), the UI would never
	// reflect the error.
	// A delete that claimed the row meanwhile suppresses it (ptone/scion#2972).
	//
	// A synchronous create that lost to a delete answers 409
	// delete_in_progress rather than 201 (ptone/scion#3099): the row is gone,
	// soft-deleted or held by a delete, so the agent was not created. The
	// dispatch has already run the compensating delete of a run that landed
	// (compensateLandedRun); its outcome is in the dispatch warnings.
	if !s.publishAgentCreatedIfLive(ctx, agent) && !acceptedLaunch {
		s.agentLifecycleLog.Info("Hub: agent was deleted while it was being created; answering 409",
			"agent_id", agent.ID, "agent", agent.Name)
		writeDeletedDuringCreate(w, agent.ID, dispatchWarns.Warnings())
		return
	}

	// Enrich agent with project and broker names for display
	s.enrichAgent(ctx, agent, project, nil)

	if w := awaitTemplateDriftWarning(driftCh); w != "" {
		warnings = append(warnings, w)
	}

	writeJSON(w, http.StatusCreated, CreateAgentResponse{
		Agent:               redactedAgentCopy(ctx, s, agent),
		Warnings:            append(warnings, dispatchWarns.Warnings()...),
		Provisioned:         provisioned,
		TrajectoryCapture:   s.trajectoryCaptureStatusForProject(ctx, project),
		BrokerSelectionTier: brokerSel.Tier,
	})
}

// adoptAcceptedLaunch persists an accepted asynchronous launch's dispatched
// copy (the accepted branch) and replaces *agent with the persisted
// row, so callers respond with the provisioning phase and the launch. It
// returns a warning when the write failed.
func (s *Server) adoptAcceptedLaunch(ctx context.Context, agent *store.Agent) []string {
	persisted, err := s.persistAcceptedLaunch(ctx, agent)
	if persisted != nil && persisted != agent {
		*agent = *persisted
	}
	if err != nil {
		s.agentLifecycleLog.Warn("Failed to persist agent after accepted launch", "agent_id", agent.ID, "error", err)
		return []string{"Failed to update agent after launch was accepted: " + err.Error()}
	}
	return nil
}

// launchInFlightInputsWarning is the Warnings entry for a request that found
// a launch already in flight and therefore did not apply its inputs.
const launchInFlightInputsWarning = "agent is already launching; request inputs were not applied"

// writeLaunchInvalidPhase answers a create, env submit or workspace finalize
// whose launch could not begin because the agent left the created and
// provisioning phases (for example it was stopped meanwhile). When a delete
// holds the row (err wraps store.ErrDeleteInProgress) it answers 409
// delete_in_progress instead (ptone/scion#2550).
func writeLaunchInvalidPhase(w http.ResponseWriter, err error, agentID string) {
	if refusal := deleteClaimedDuringDispatch(err, agentID); refusal != nil {
		refusal.write(w)
		return
	}
	writeError(w, http.StatusConflict, "invalid_state",
		"agent is no longer in a phase that can be launched (it may have been stopped or deleted)", nil)
}

// preserveTerminalPhase re-reads the agent from the database and, if a
// concurrent status update has moved the agent to a terminal phase (error or
// stopped), preserves that phase on the in-memory agent so the subsequent
// UpdateAgent call does not overwrite it with the broker-reported phase.
// This prevents a race where sciontool reports an error (e.g. git clone
// failure) while the broker dispatch is still in flight.
//
// It returns true when the row was soft-deleted while the dispatch was in
// flight. The caller then skips the post-dispatch write: the row belongs to
// the delete, and writing the in-memory agent would clear its DeletedAt.
func (s *Server) preserveTerminalPhase(ctx context.Context, agent *store.Agent) (softDeleted bool) {
	current, err := s.store.GetAgent(ctx, agent.ID)
	if err != nil {
		return false
	}
	// A soft-deleted row is left alone: adopting its StateVersion would let
	// the caller's write (zero DeletedAt in memory) win the CAS and clear
	// deleted_at.
	if !current.DeletedAt.IsZero() {
		return true
	}
	p := state.Phase(current.Phase)
	if p == state.PhaseError || p == state.PhaseStopped || p == state.PhaseHalted {
		agent.Phase = current.Phase
		agent.Activity = current.Activity
		agent.Message = current.Message
		agent.StateVersion = current.StateVersion
	}
	return false
}

func (s *Server) updateAgentAfterDispatch(ctx context.Context, agent *store.Agent) error {
	ctx = lifecycleDispatchResult(ctx, agent) // WP1 E(iv): the broker's answer about agent's run
	softDeleted, err := s.persistDispatchedConfig(ctx, agent)
	if err != nil {
		return err
	}
	if softDeleted {
		return nil
	}
	return s.persistDispatchedStatus(ctx, agent, true)
}

// persistDispatchedConfig writes the non-status fields echoed by a broker
// dispatch via UpdateAgent, with one CAS retry on ErrVersionConflict.
// It returns softDeleted=true when a retry re-read finds a soft-deleted row.
func (s *Server) persistDispatchedConfig(ctx context.Context, agent *store.Agent) (softDeleted bool, err error) {
	// One retry is intentional here: we only need to recover the common case
	// where a single concurrent metadata write bumps StateVersion while dispatch
	// is in flight. If a second write wins the race too, return the conflict to
	// the caller rather than spinning in a longer CAS loop inside the request.
	err = s.store.UpdateAgent(ctx, agent)
	if err == nil || !errors.Is(err, store.ErrVersionConflict) {
		return false, err
	}

	latest, getErr := s.store.GetAgent(ctx, agent.ID)
	if getErr != nil {
		return false, getErr
	}
	if !latest.DeletedAt.IsZero() {
		// Soft-deleted while the dispatch was in flight: the row belongs to
		// the delete, so the dispatch result is not written.
		return true, nil
	}

	mergeDispatchedAgentConfig(latest, agent)
	return false, s.store.UpdateAgent(ctx, latest)
}

func (s *Server) persistDispatchedStatus(ctx context.Context, agent *store.Agent, preserveTerminal bool) error {
	su := store.AgentStatusUpdate{
		Phase:              agent.Phase,
		Activity:           agent.Activity,
		ContainerStatus:    agent.ContainerStatus,
		RuntimeState:       agent.RuntimeState,
		Message:            agent.Message,
		StartWrite:         true,
		Restore:            agent.ContainerStatus == "created",
		IfNotTerminalPhase: preserveTerminal,
	}
	if agent.Phase == string(state.PhaseRunning) {
		su.ClearExit = true
		su.ClearTerminalRemnants = true
	}
	return s.store.UpdateAgentStatus(ctx, agent.ID, su)
}

func mergeDispatchedAgentConfig(dst, src *store.Agent) {
	if src.Template != "" {
		dst.Template = src.Template
	}
	if src.Image != "" {
		dst.Image = src.Image
	}
	if src.Runtime != "" {
		dst.Runtime = src.Runtime
	}
	if src.AppliedConfig != nil {
		mergeDispatchedAppliedConfig(dst, src)
	}
	if src.TaskSummary != "" {
		dst.TaskSummary = src.TaskSummary
	}
}

// updateManagedAgentAfterCreate is the managed create's post-create write:
// it records the managed Runtime, the interaction ID and the running phase
// on the committed row. On success it returns the row as stored.
//
// A version conflict gets one re-read and one retry (ptone/scion#3746), as
// updateAgentAfterDispatch does. A delete that claimed the row and then
// failed, or whose lease lapsed, bumps state_version but leaves the agent
// live; without the retry the create would stop a running interaction and
// answer 500. The retry is skipped, and the first conflict returned, when
// the re-read cannot be used or shows that a delete won (deleteWonOnRead):
// the caller's rollback then decides the answer as before. Any other first
// error, or any error of the retry, is returned as is. There is no loop.
func (s *Server) updateManagedAgentAfterCreate(ctx context.Context, agent *store.Agent) (*store.Agent, error) {
	stored := agent
	err := s.store.UpdateAgent(ctx, agent)
	if err != nil {
		if !errors.Is(err, store.ErrVersionConflict) {
			return nil, err
		}

		fresh, getErr := s.store.GetAgent(ctx, agent.ID)
		if deleteWonOnRead(fresh, getErr) {
			return nil, err
		}
		if getErr != nil {
			s.agentLifecycleLog.Warn("failed to re-read managed agent after a conflicting post-create write",
				"agent_id", agent.ID, "error", getErr)
			return nil, err
		}

		mergeManagedCreate(fresh, agent)
		if err := s.store.UpdateAgent(ctx, fresh); err != nil {
			return nil, err
		}
		stored = fresh
	}

	if err := s.store.UpdateAgentStatus(ctx, stored.ID, store.AgentStatusUpdate{
		Phase:              agent.Phase,
		Activity:           agent.Activity,
		StartWrite:         true,
		IfNotTerminalPhase: true,
	}); err != nil {
		// UpdateAgent already recorded the managed Runtime and interaction ID
		// on the row, so returning this error would make createAgentInProject
		// treat the interaction as unrecorded and stop it a second time when a
		// delete won the race between the two writes. Log and let
		// publishAgentCreatedIfLive -> compensateManagedCreate(recorded=true)
		// handle any concurrent delete.
		s.agentLifecycleLog.Warn("Failed to update managed agent status after create; interaction ID already recorded",
			"agent_id", stored.ID, "error", err)
	}
	if fresh, getErr := s.store.GetAgent(ctx, stored.ID); getErr == nil {
		return fresh, nil
	}
	return stored, nil
}

// mergeManagedCreate copies onto dst (a fresh, live re-read of the row) the
// config/metadata fields the managed create sets after the row is committed:
// the managed Runtime and its annotations (cloud provider, interaction ID,
// environment ID; other annotation keys on dst are kept). Status fields
// (phase, activity) are written separately via UpdateAgentStatus with
// IfNotTerminalPhase so a concurrent stop/error is preserved.
func mergeManagedCreate(dst, src *store.Agent) {
	dst.Runtime = src.Runtime
	for _, key := range []string{annotationCloudProvider, annotationInteractionID, annotationEnvironmentID} {
		v, ok := src.Annotations[key]
		if !ok {
			continue
		}
		if dst.Annotations == nil {
			dst.Annotations = make(map[string]string)
		}
		dst.Annotations[key] = v
	}
}

func isTerminalAgentPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseStopped, state.PhaseError, state.PhaseHalted:
		return true
	case state.PhaseCreated,
		state.PhaseProvisioning,
		state.PhaseCloning,
		state.PhaseStarting,
		state.PhaseRunning,
		state.PhaseStopping:
		return false
	default:
		return false
	}
}

// filterInstallationEnvGatherKeys omits blocked GitHub token keys from an
// env-gather key slice when agent uses installation-only GitHub tokens so the
// failure check and the returned EnvGatherResponse agree on the same needs set.
func filterInstallationEnvGatherKeys(agent *store.Agent, keys []string) []string {
	if !usesInstallationGitHubToken(agent) || len(keys) == 0 {
		return keys
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if isBlockedInstallationGitHubEnvKey(k) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// buildEnvGatherResponse converts a broker's env requirements into the Hub-level
// response format, enriching it with scope information from the dispatcher.
func (s *Server) buildEnvGatherResponse(ctx context.Context, agent *store.Agent, brokerReqs *RemoteEnvRequirementsResponse) *EnvGatherResponse {
	// One owner material chain verdict for the whole response: the row
	// check below and the TZ label (agentTZ) share it.
	ctx = withOwnerChainMemo(ctx)
	// TZ is never gathered: never forward it to the CLI as a need, even if
	// an older broker reported one the dispatcher did not already remove.
	takeTZGatherNeed(brokerReqs)
	installationOnly := usesInstallationGitHubToken(agent)

	resp := &EnvGatherResponse{
		AgentID:   agent.ID,
		Required:  filterInstallationEnvGatherKeys(agent, brokerReqs.Required),
		BrokerHas: filterInstallationEnvGatherKeys(agent, brokerReqs.BrokerHas),
		Needs:     filterInstallationEnvGatherKeys(agent, brokerReqs.Needs),
	}

	// The env var storage scopes that apply to this agent, in the order the
	// dispatch resolver applies them (lowest precedence first), from the
	// single envScopePrecedence list. Both the hubHas labels and the needs
	// cross-check below walk it, so neither can drift from resolution.
	envFilters := envScopeFilters(agent, s.HubID())
	// An owner's user row the owner material chain rule withholds at start
	// neither labels a key "user" or "secret" nor counts as stored (decided
	// without a report; authz_owner_material_chain.go). The check decides
	// the agent's chain once for the whole response.
	ownerRows := newOwnerChainCheck(s.authzService, agent)

	// Label each key the Hub provided with the source whose value won.
	for _, key := range brokerReqs.HubHas {
		if installationOnly && isBlockedInstallationGitHubEnvKey(key) {
			continue
		}
		if key == agentTZEnvKey {
			// TZ is labelled with the rung of the agent TZ chain. The
			// label is advisory, like envGatherStoredScope: a failed
			// storage read omits the entry rather than reporting a
			// lower rung.
			tz, err := s.agentTZ(ctx, agent)
			if err != nil {
				slog.WarnContext(ctx, "env-gather provenance: reading stored TZ settings failed; omitting the TZ label",
					"agent_id", agent.ID, "scope", tzReadScope(err))
				continue
			}
			resp.HubHas = append(resp.HubHas, EnvSource{Key: key, Scope: tz.Source})
			continue
		}
		resp.HubHas = append(resp.HubHas, EnvSource{Key: key, Scope: s.envGatherSourceLabel(ctx, agent, envFilters, ownerRows, key)})
	}

	// Relay SecretInfo from broker
	if len(brokerReqs.SecretInfo) > 0 {
		resp.SecretInfo = make(map[string]SecretKeyInfo, len(brokerReqs.SecretInfo))
		for k, v := range brokerReqs.SecretInfo {
			if installationOnly && isBlockedInstallationGitHubEnvKey(k) {
				continue
			}
			resp.SecretInfo[k] = SecretKeyInfo{
				Description: v.Description,
				Source:      v.Source,
				Type:        v.Type,
			}
		}
		if len(resp.SecretInfo) == 0 {
			resp.SecretInfo = nil
		}
	}

	// Cross-check: for each key the broker says it "needs", check whether the
	// Hub actually has it in storage (env_vars table or secret backend).  If
	// found, this indicates a resolution mismatch — the dispatch should have
	// included it but didn't.
	for _, key := range resp.Needs {
		// Check env_vars table, highest-precedence scope first.
		// as_needed rows count here: they are the usual reason a stored key
		// was left out of the first dispatch pass.
		if label, ok := s.envGatherStoredScope(ctx, envFilters, ownerRows, key, false); ok {
			resp.HubWarnings = append(resp.HubWarnings, envGatherNotDispatchedWarning(key, label))
			continue
		}
		// Check secret backend
		if s.secretBackend != nil {
			if s.envGatherUserSecretStored(ctx, agent, ownerRows, key) {
				resp.HubWarnings = append(resp.HubWarnings,
					fmt.Sprintf("%s is stored in Hub secrets (user scope) but was not included in the dispatch — this may indicate a resolution issue", key))
				continue
			}
			if agent.ProjectID != "" {
				metas, err := s.secretBackend.List(ctx, secret.Filter{Scope: "project", ScopeID: agent.ProjectID, Name: key})
				if err == nil && len(metas) > 0 {
					resp.HubWarnings = append(resp.HubWarnings,
						fmt.Sprintf("%s is stored in Hub secrets (project scope) but was not included in the dispatch — this may indicate a resolution issue", key))
					continue
				}
			}
			// Check hub-scope secrets. Only a hub-scope secret agents may
			// see (secret.HubSecretAgentVisible) is named: no other
			// hub-scope secret's name is disclosed here.
			if hubID := s.HubID(); hubID != "" {
				metas, err := s.secretBackend.List(ctx, secret.Filter{Scope: "hub", ScopeID: hubID, Name: key})
				if err == nil && slices.ContainsFunc(metas, func(m secret.SecretMeta) bool {
					m.Scope = store.ScopeHub
					return secret.HubSecretAgentVisible(m)
				}) {
					resp.HubWarnings = append(resp.HubWarnings,
						fmt.Sprintf("%s is stored in Hub secrets (hub scope) but was not included in the dispatch — this may indicate a resolution issue", key))
					continue
				}
			}
		}
	}

	return resp
}

// envGatherSourceLabel names where the value the Hub supplied for key came
// from, for the env-gather hubHas list. It follows the dispatch merge in
// buildCreateRequest, so the label names the value that actually won:
//
//  1. A non-empty explicit agent config value ("config"): it outranks every
//     storage scope. An empty config value is a passthrough marker that
//     yields to storage, so it is not reported here.
//  2. The highest-precedence env var storage scope holding the key, from
//     envFilters (envScopePrecedence, walked from the top), labelled with
//     envScopeSourceLabel ("user", "project", "hub" or "broker"). as_needed
//     rows are skipped: hubHas reports the first dispatch pass, which
//     resolveEnvFromStorage builds without them.
//  3. A user- or project-scope secret of that name ("secret"): environment
//     secrets only fill keys config and storage left unset.
//  4. "hub" when none of the above matched (an empty config value with no
//     stored value, for instance). This fallback is not a lookup result.
//
// In 2 and 3 an owner's user-scope row that the owner material chain rule
// withholds at start (ownerRows; nil allows every row) is not counted, so a
// key is never labelled with a value the agent was not given.
//
// It deliberately does not apply the admin-kind test identity scope filter
// (envScopesForDispatch): it labels keys the broker already reported as
// supplied by the Hub, and decides nothing about what is dispatched.
//
// A nil agent gets the "hub" fallback. buildEnvGatherResponse, the only
// caller, reads agent.ID first, so this is defensive only.
func (s *Server) envGatherSourceLabel(ctx context.Context, agent *store.Agent, envFilters []store.EnvVarFilter, ownerRows *ownerChainCheck, key string) string {
	if agent == nil {
		return "hub"
	}
	if agent.AppliedConfig != nil && agent.AppliedConfig.Env[key] != "" {
		return "config"
	}
	if label, ok := s.envGatherStoredScope(ctx, envFilters, ownerRows, key, true); ok {
		return label
	}
	if s.secretBackend != nil {
		if s.envGatherUserSecretStored(ctx, agent, ownerRows, key) {
			return "secret"
		}
		if agent.ProjectID != "" {
			metas, err := s.secretBackend.List(ctx, secret.Filter{Scope: "project", ScopeID: agent.ProjectID, Name: key})
			if err == nil && len(metas) > 0 {
				return "secret"
			}
		}
	}
	return "hub"
}

// envGatherStoredScope returns the label of the highest-precedence env var
// storage scope in envFilters (lowest precedence first) that holds key, and
// whether any does. With skipAsNeeded, a scope holding the key only as an
// as_needed row does not count, nor does an owner's user-scope row that the
// owner material chain rule withholds at start (ownerRows; nil allows every
// row). A scope whose read fails is logged and
// skipped: provenance is advisory, so a failed read only costs the label
// (or the warning) for that scope, never the response.
func (s *Server) envGatherStoredScope(ctx context.Context, envFilters []store.EnvVarFilter, ownerRows *ownerChainCheck, key string, skipAsNeeded bool) (string, bool) {
	for i := len(envFilters) - 1; i >= 0; i-- {
		filter := envFilters[i]
		filter.Key = key
		vars, err := s.store.ListEnvVars(ctx, filter)
		if err != nil {
			slog.WarnContext(ctx, "env-gather provenance: reading stored env vars failed; skipping this scope",
				"scope", filter.Scope, "error", err)
			continue
		}
		for _, v := range vars {
			if skipAsNeeded && v.InjectionMode == store.InjectionModeAsNeeded {
				continue
			}
			if filter.Scope == store.ScopeUser && !ownerRows.AllowsRow(ctx, v.AllowProgeny, envRowOwner(filter, v)) {
				continue
			}
			return envScopeSourceLabel(filter.Scope), true
		}
	}
	return "", false
}

// envGatherUserSecretStored reports whether agent's owner has a user-scope
// secret named key that start delivers to agent, shared with progeny or not
// (ownerRows.allowsSecretRow; nil allows every row). A failed list counts as
// none.
func (s *Server) envGatherUserSecretStored(ctx context.Context, agent *store.Agent, ownerRows *ownerChainCheck, key string) bool {
	if agent == nil || agent.OwnerID == "" || s.secretBackend == nil {
		return false
	}
	metas, err := s.secretBackend.List(ctx, secret.Filter{Scope: "user", ScopeID: agent.OwnerID, Name: key})
	if err != nil {
		return false
	}
	for _, m := range metas {
		if ownerRows.AllowsSecretRow(ctx, m.AllowProgeny, ownerRowScope(m.ScopeID, agent.OwnerID)) {
			return true
		}
	}
	return false
}

// envGatherNotDispatchedWarning is the hub warning for a key the broker
// needs that is stored at the given env var scope label but was not in the
// dispatch. A user- or project-scope value should always be dispatched, so it
// points at a resolution issue; a hub- or broker-scope value is commonly
// as_needed.
func envGatherNotDispatchedWarning(key, label string) string {
	scope := label
	if label == "broker" {
		scope = store.ScopeRuntimeBroker
	}
	switch label {
	case "hub", "broker":
		return fmt.Sprintf("%s is stored in Hub env storage (%s scope) but was not included in the dispatch — injection_mode may be as_needed", key, scope)
	default:
		return fmt.Sprintf("%s is stored in Hub env storage (%s scope) but was not included in the dispatch — this may indicate a resolution issue", key, scope)
	}
}

// submitAgentEnv handles POST /api/v1/projects/{projectId}/agents/{agentId}/env
// CLI submits gathered env vars after receiving a 202 env-gather response.
func (s *Server) submitAgentEnv(w http.ResponseWriter, r *http.Request, projectID, agentID string) {
	ctx := r.Context()

	var req SubmitEnvRequest
	if !readBoundedAgentJSON(w, r, maxSettingsBodySize, &req) {
		return
	}

	if len(req.Env) == 0 {
		ValidationError(w, "env map is required and must not be empty", nil)
		return
	}

	for key := range req.Env {
		if secret.IsReservedEnvTarget(key) {
			ValidationError(w, "target is reserved for scion's own control-plane environment variables", map[string]interface{}{
				"field": "target",
				"value": key,
			})
			return
		}
	}

	// Resolve agent
	agent, err := s.store.GetAgentBySlug(ctx, projectID, agentID)
	if err != nil {
		if err == store.ErrNotFound {
			agent, err = s.store.GetAgent(ctx, agentID)
			if err != nil {
				writeErrorFromErr(w, err, "")
				return
			}
			if agent.ProjectID != projectID {
				NotFound(w, "Agent")
				return
			}
		} else {
			writeErrorFromErr(w, err, "")
			return
		}
	}

	// A launch is already in flight (for example a duplicate submit): answer
	// with the current agent and do not dispatch again.
	if agent.IsInFlight() {
		project, _ := s.store.GetProject(ctx, projectID)
		s.enrichAgent(ctx, agent, project, nil)
		writeJSON(w, http.StatusOK, CreateAgentResponse{
			Agent:             redactedAgentCopy(ctx, s, agent),
			Warnings:          []string{launchInFlightInputsWarning},
			TrajectoryCapture: s.trajectoryCaptureStatusForProject(ctx, project),
		})
		return
	}

	// Verify agent is in a state that expects env submission
	if agent.Phase != string(state.PhaseProvisioning) && agent.Phase != string(state.PhaseCreated) {
		writeError(w, http.StatusConflict, "invalid_state",
			fmt.Sprintf("agent is in '%s' phase; env submission only valid during provisioning", agent.Phase), nil)
		return
	}

	// Refuse before taking a start claim if create-time HomeFiles have not yet
	// been delivered (P1c-4a R1): an env-submit dispatch carries no HomeFiles
	// and must not launch a trigger agent without its event file or hold the
	// start claim against the trigger's own create dispatch.
	if agentHomeFilesPending(agent) {
		s.writeStartClaimError(ctx, w, errHomeFilesNotDelivered, agent.ID)
		return
	}

	// Raw-token budget & unmeasured-harness admission gate (Tokenomics P3.2 B1).
	if err := s.checkTokenBudgetAdmission(ctx, agent, nil); err != nil {
		if !writeTokenBudgetAdmissionError(w, err) {
			writeErrorFromErr(w, err, "")
		}
		return
	}

	// Dispatch finalize-env to the broker
	dispatcher := s.GetDispatcher()
	if dispatcher == nil || agent.RuntimeBrokerID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			"cannot finalize env: no runtime broker available", nil)
		return
	}

	// From here the launch no longer follows the client (ptone/scion#1961):
	// the CLI creates with GatherEnv, so this submit is often where the
	// launch actually runs. The dispatch is bounded by syncDispatch.
	ctx = detachLaunchFromClient(ctx)
	// The response waits on that dispatch for up to syncDispatchTimeout:
	// extend this request's write deadline to cover it (ptone/scion#3890,
	// as ptone/scion#3850 did for create).
	extendWriteDeadlineForSyncDispatch(ctx, w, s.config.WriteTimeout)
	ctx, dispatchWarns := withDispatchWarnings(ctx)
	// The finalize starts the agent: it runs under a start claim, its
	// dispatch bounded by syncDispatch, derived from the claim's context.
	// An unknown outcome keeps the agent (keepUnknownOutcomeStart), so the
	// dispatch keeps the credential it mints on one.
	finalized, err := s.createUnderClaim(withKeepCredentialOnUnknownOutcome(ctx), agent, createClaimOpts{
		ReserveQuota: true,
	}, func(ctx context.Context) (out *CreateDispatchResult, err error) {
		err = syncDispatch(ctx, func(dctx context.Context) error {
			out, err = dispatcher.DispatchFinalizeEnv(dctx, agent, req.Env)
			return err
		})
		return out, err
	})
	if errors.Is(err, ErrLaunchInvalidPhase) {
		writeLaunchInvalidPhase(w, err, agent.ID)
		return
	}
	if s.writeStartClaimError(ctx, w, err, agent.ID) {
		return
	}
	if writeStartQuotaError(w, err) {
		return
	}
	if err != nil && isUnknownDispatchOutcome(err) && !errors.Is(err, store.ErrDeleteInProgress) {
		// The broker may still be starting the agent: keep it for the
		// start-claim reaper (the finalize never deletes the row) and say
		// the outcome is unknown, not that the finalize failed
		// (ptone/scion#4817).
		s.keepUnknownOutcomeStart(ctx, w, agent, createStageEnvFinalize, err, "", false, dispatchWarns.Warnings())
		return
	}
	if err != nil {
		if writeAgentTokenRecordError(w, err) {
			return
		}
		// The hub can refuse the finalize itself, before or instead of the
		// broker: answer with the hub's own classification, as create does
		// (ptone/scion#3452).
		if writeAgentTokenIssueError(w, err) {
			return
		}
		if writeSecretResolutionError(w, err) {
			return
		}
		if writeBrokerRecordReadError(w, err) {
			return
		}
		if writeWorkspaceModeCapabilityError(w, err) {
			return
		}
		var stillMissing *ErrEnvStillMissing
		if errors.As(err, &stillMissing) {
			filteredNeeds := filterInstallationEnvGatherKeys(agent, stillMissing.Requirements.Needs)
			if len(stillMissing.Requirements.Needs) > 0 && len(filteredNeeds) == 0 {
				writeError(w, http.StatusBadGateway, ErrCodeRuntimeError, ErrBrokerRequestedBlockedGitHubEnv.Error(), nil)
				return
			}
			hubEnvGather := s.buildEnvGatherResponse(ctx, agent, stillMissing.Requirements)
			MissingEnvVars(w, hubEnvGather.Needs, hubEnvGather)
			return
		}
		if ref := deleteClaimedDuringDispatch(err, agent.ID); ref != nil {
			ref.write(w)
			return
		}
		if relayDispatchRefusal(w, err) {
			return
		}
		// finalize-env creates the agent on the broker, so it can meet the
		// same workspace-bucket refusal as create (ptone/scion#3422).
		if relayWorkspaceStorageUnconfigured(w, err) {
			return
		}
		if relayIdentityMappingError(w, err) {
			return
		}
		if s.relayProjectPathRefusal(ctx, w, agent, err) {
			return
		}
		if relayBrokerRefusal(w, err) {
			return
		}
		if s.writeFinalizeBrokerRuntimeUnavailable(ctx, w, agent, err) {
			return
		}
		RuntimeError(w, "Failed to finalize env on runtime broker: "+err.Error())
		return
	}

	var warnings []string
	if finalized.AcceptedLaunch() != nil {
		// Accepted for asynchronous launch: the launch reports move the
		// phase on; do not write running here.
		warnings = s.adoptAcceptedLaunch(ctx, agent)
	} else {
		// A delete that won after the broker run landed answers 409, as
		// the synchronous create does (ptone/scion#3099,
		// ptone/scion#3518). The dispatch has already run the compensating
		// delete of the landed run; its outcome is in the dispatch
		// warnings. An accepted launch is settled by its launch report.
		if s.deleteWonAfterLanding(ctx, agent.ID) {
			s.agentLifecycleLog.Info("Hub: agent was deleted while its env submit launched it; answering 409",
				"agent_id", agent.ID, "agent", agent.Name)
			writeDeletedDuringCreate(w, agent.ID, dispatchWarns.Warnings())
			return
		}
	}

	// Enrich and return
	project, _ := s.store.GetProject(ctx, projectID)
	s.enrichAgent(ctx, agent, project, nil)

	writeJSON(w, http.StatusOK, CreateAgentResponse{
		Agent:             redactedAgentCopy(ctx, s, agent),
		Warnings:          append(dispatchWarns.Warnings(), warnings...),
		TrajectoryCapture: s.trajectoryCaptureStatusForProject(ctx, project),
	})
}

// resolveAgentRuntime returns the runtime type of the broker profile the
// agent actually applied, matched by name against the broker's advertised
// profiles (ptone/scion#2262). Display-time enrichment previously defaulted
// to the type of the first *available* profile on the broker, which is
// wrong whenever a broker advertises more than one profile type (e.g.
// docker and kubernetes): an agent dispatched to the kubernetes profile
// could be shown as docker just because docker sorted first.
//
// If the agent's applied profile is unknown, or doesn't match any profile
// name the broker advertises, this falls back to the broker's profile type
// only when every advertised profile shares that same non-empty type — that
// case is unambiguous regardless of which profile the agent used. If the
// broker advertises more than one type, resolveAgentRuntime returns ""
// rather than guessing from an unrelated profile.
func resolveAgentRuntime(agent *store.Agent, broker *store.RuntimeBroker) string {
	if agent == nil || broker == nil {
		return ""
	}
	if broker.RuntimeTarget != nil {
		return broker.RuntimeTarget.Type
	}
	return ""
}

// enrichAgents populates Project, ProjectSlug and RuntimeBrokerName fields for a slice of agents.
// This provides human-readable names from the related IDs for display purposes.
func (s *Server) enrichAgents(ctx context.Context, agents []store.Agent) {
	if len(agents) == 0 {
		return
	}
	defer perfPhaseStart(ctx, perfPhaseEnrich)()

	// Collect unique project, broker, and template IDs
	projectIDs := make(map[string]struct{})
	brokerIDs := make(map[string]struct{})
	templateIDs := make(map[string]struct{})
	for _, a := range agents {
		if a.ProjectID != "" {
			projectIDs[a.ProjectID] = struct{}{}
		}
		if a.RuntimeBrokerID != "" {
			brokerIDs[a.RuntimeBrokerID] = struct{}{}
		}
		if a.AppliedConfig != nil && a.AppliedConfig.TemplateID != "" {
			templateIDs[a.AppliedConfig.TemplateID] = struct{}{}
		}
	}

	// Fetch projects
	projectInfo := make(map[string]*store.Project)
	for id := range projectIDs {
		if project, err := s.store.GetProject(ctx, id); err == nil {
			projectInfo[id] = project
		}
	}

	// Fetch brokers
	brokerInfo := make(map[string]*store.RuntimeBroker)
	for id := range brokerIDs {
		if broker, err := s.store.GetRuntimeBroker(ctx, id); err == nil {
			brokerInfo[id] = broker
		}
	}

	// Fetch templates for slug enrichment
	templateSlugs := make(map[string]string)
	for id := range templateIDs {
		if tmpl, err := s.store.GetTemplate(ctx, id); err == nil && tmpl.Slug != "" {
			templateSlugs[id] = tmpl.Slug
		}
	}

	// Enrich agents
	now := time.Now()
	// Evaluated once for the whole list: the deletion detail fields are
	// for platform admins only (ptone/scion#3122). Every list builder and
	// the compact view read the items built here, so the redaction is
	// upstream of toCompact.
	seesDeletionDetail := callerSeesDeletionDetail(ctx)
	holdDetailByProject := make(map[string]bool)
	// The `suspension` view (ptone/scion#3433), one hold read per project.
	suspensions := s.agentSuspensionViews(ctx, agents)
	for i := range agents {
		agents[i].Suspension = suspensions[agents[i].ID]
		// The client-facing `launch` view (design §3.2), computed fresh per response.
		agents[i].Launch = store.ComputeAgentLaunch(&agents[i], now)
		// The client-facing `deletion` view (design ptone/scion#2483 §2.2).
		agents[i].Deletion = s.agentDeletionViewForCaller(ctx, &agents[i], now, seesDeletionDetail, holdDetailByProject)
		agents[i].ProvisionedOnly = store.ComputeAgentProvisionedOnly(&agents[i])
		// The read-only pinned placement view (flat Runtime Brokers).
		agents[i].PinnedRuntimeTarget = store.ComputeAgentPinnedRuntimeTarget(&agents[i])
		// Populate harness config from applied config
		if agents[i].HarnessConfig == "" && agents[i].AppliedConfig != nil && agents[i].AppliedConfig.HarnessConfig != "" {
			agents[i].HarnessConfig = agents[i].AppliedConfig.HarnessConfig
		}
		if project, ok := projectInfo[agents[i].ProjectID]; ok {
			agents[i].Project = project.Name
			agents[i].ProjectSlug = project.Slug
		}
		if broker, ok := brokerInfo[agents[i].RuntimeBrokerID]; ok {
			agents[i].RuntimeBrokerName = broker.Name
			// Populate Runtime from the agent's own applied profile if not
			// already set.
			if agents[i].Runtime == "" {
				if rt := resolveAgentRuntime(&agents[i], broker); rt != "" {
					agents[i].Runtime = rt
				}
			}
		}
		// Enrich template slug from TemplateID if Template is a UUID or empty
		if agents[i].AppliedConfig != nil && agents[i].AppliedConfig.TemplateID != "" {
			if slug, ok := templateSlugs[agents[i].AppliedConfig.TemplateID]; ok {
				agents[i].Template = slug
			}
		}
	}
}

// enrichAgentRuntime fills agent.Runtime, when none is recorded, with the
// runtime resolveAgentRuntime derives from the agent's broker, as
// enrichAgent does. It is for the raw (otherwise unenriched) reads that are
// published as events: the derived runtime is display-only and is never
// persisted, because the halt rule trusts only a broker-reported runtime
// (ptone/scion#2262, ptone/scion#4853).
func (s *Server) enrichAgentRuntime(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.Runtime != "" || agent.RuntimeBrokerID == "" {
		return
	}
	b, err := s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil {
		s.agentLifecycleLog.Debug("failed to get runtime broker for runtime enrichment", "agent_id", agent.ID, "brokerID", agent.RuntimeBrokerID, "error", err)
		return
	}
	if rt := resolveAgentRuntime(agent, b); rt != "" {
		agent.Runtime = rt
	}
}

// enrichAgentProjectSlug fills agent.ProjectSlug from the project record when
// none is set. Like enrichAgentRuntime, it is for raw (otherwise unenriched)
// reads published as SSE events (ptone/scion#3083), since ProjectSlug is not
// persisted on the agent row.
func (s *Server) enrichAgentProjectSlug(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.ProjectSlug != "" || agent.ProjectID == "" {
		return
	}
	p, err := s.store.GetProject(ctx, agent.ProjectID)
	if err != nil {
		s.agentLifecycleLog.Debug("failed to get project for slug enrichment", "agent_id", agent.ID, "project_id", agent.ProjectID, "error", err)
		return
	}
	agent.ProjectSlug = p.Slug
}

// enrichAgent populates Project, ProjectSlug and RuntimeBrokerName fields for a single agent.
// project and broker parameters are optional pre-fetched values to avoid redundant lookups.
func (s *Server) enrichAgent(ctx context.Context, agent *store.Agent, project *store.Project, broker *store.RuntimeBroker) {
	if agent == nil {
		return
	}

	// The client-facing `launch` view (design §3.2), computed fresh at
	// response time so remainingSeconds reflects "now", not whenever the row
	// was last written.
	now := time.Now()
	agent.Launch = store.ComputeAgentLaunch(agent, now)
	// The client-facing `deletion` view (design ptone/scion#2483 §2.2),
	// with its detail fields for platform admins only (ptone/scion#3122).
	agent.Deletion = s.agentDeletionViewForCaller(ctx, agent, now, callerSeesDeletionDetail(ctx))
	agent.ProvisionedOnly = store.ComputeAgentProvisionedOnly(agent)
	// The read-only pinned placement view (flat Runtime Brokers).
	agent.PinnedRuntimeTarget = store.ComputeAgentPinnedRuntimeTarget(agent)
	// The `suspension` view (ptone/scion#3433): set while the agent is held.
	agent.Suspension = s.agentSuspensionView(ctx, agent.ID)

	// Populate harness config and auth from applied config
	if agent.AppliedConfig != nil {
		if agent.HarnessConfig == "" && agent.AppliedConfig.HarnessConfig != "" {
			agent.HarnessConfig = agent.AppliedConfig.HarnessConfig
		}
		if agent.HarnessAuth == "" && agent.AppliedConfig.HarnessAuth != "" {
			agent.HarnessAuth = agent.AppliedConfig.HarnessAuth
		}
	}

	// Populate project name and slug
	if project != nil {
		agent.Project = project.Name
		agent.ProjectSlug = project.Slug
	} else if agent.ProjectID != "" {
		if g, err := s.store.GetProject(ctx, agent.ProjectID); err == nil {
			agent.Project = g.Name
			agent.ProjectSlug = g.Slug
		}
	}

	// Populate broker info
	if broker != nil {
		agent.RuntimeBrokerName = broker.Name
		if agent.Runtime == "" {
			if rt := resolveAgentRuntime(agent, broker); rt != "" {
				agent.Runtime = rt
			}
		}
	} else if agent.RuntimeBrokerID != "" {
		b, err := s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
		if err != nil {
			s.agentLifecycleLog.Debug("failed to get runtime broker for enrichment", "agent_id", agent.ID, "brokerID", agent.RuntimeBrokerID, "error", err)
		} else {
			agent.RuntimeBrokerName = b.Name
			s.agentLifecycleLog.Debug("enriched agent with broker name", "agent_id", agent.ID, "slug", agent.Slug, "brokerName", b.Name)
			if agent.Runtime == "" {
				if rt := resolveAgentRuntime(agent, b); rt != "" {
					agent.Runtime = rt
				}
			}
		}
	}

	// Enrich template slug from TemplateID
	if agent.AppliedConfig != nil && agent.AppliedConfig.TemplateID != "" {
		if tmpl, err := s.store.GetTemplate(ctx, agent.AppliedConfig.TemplateID); err == nil && tmpl.Slug != "" {
			agent.Template = tmpl.Slug
		}
	}
}

func (s *Server) handleAgentByID(w http.ResponseWriter, r *http.Request) {
	// routeGuard resolves the agent sub-route once and stores it in the
	// request context; dispatch switches on that value only.
	route, ok := requireAgentSubRoute(w, r)
	if !ok {
		return
	}
	id := route.AgentID

	switch route.RouteID {
	case AgentRouteStopAll:
		s.handleStopAllAgents(w, r, "")

	case AgentRoutePTY:
		// PTY connections (WebSocket upgrade and auth preflight). The
		// handler distinguishes preflight from upgrade by its headers.
		s.handleAgentPTY(w, r)

	case AgentRouteWorkspace:
		// Workspace routes (GET for status and POST for sync operations)
		// require user authentication.
		if GetUserIdentityFromContext(r.Context()) == nil {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "This action requires user authentication", nil)
			return
		}
		workspaceAction, ok := route.Suffix.DecodedOpaque()
		if !ok {
			NotFound(w, "Workspace action")
			return
		}
		s.handleWorkspaceRoutes(w, r, id, strings.TrimPrefix(workspaceAction, "/"))

	case AgentRouteGroups:
		s.handleAgentGroups(w, r, id)

	case AgentRoutePorts:
		s.handleAgentPorts(w, r, id, "")
	case AgentRoutePortsTunnel:
		s.handleAgentPorts(w, r, id, "tunnel")
	case AgentRoutePortItem:
		s.handleAgentPorts(w, r, id, route.Suffix.Param)
	case AgentRoutePortProxy:
		subpath, ok := route.Suffix.DecodedOpaque()
		if !ok {
			NotFound(w, "Port")
			return
		}
		s.handleAgentPorts(w, r, id, route.Suffix.Param+"/proxy"+subpath)

	case AgentRouteLogs:
		// Agent logs relay (GET, proxied to broker).
		s.handleAgentLogs(w, r, id)
	case AgentRouteScreen:
		s.handleAgentScreen(w, r, id)
	case AgentRouteCloudLogs:
		s.handleAgentCloudLogs(w, r, id)
	case AgentRouteCloudLogsStream:
		s.handleAgentCloudLogsStream(w, r, id)
	case AgentRouteMessageLogs:
		s.handleAgentMessageLogs(w, r, id)
	case AgentRouteMessageLogsStream:
		s.handleAgentMessageLogsStream(w, r, id)

	case AgentRouteMessagesStream:
		// Per-agent messages (GET). Both the list and the real-time stream
		// are backed by the hub message store / event bus and work without
		// Cloud Logging being configured.
		s.handleAgentMessagesStream(w, r, id)
	case AgentRouteMessages:
		s.handleAgentMessages(w, r, id)

	case AgentRouteSecrets:
		// Agent-scoped secrets: /api/v1/agents/{id}/secrets[/{key}].
		key, ok := route.Suffix.DecodedOpaque()
		if !ok {
			NotFound(w, "Secret")
			return
		}
		s.handleAgentSecrets(w, r, id, key)

	case AgentRouteAuthRefresh:
		// Layer 2 key-scoped CAS auth-refresh write-back: POST /api/v1/agents/{id}/auth-refresh/{key}.
		s.authRefreshArea().Handle(w, r, id, route.Suffix.Param)

	case AgentRouteMetricsSummary:
		s.handleAgentMetricsSummary(w, r, id)

	case AgentRouteUsage:
		s.handleAgentUsage(w, r, id)
	case AgentRouteUsageBudgets:
		handleAgentUsageBudgets(s, w, r, id)
	case AgentRouteUsageEvents:
		s.handleAgentUsageEvents(w, r, id)
	case AgentRouteUsageCapabilities:
		s.handleAgentUsageCapabilities(w, r, id)

	case AgentRouteTrajectoryPrepare:
		s.handleAgentTrajectorySegmentsPrepare(w, r, id)
	case AgentRouteTrajectoryCommit:
		s.handleAgentTrajectorySegmentsCommit(w, r, id)
	case AgentRouteTrajectorySegments:
		s.handleAgentTrajectorySegmentsList(w, r, id)
	case AgentRouteTrajectoryDownload:
		s.handleAgentTrajectorySegmentDownload(w, r, id, route.Suffix.Param)
	case AgentRouteTrajectoryContent:
		s.handleAgentTrajectorySegmentContent(w, r, id, route.Suffix.Param)
	case AgentRouteTrajectoryRuns:
		s.handleAgentTrajectoryRunsList(w, r, id)
	case AgentRouteTrajectoryRunSessions:
		s.handleAgentTrajectoryRunSessionsList(w, r, id, route.Suffix.Param)
	case AgentRouteTrajectorySessionDownload:
		s.handleAgentTrajectorySessionATIFDownload(w, r, id, route.Suffix.Param, route.Suffix.SecondParam)
	case AgentRouteTrajectorySessionContent:
		s.handleAgentTrajectorySessionATIFContentRead(w, r, id, route.Suffix.Param, route.Suffix.SecondParam)

	case AgentRouteHoldLift:
		s.handleAgentHoldLift(w, r, id)
	case AgentRouteAcknowledgeMounts:
		s.handleAgentAcknowledgeMounts(w, r, id)

	case AgentRoutePendingConfig:
		s.handleAgentPendingConfig(w, r, id)

	case AgentRouteLabels:
		s.handleAgentLabels(w, r, id)

	case AgentRouteDelegations:
		s.handleAgentDelegations(w, r, id)
	case AgentRouteDelegationExchange:
		s.handleAgentDelegationExchange(w, r, id, route.Suffix.Param)
	case AgentRouteDelegationItem:
		s.handleAgentDelegationItem(w, r, id, route.Suffix.Param)
	case AgentRouteDelegationCredential:
		s.handleAgentDelegationCredential(w, r, id, route.Suffix.Param, route.Suffix.SecondParam)
	case AgentRouteDelegationRevokeAll:
		s.handleAgentDelegationsRevokeAll(w, r, id)

	case AgentRouteMCPAuthServers,
		AgentRouteMCPAuthAttempts,
		AgentRouteMCPAuthAttemptItem,
		AgentRouteMCPAuthAttemptLink,
		AgentRouteMCPAuthAttemptCheck,
		AgentRouteMCPAuthAttemptCancel:
		s.handleMCPAuthRoutes(w, r, route)

	case AgentRouteActionStatus:
		s.handleAgentAction(w, r, id, api.AgentActionStatus)
	case AgentRouteActionStart:
		s.handleAgentAction(w, r, id, api.AgentActionStart)
	case AgentRouteActionStop:
		s.handleAgentAction(w, r, id, api.AgentActionStop)
	case AgentRouteActionSuspend:
		s.handleAgentAction(w, r, id, api.AgentActionSuspend)
	case AgentRouteActionSnapshotTag:
		s.handleAgentAction(w, r, id, api.AgentActionSnapshotTag)
	case AgentRouteActionRevert:
		s.handleAgentAction(w, r, id, api.AgentActionRevert)
	case AgentRouteActionRestart:
		s.handleAgentAction(w, r, id, api.AgentActionRestart)
	case AgentRouteActionMessage:
		s.handleAgentAction(w, r, id, api.AgentActionMessage)
	case AgentRouteActionInterrupt:
		s.handleAgentAction(w, r, id, api.AgentActionInterrupt)
	case AgentRouteActionExec:
		s.handleAgentAction(w, r, id, api.AgentActionExec)
	case AgentRouteActionRestore:
		s.handleAgentAction(w, r, id, api.AgentActionRestore)
	case AgentRouteActionEnv:
		s.handleAgentAction(w, r, id, api.AgentActionEnv)
	case AgentRouteActionTokenRefresh:
		s.handleAgentAction(w, r, id, api.AgentActionTokenRefresh)
	case AgentRouteActionRefreshToken:
		s.handleAgentAction(w, r, id, api.AgentActionRefreshToken)
	case AgentRouteActionJiraToken:
		s.handleAgentAction(w, r, id, api.AgentActionJiraToken)
	case AgentRouteActionOutbound:
		s.handleAgentAction(w, r, id, api.AgentActionOutboundMessage)
	case AgentRouteActionProactiveEligibility:
		s.handleAgentAction(w, r, id, api.AgentActionProactiveEligibility)
	case AgentRouteActionMetrics:
		s.handleAgentAction(w, r, id, api.AgentActionMetrics)
	case AgentRouteActionMessageMode:
		s.handleAgentAction(w, r, id, api.AgentActionSetMessageMode)
	case AgentRouteActionReincarnate:
		s.handleAgentAction(w, r, id, api.AgentActionReincarnate)
	case AgentRouteActionResetAuth:
		s.handleAgentAction(w, r, id, api.AgentActionResetAuth)
	case AgentRouteActionKeys:
		s.handleAgentAction(w, r, id, api.AgentActionKeys)

	case AgentRouteRoot:
		switch r.Method {
		case http.MethodGet:
			s.getAgent(w, r, id)
		case http.MethodPatch:
			s.updateAgent(w, r, id)
		case http.MethodDelete:
			s.deleteAgent(w, r, id)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
		}

	default:
		// A route resolved for another path form (or a row with no
		// dispatch here) is not served by this handler.
		NotFound(w, "Agent route")
	}
}

func (s *Server) getAgent(w http.ResponseWriter, r *http.Request, id string) {
	if !checkAgentReadScope(w, r) {
		return
	}

	ctx := r.Context()
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// An agent delegated credential is served only on the route routeGuard
	// admitted for agent.read, for the agent in its path
	// (.design/agent-delegation.md §11.1).
	if !admitDelegatedHandler(w, r, opAgentRead, agentResource(agent)) {
		return
	}

	// If the caller is an agent, enforce project isolation.
	//
	// This check MUST run before s.authorize: cross-project access is answered
	// with 404 rather than 403 so the response does not disclose that the agent
	// exists. Authorizing first would turn that 404 into a 403 and leak
	// existence (design §4.2).
	isSelf := false
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if agent.ProjectID != agentIdent.ProjectID() {
			writeAgentNotFound(w)
			return
		}
		isSelf = agentIdent.ID() == agent.ID
	}
	// CO1: agent.read carries no AgentScopes mapping, so an agent identity is
	// denied reading any *other* agent here, except an agent it launched,
	// directly or through its descendants, in its project
	// (authz_launcher_read.go). An agent reading its
	// own record is exempt, matching getProjectAgent's self-read contract (see
	// TestReadEndpoint_ProjectScopedAgents_WithReadScope_Allowed): this is the
	// route the in-container CLI uses for `scion whoami --full` (GetSelf), and
	// both routes return the same writeAgentGetResponse body, so the exemption
	// exposes nothing the project route doesn't already. The project:read
	// scope check above still applies to self-reads.
	if !isSelf {
		if !s.authorizeSingleAgentRead(w, r, agent) {
			return
		}
	}

	s.writeAgentGetResponse(w, r, agent)
}

// writeAgentNotFound is the single-agent GET answer for an agent that
// does not exist. An agent caller gets the same answer for an agent it
// may not read, so the two cannot be told apart.
func writeAgentNotFound(w http.ResponseWriter) {
	writeErrorFromErr(w, store.ErrNotFound, "")
}

// authorizeSingleAgentRead is the agent.read gate for the global single-agent
// GET route (getAgent). The resource carries the agent record read from the
// store above, which the launcher status-read rule decides from
// (authz_launcher_read.go). A user caller's denial is the usual 403; an agent
// caller's denial is writeAgentNotFound. (Project-scoped getProjectAgent uses
// authorizeRead directly so all callers receive 404 on deny.)
func (s *Server) authorizeSingleAgentRead(w http.ResponseWriter, r *http.Request, agent *store.Agent) bool {
	ctx := r.Context()
	resource := agentStatusReadResource(agent)
	if GetAgentIdentityFromContext(ctx) == nil {
		return s.authorize(w, r, resource, ActionRead)
	}
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return false
	}
	decision := s.authzService.CheckAccess(ctx, identity, resource, ActionRead)
	if !decision.Allowed {
		logAuthzDenial(r, identity, resource, ActionRead, decision.Reason)
		// Existence timing may differ; accepted for agent-ID existence,
		// revisit if IDs become higher-value.
		writeAgentNotFound(w)
		return false
	}
	return true
}

// writeAgentGetResponse builds and writes the standard single-agent response
// body (capabilities, harness info, messageability, env redaction) shared by
// every route that returns a single agent. It performs no authorization --
// callers must gate before calling this (see getAgent and getProjectAgent
// above, which apply the same rule).
//
// It is for read-only routes: a stored TZ settings read error answers 503
// with EnvSettingsUnavailableText (nothing was written, so a retry is safe).
// A route that has already committed a write uses
// writeAgentResponseAfterWrite instead.
func (s *Server) writeAgentGetResponse(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	s.writeAgentResponse(w, r, agent, true)
}

// writeAgentResponseAfterWrite is writeAgentGetResponse for a route that has
// already committed a write (the restore). A 503 there would report a
// committed change as failed and invite a retry of a write that already
// happened, so a stored TZ settings read error instead omits
// resolvedTimezone and timezoneSource, as for a caller without env view;
// no lower-precedence zone is reported.
func (s *Server) writeAgentResponseAfterWrite(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	s.writeAgentResponse(w, r, agent, false)
}

// writeAgentResponse implements writeAgentGetResponse (unavailableOnTZError
// true) and writeAgentResponseAfterWrite (false).
func (s *Server) writeAgentResponse(w http.ResponseWriter, r *http.Request, agent *store.Agent, unavailableOnTZError bool) {
	// One owner material chain verdict for the whole response (the TZ view
	// and any other owner-row view share it).
	ctx := withOwnerChainMemo(r.Context())

	// Show a TZ that an older hub persisted in the env records as the legacy
	// pin it becomes, so the configure page never round-trips it as an env
	// entry. In memory only: the next write persists the adoption.
	adoptLegacyTZ(agent.AppliedConfig)

	// Enrich agent with project and broker names
	s.enrichAgent(ctx, agent, nil, nil)
	s.setDeletionBlocksStart(ctx, agent)
	agent.Avatar = resolveAgentAvatar(ctx, s, agent)
	resolvedHarness, harnessCaps := s.resolveAgentHarnessCapabilities(ctx, agent)
	var activitySince *time.Time
	if agent.ActivitySince != nil {
		t := agent.ActivitySince.UTC()
		activitySince = &t
	}
	idleSuspendEnabled, idleSuspendAfter := s.idleSuspendSettings()
	harnessSupportsResume := !isManagedAgentRuntime(agent.Runtime) && harnessCaps.Resume.Support != api.SupportNo
	idleSuspendAt := computeAgentIdleSuspendView(
		agent,
		time.Now(),
		s.experimentEnabled(experiments.IdleSuspend) && idleSuspendEnabled,
		idleSuspendAfter,
		s.neverSuspendActive(agent),
		harnessSupportsResume,
	)
	var lastReincarnatedAt *time.Time
	if ts, err := s.store.LatestCompletedAgentReincarnationAt(ctx, agent.ID); err != nil {
		slog.WarnContext(ctx, "agent detail: reading latest completed reincarnation failed; omitting lastReincarnatedAt",
			"agent_id", agent.ID, "error", err)
	} else if ts != nil {
		t := ts.UTC()
		lastReincarnatedAt = &t
	}

	// Compute capabilities for this agent
	identity := GetIdentityFromContext(ctx)
	canViewClusterIdentity := agent.EffectiveConfig != nil &&
		agent.EffectiveConfig.KubernetesIdentity != nil &&
		s.callerCanViewAgentClusterIdentity(ctx, identity, agent)
	badgeHarness := agentBadgeHarness(agent, resolvedHarness)
	resp := AgentWithCapabilities{
		Agent:               *agent,
		ResolvedHarness:     resolvedHarness,
		HarnessCapabilities: &harnessCaps,
		Harness:             badgeHarness,
		HarnessVendor:       harness.Vendor(resolvedHarness),
		ModelSize:           effectiveAgentModelSize(agent, badgeHarness),
		EffectiveConfig:     agentEffectiveConfigView(agent, canViewClusterIdentity),
		CloudLogging:        s.logQueryService != nil,
		SSHHostKey:          s.agentSSHHostKey(agent),
		ActivitySince:       activitySince,
		IdleSuspendAt:       idleSuspendAt,
		LastReincarnatedAt:  lastReincarnatedAt,
	}
	if identity != nil {
		resp.Cap = s.authzService.ComputeCapabilities(ctx, identity, agentResource(agent))

		// Compute detailed messageability with reachable counts for the detail endpoint.
		projectAgentsResult, err := s.store.ListAgents(ctx, store.AgentFilter{ProjectID: agent.ProjectID}, store.ListOptions{})
		if err == nil {
			resp.Messageability = s.ComputeMessageabilityDetail(ctx, identity, agent, projectAgentsResult.Items)
		} else {
			resp.Messageability = s.ComputeMessageability(ctx, identity, agent)
		}
	}
	access := s.agentEditAccessFor(ctx, GetIdentityFromContext(ctx), agent, resp.Cap)
	access.HeldEdits = s.heldEditsEnabled()
	resp.Editability = buildAgentEditability(agent, access)

	// The resolved container TZ, as on the PATCH response, for a caller who
	// may view the agent's env: the zone can come from a user, project, hub
	// or broker TZ env var (ptone/scion#2767). Others get neither field.
	if s.envViewAllowed(ctx, GetIdentityFromContext(ctx), agent, resp.Cap) {
		tz, err := s.agentTZ(ctx, agent)
		switch {
		case err != nil && unavailableOnTZError:
			slog.WarnContext(ctx, "agent detail: reading stored TZ settings failed", "agent_id", agent.ID, "scope", tzReadScope(err))
			writeEnvSettingsUnavailable(w)
			return
		case err != nil:
			slog.WarnContext(ctx, "agent response after a committed write: reading stored TZ settings failed; omitting the resolved timezone",
				"agent_id", agent.ID, "scope", tzReadScope(err))
		default:
			resp.ResolvedTimezone = &tz.TZ
			resp.TimezoneSource = &tz.Source
		}
	}

	// The authority state and any withheld ceiling-optional scopes are
	// included on the single-agent GET, for the agent itself too
	// (agent_authority_handlers.go). A request made with an agent delegated
	// credential gets neither, as on the delegated agent list: its principal
	// visibility would be decided through the delegated procedure, so the
	// state is left out rather than redacted.
	if identity := GetIdentityFromContext(ctx); !isDelegatedAgentIdentity(identity) {
		authReader := s.newAgentAuthorityReader(identity)
		resp.Authority = authReader.authority(ctx, agent)
		if resp.Authority != nil && resp.Authority.State == api.AgentAuthorityLive {
			resp.WithheldScopes = authReader.withheldScopes(ctx, agent)
		}
	}

	if s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) && agent.ProjectID != "" {
		if project, err := s.store.GetProject(ctx, agent.ProjectID); err == nil && project != nil {
			status := s.resolveTrajectoryCapturePolicy(ctx, project)
			resp.TrajectoryCapture = &status
		}
	}

	resp.AppliedConfig, resp.PendingConfig = s.redactAgentConfigsForResponse(resp.AppliedConfig, resp.PendingConfig, s.envViewAllowed(ctx, GetIdentityFromContext(ctx), agent, resp.Cap))
	if r.URL.Query().Get("view") == agentViewEdit && s.heldEditsEnabled() {
		// The applied config with every pending key applied, as the
		// edit form shows it; the same env gate as the applied config.
		// With held edits off, pending edits are inert and not shown.
		next := s.effectiveNextRun(ctx, agent)
		if next == agent.AppliedConfig {
			next = cloneAppliedConfig(next)
			if next != nil {
				next.CreateInputs = nil
			}
		}
		resp.EffectiveNextRun = redactAppliedConfigEnvForResponse(next, s.envViewAllowed(ctx, GetIdentityFromContext(ctx), agent, resp.Cap))
	}

	writeJSON(w, http.StatusOK, resp)
}

// setDeletionBlocksStart sets agent.Deletion.BlocksStart to the current
// start-gate answer for the single-agent GET (ptone/scion#3098), so a client
// can word the delete banner and gate Start from the hub's answer instead of
// inferring it from the stage. It does nothing when there is no deletion
// view. If the check cannot be read, the field stays absent and the GET
// still succeeds.
func (s *Server) setDeletionBlocksStart(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.Deletion == nil {
		return
	}
	blocked, err := s.deleteBlocksStart(ctx, agent)
	if err != nil && requestEnded(ctx, err) {
		// The caller's own request ended: an ordinary outcome, not a store
		// failure (the start gate sorts it the same way).
		slog.InfoContext(ctx, "agent get: the request ended before the deletion blocksStart check; omitting it",
			"agent_id", agent.ID, "error", err)
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "agent get: could not compute deletion blocksStart; omitting it",
			"agent_id", agent.ID, "error", err)
		return
	}
	agent.Deletion.BlocksStart = &blocked
}

// agentEditAccessFor computes what the caller may edit on agent, for the
// GET response's editability: caps are the caller's capabilities on the
// agent. Changing the role needs what a role-changing reincarnation needs
// (reincarnateAuthorityFor): agent.lifecycle, authority to delegate the
// role (CanDelegate) and a credential whose scopes cover it. It is probed
// with the agent's current role.
func (s *Server) agentEditAccessFor(ctx context.Context, identity Identity, agent *store.Agent, caps *Capabilities) agentEditAccess {
	if identity == nil || caps == nil {
		return agentEditAccess{}
	}
	access := agentEditAccess{CanUpdate: slices.Contains(caps.Actions, string(ActionUpdate))}
	if access.CanUpdate {
		// The GET does not fail on an unreadable broker record: the
		// editability then shows the conservative disposition, and a
		// PATCH that depends on the record answers 503 (ptone/scion#7544).
		access.Broker, _ = s.agentBrokerStartSupport(ctx, agent)
	}
	if !access.CanUpdate || !slices.Contains(caps.Actions, string(ActionLifecycle)) || s.authzService == nil {
		return access
	}
	role, _ := agentRoleAndScopes(agent)
	decision := s.authzService.CanDelegate(ctx, identity, GrantDescriptor{
		Type:      GrantTypeAgentDelegation,
		AgentRole: string(role),
		ProjectID: agent.ProjectID,
		ScopeType: store.RoleScopeProject,
		ScopeID:   agent.ProjectID,
	})
	if !decision.Allowed {
		return access
	}
	// The ceiling half of reincarnateAuthorityFor, check-only: the caller's
	// credential scopes must cover the role. A lookup error counts as not
	// allowed. The role actually requested is checked again, with the
	// rest of the authority rules, when the reincarnation is asked for.
	ceiling, prov, err := s.authzService.SourceEffectCeiling(ctx, identity)
	if err != nil {
		return access
	}
	_, _, access.CanChangeRole = childRoleWithinCeiling(uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling), role, true)
	return access
}

func (s *Server) updateAgent(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.applyAgentUpdate(w, r, agent)
}

// applyAgentUpdate is the single code path behind every route that mutates a
// single agent's mutable fields (name/labels/annotations/taskSummary/config/
// GCP identity) -- the global PATCH /api/v1/agents/{id} and the
// project-scoped PATCH /api/v1/projects/{id}/agents/{agentId}. Both routes
// resolve their own *store.Agent and pass it in here, so both get the same
// authorization and the same field-level rules; the project-scoped route
// used to reimplement a smaller, unauthorized subset of this instead.
func (s *Server) applyAgentUpdate(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	ctx := r.Context()

	// Agents may never modify agent labels (ptone/scion#9521). Check explicitly
	// before general authorization when the caller is an agent principal and
	// the request includes a labels field, without altering non-label behavior.
	// Bound the pre-auth read with http.MaxBytesReader so an agent caller cannot
	// force unbounded buffering before authorization runs.
	var preReadBody []byte
	var bodyPreRead bool
	if isAgentDerivedCaller(ctx) && r.Body != nil {
		var err error
		preReadBody, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxSettingsBodySize))
		if err != nil {
			if isMaxBytesError(err) {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
					"request body exceeds maximum size", nil)
				return
			}
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(preReadBody))
		bodyPreRead = true
		if patchBodyHasLabelsField(preReadBody) {
			writeForbidden(w, errMsgAgentsCannotEditLabels)
			return
		}
	}

	// This handler had no authorization of any kind before #591: any
	// authenticated caller could rename, relabel and rewrite the config of any
	// agent on the hub, including its GCP identity.
	if !s.authorize(w, r, agentResource(agent), ActionUpdate) {
		return
	}
	if agent.IsUnderCaptureHold() {
		deleteInProgressRefusal(agent.ID).write(w)
		return
	}
	if err := s.checkWorkspaceMigrationClaim(ctx, agent.ProjectID); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	var updates struct {
		Name         string                 `json:"name,omitempty"`
		Labels       map[string]string      `json:"labels,omitempty"`
		Annotations  map[string]string      `json:"annotations,omitempty"`
		TaskSummary  string                 `json:"taskSummary,omitempty"`
		Config       *api.ScionConfig       `json:"config,omitempty"`
		GCPIdentity  *GCPIdentityAssignment `json:"gcp_identity,omitempty"`
		StateVersion int64                  `json:"stateVersion"`
		// ExplicitTimezone pins (an IANA zone name) or unpins ("") the
		// agent's container timezone. Absent leaves the pin unchanged. It
		// is accepted in any phase and applies at the next start.
		ExplicitTimezone *string `json:"explicitTimezone,omitempty"`
		// AgentRole is refused with held edits on (the role changes
		// through reincarnate; held role edits are not stored yet).
		// Without them it is ignored, as before.
		AgentRole *string `json:"agentRole,omitempty"`
		// SuspendPolicy sets the agent's automatic suspension policy
		// ("auto" or "never"). Tier-T0 immediate metadata, gated by the
		// lifecycle.never_suspend experiment.
		SuspendPolicy *string `json:"suspendPolicy,omitempty"`
		// Avatar specifies an optional explicit avatar assignment (family,
		// body, palette) validated against the Hub's installed catalog.
		Avatar *avatars.ExplicitRequest `json:"avatar,omitempty"`
	}

	// The body is read into a buffer, rather than decoded straight off
	// r.Body via readJSON, because recordExplicitEdits (ptone/scion#2493)
	// needs a second, raw look at the same bytes: which keys the request's
	// "config" object actually contains, not just what updates.Config
	// decoded to (every ScionConfig field is `omitempty`, so an omitted key
	// and an explicit zero value are otherwise indistinguishable).
	var body []byte
	if bodyPreRead {
		body = preReadBody
	} else if r.Body != nil {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxSettingsBodySize))
		if err != nil {
			if isMaxBytesError(err) {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
					"request body exceeds maximum size", nil)
				return
			}
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
	}
	if err := json.Unmarshal(body, &updates); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// Execution containers hold human CLI credentials (ptone/scion#8812 §3.4 S8):
	// ownership cannot be changed. Refuse any PATCH that attempts to set or
	// clear ownerId/owner_id on an execution container.
	if isShellAgent(agent) && patchBodyHasOwnerField(body) {
		writeForbidden(w, "execution container: ownership cannot be changed")
		return
	}

	// presentConfigKeys mirrors the keys present in the request's raw
	// "config" JSON object, for recordExplicitEdits' "present keys only"
	// rule (see its doc comment). Left nil (and therefore inert) when
	// updates.Config is nil or the raw object can't be recovered for
	// whatever reason -- recordExplicitEdits treats a nil/empty map as
	// "nothing present", which is always the safe direction here.
	//
	// Keys are lower-cased: encoding/json itself matches struct field names
	// case-insensitively when there is no exact match (so a non-canonical
	// caller's `"System_Prompt"` still decodes into cfg.SystemPrompt), and
	// the presence check must agree with that or a non-canonical-case
	// request would decode the field but be read as "absent" and silently
	// dropped from CreateInputs.
	var presentConfigKeys map[string]bool
	var rawFields map[string]json.RawMessage
	if updates.Config != nil {
		var rawTop struct {
			Config json.RawMessage `json:"config"`
		}
		if err := json.Unmarshal(body, &rawTop); err == nil && len(rawTop.Config) > 0 {
			if err := json.Unmarshal(rawTop.Config, &rawFields); err == nil {
				presentConfigKeys = make(map[string]bool, len(rawFields))
				for k := range rawFields {
					presentConfigKeys[strings.ToLower(k)] = true
				}
			}
		}
	}

	// S7 (ptone/scion#8812 §3.4): refuse any harness switch to or from the
	// reserved built-in "shell" execution container outright, before any
	// optimistic-lock, phase, or state mutation.
	if msg := shellPatchHarnessSwitchError(agent, updates.Config, rawFields); msg != "" {
		ValidationError(w, msg, nil)
		return
	}

	// S7 (ptone/scion#8812 §3.4): on a shell execution container, every
	// top-level PATCH key outside the non-launch metadata allowlist (name,
	// labels, annotations, taskSummary, stateVersion) requires owner-human
	// authorization via authorizeAgentTargetAction (ActionAttach), blocking
	// project admins without attach and all agent principals. Unknown or
	// future top-level keys fail closed to ActionAttach by default.
	if isShellAgent(agent) && shellPatchHasNonMetadataKeys(body) {
		if !s.authorizeAgentLifecycle(w, r, agent, ActionAttach) {
			return
		}
	}

	// Env writes require agent.attach in addition to agent.update
	// (ptone/scion#5599), matching the env action route (agentActionPermission).
	// Checked before any optimistic-lock, phase, or state mutation so a caller
	// without attach is refused and nothing changes.
	if updates.Config != nil && parseEnvPatch(rawFields).hasEdits() {
		if !s.authorize(w, r, agentResource(agent), ActionAttach) {
			return
		}
	}

	// Image writes (including setting, echoing, or clearing with "" / null)
	// require agent.attach in addition to agent.update (ptone/scion#3402):
	// changing another user's agent image follows the same rule as attaching
	// to that agent. Checked before any optimistic-lock, phase, or state
	// mutation so a caller without attach is refused without disclosing
	// whether the image differs.
	if updates.Config != nil && (updates.Config.Image != "" || presentConfigKeys["image"]) {
		if !s.authorize(w, r, agentResource(agent), ActionAttach) {
			return
		}
	}

	// Check version for optimistic locking
	if updates.StateVersion != 0 && updates.StateVersion != agent.StateVersion {
		Conflict(w, "Version conflict - resource was modified")
		return
	}

	heldEdits := s.heldEditsEnabled()

	if updates.SuspendPolicy != nil {
		if !s.experimentEnabled(experiments.NeverSuspend) {
			writeError(w, http.StatusBadRequest, ErrCodeExperimentDisabled,
				"experiment_disabled: "+experiments.NeverSuspend+" is off; suspendPolicy cannot be set on this hub",
				map[string]interface{}{"experiment": experiments.NeverSuspend})
			return
		}
		if !store.IsValidSuspendPolicy(*updates.SuspendPolicy) {
			ValidationError(w, "invalid suspend policy: "+*updates.SuspendPolicy, map[string]interface{}{"field": "suspendPolicy"})
			return
		}
	}

	if updates.Avatar != nil && s.avatarService != nil {
		if _, err := s.avatarService.ValidateExplicit(*updates.Avatar); err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "avatar"})
			return
		}
	}

	// Refuse, before anything is written, a request that names a key the
	// mutability table locks for this agent (agent_config_mutability.go):
	// the same rule GET editability reports.
	var appliedFixed *api.ScionConfig
	if updates.Config != nil {
		resolvedHarness, _ := s.resolveAgentHarnessCapabilities(ctx, agent)
		appliedFixed = appliedFixedValues(agent, resolvedHarness)
	}
	if ref := lockedPatchKeysFor(agent, heldEdits, presentAgentPatchKeys(updates.Name, updates.Labels, updates.Annotations, updates.TaskSummary, updates.AgentRole != nil, updates.GCPIdentity != nil, updates.ExplicitTimezone != nil, updates.SuspendPolicy != nil, updates.Avatar != nil), rawFields, updates.Config, appliedFixed); ref != nil {
		writePatchRefusal(w, agent, ref, updates.Config != nil)
		return
	}
	// A fixed config key that got past lockedPatchKeys is an unchanged echo,
	// which is ignored: drop it before anything below reads the request, so
	// it is neither merged into InlineConfig nor recorded as an explicit
	// edit that later reincarnations would replay.
	dropFixedConfigKeys(updates.Config, rawFields, presentConfigKeys)

	if updates.ExplicitTimezone != nil {
		if !agent.DeletedAt.IsZero() {
			Conflict(w, "explicitTimezone cannot be updated for deleted agents")
			return
		}
		// Validate before any write so a bad zone changes nothing.
		if _, err := applyExplicitTimezoneEdit(&store.AgentAppliedConfig{}, *updates.ExplicitTimezone); err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "explicitTimezone"})
			return
		}
	}

	// warnings are returned with the updated agent.
	var warnings []string
	// The disposition's config keys, set by the config write below, and
	// the agent's metadata as it stood before the writes, to tell an
	// unchanged echo from an edit.
	var configApplied, configHeldForReincarnate []string
	before := agentPatchSnapshotOf(agent)
	timezoneChanged := false

	// Adopt a TZ that an older hub persisted in the env records into
	// ExplicitTimezone before anything below reads or writes the agent's
	// TZ, and in particular before config.env's TZ is stripped.
	adoptLegacyTZ(agent.AppliedConfig)

	// Apply updates
	if updates.Name != "" {
		if _, err := api.ValidateDisplayName(updates.Name); err != nil {
			ValidationError(w, "Invalid name: "+err.Error(), nil)
			return
		}
		agent.Name = updates.Name
	}
	if updates.Labels != nil {
		if err := labels.Validate(updates.Labels); err != nil {
			ValidationError(w, "Invalid labels: "+err.Error(), nil)
			return
		}
		agent.Labels = updates.Labels
	}
	if updates.Annotations != nil {
		agent.Annotations = keepPersistenceStamp(agent.Annotations, updates.Annotations)
	}
	if updates.TaskSummary != "" {
		agent.TaskSummary = updates.TaskSummary
	}

	// Apply config updates. Without held edits (hub.agent_edit_held off)
	// they are allowed for a non-deleted agent with no container: created,
	// stopped, error or suspended. Every start of such an agent -- a first
	// start, a fresh start of a stopped or failed agent, and a resume of a
	// suspended one -- creates a new container from AppliedConfig, so the
	// edit is dispatched with it. Agents with a live container, or one
	// being created or removed, are refused. With held edits on,
	// applyAgentConfigUpdateHeld keeps such edits as the agent's pending
	// config instead (agent_pending_config.go).
	var configHeld, pendingSaved, pendingFolded, pendingSuperseded, pendingUnappliable []string
	var pendingDrops map[string][]string
	if updates.Config != nil {
		if !agent.DeletedAt.IsZero() {
			Conflict(w, "Config cannot be updated for deleted agents")
			return
		}
		if heldEdits {
			out, ok := s.applyAgentConfigUpdateHeld(ctx, w, agent, configPatch{cfg: updates.Config, raw: rawFields, present: presentConfigKeys})
			if !ok {
				return
			}
			warnings = append(warnings, out.warnings...)
			configApplied, configHeld, configHeldForReincarnate = out.applied, out.held, out.heldForReincarnate
			pendingSaved, pendingFolded, pendingUnappliable = out.saved, out.folded, out.unappliable
			pendingSuperseded = out.superseded
			pendingDrops = out.drops
		} else {
			if !configPatchPhase(agent.Phase) {
				Conflict(w, configPatchPhaseMessage)
				return
			}
			if !s.validateAgentConfigPatch(ctx, w, agent, updates.Config, rawFields) {
				return
			}
			res, err := s.applyAgentConfigPatch(ctx, agent, configPatch{cfg: updates.Config, raw: rawFields, present: presentConfigKeys}, canViewAgentEnv(ctx, s, agent),
				func() (brokerStartSupport, error) { return s.agentBrokerStartSupport(ctx, agent) })
			if err != nil {
				// The in-memory writes are discarded: nothing is persisted.
				writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, brokerUnavailableMessage, nil)
				return
			}
			warnings = append(warnings, res.warnings...)
			configApplied, configHeldForReincarnate = res.applied, res.heldForReincarnate
			// A pending value stored while held edits were on must not be
			// applied later over the value written now.
			pendingSuperseded = dropPendingKeysNamed(agent, presentConfigKeys)
		}
	}
	// With held edits off, stored pending edits are inert: every PATCH
	// that persists the row clears them in the same whole-row
	// compare-and-set (ptone/scion#5864), so a later turn of the
	// experiment never applies edits saved under an earlier one. The keys
	// the request named are audited as superseded above; the rest as
	// experiment_off. Only a well-formed off clears (heldEditsClearable):
	// a malformed experiments document leaves them inert.
	var pendingExperimentOff []string
	if !heldEdits && !agent.PendingConfig.IsEmpty() && s.heldEditsClearable() {
		pendingExperimentOff = pendingConfigKeys(agent.PendingConfig)
		agent.PendingConfig = nil
	}

	// Held T3 role edit (ptone/scion#3978): in created or deleted phase
	// lockedPatchKeysFor already rejected agentRole with 409. With heldEdits
	// on, validate, authorize, and store in PendingConfig with zero runtime
	// authority granted until reincarnation.
	if heldEdits && updates.AgentRole != nil {
		saved, superseded, ok := holdAgentRolePatch(ctx, s, w, r, agent, *updates.AgentRole)
		if !ok {
			return
		}
		if saved {
			pendingSaved = sortedUnion(pendingSaved, []string{"agentRole"})
			configHeldForReincarnate = sortedUnion(configHeldForReincarnate, []string{"agentRole"})
		}
		if superseded {
			pendingSuperseded = sortedUnion(pendingSuperseded, []string{"agentRole"})
		}
	}

	// Apply GCP identity update (immediate in 'created' phase; held in
	// PendingConfig in other non-deleted phases when heldEdits is on).
	//
	// saWrite is the service-account assignment change committed with the
	// agent row: an assign-mode result (an assigned account, or passthrough
	// translated to the host account) records this caller as the source,
	// under the caller's frozen ceiling; any other result clears it.
	var saWrite *saAssignmentWrite
	if updates.GCPIdentity != nil {
		if agent.Phase != string(state.PhaseCreated) {
			if !heldEdits {
				Conflict(w, "GCP identity can only be updated for agents in 'created' phase")
				return
			}
			saved, superseded, ok := holdAgentGCPIdentityPatch(ctx, s, w, r, agent, updates.GCPIdentity)
			if !ok {
				return
			}
			if saved {
				pendingSaved = sortedUnion(pendingSaved, []string{"gcp_identity"})
				configHeldForReincarnate = sortedUnion(configHeldForReincarnate, []string{"gcp_identity"})
			}
			if superseded {
				pendingSuperseded = sortedUnion(pendingSuperseded, []string{"gcp_identity"})
			}
		} else {
			if agent.AppliedConfig == nil {
				agent.AppliedConfig = &store.AgentAppliedConfig{}
			}
			switch updates.GCPIdentity.MetadataMode {
			case store.GCPMetadataModeBlock:
				agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModeBlock,
				}
			case store.GCPMetadataModePassthrough:
				// Passthrough exposes the broker's own GCP identity to the agent
				// container. The create path (see createAgentInProject) enforces
				// broker-owner/admin + actAs restriction for passthrough. This
				// PATCH path must enforce the same restriction — without it,
				// "create without passthrough, then PATCH it in" bypasses the
				// create-path gate. Both checks live in
				// authorizePassthroughIdentity.
				if agent.RuntimeBrokerID == "" {
					ValidationError(w, "GCP identity passthrough requires a runtime broker, but this agent has no broker assigned", nil)
					return
				}
				broker, err := s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
				if err != nil {
					writeErrorFromErr(w, err, "")
					return
				}
				if !s.authorizePassthroughIdentity(w, r, broker, agent.ProjectID, SurfacePassthroughPatch) {
					return
				}
				agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModePassthrough,
				}
				// Passthrough-to-assign translation for cloudrun-sandbox runtimes
				// (same logic as the create path — see createAgentInProject).
				// The project supplies its active profile when the agent names
				// none; a failed lookup fails the request rather than resolving
				// the profile without it.
				passthroughProject, err := s.store.GetProject(ctx, agent.ProjectID)
				if err != nil {
					writeErrorFromErr(w, err, "")
					return
				}
				if err := s.translatePassthroughForSandbox(ctx, r, agent, agent.RuntimeBrokerID, passthroughProject); err != nil {
					slog.ErrorContext(ctx, "passthrough-to-assign translation failed (PATCH)",
						"agent", agent.ID, "broker", agent.RuntimeBrokerID, "error", err)
					writePassthroughTranslationError(w, err)
					return
				}
			case store.GCPMetadataModeAssign:
				if updates.GCPIdentity.ServiceAccountID == "" {
					ValidationError(w, "service_account_id is required when metadata_mode is 'assign'", nil)
					return
				}
				sa, err := s.resolveGCPServiceAccountRef(ctx, agent.ProjectID, updates.GCPIdentity.ServiceAccountID)
				if err != nil {
					if writeGCPSAAmbiguous(w, err) {
						return
					}
					// Was writeErrorFromErr(w, err, "GCP service account not found"),
					// which was wrong twice over. That third parameter is requestID,
					// not a message, so the string shipped in the response's requestId
					// field while the message read "Resource not found" — and the
					// status was 404, against 400 for the not-reachable branch twelve
					// lines down. Existence and reachability were distinguishable here
					// by status code even more plainly than by wording.
					//
					// errors.Is, not ==: see the create path.
					if errors.Is(err, store.ErrNotFound) {
						ValidationError(w, msgSANotAvailableInProject, nil)
						return
					}
					writeErrorFromErr(w, err, "")
					return
				}
				// These two checks mirror the create path (see the assign branch of
				// createAgentInProject) deliberately, character for character. Without
				// them, "create with no service account, then PATCH one in" walks
				// straight around the hardened create path — it needs only update
				// rights on the agent, which the creator has by definition.
				//
				// Kept as a near-duplicate rather than factored into a shared helper on
				// purpose. That duplication has now paid for itself once: the ScopeID
				// equality it describes became scope-aware in P4 item F, and the site
				// was found by grepping for the create path's shape. The property is
				// worth preserving — keep these greppably identical to the create path.
				if !sa.ReachableFromProject(agent.ProjectID) {
					ValidationError(w, msgSANotAvailableInProject, nil)
					return
				}
				if !gcpServiceAccountVerified(sa) {
					writeIdentityNotVerified(w, sa)
					return
				}
				// Parity with the create path, and now literally the same call.
				// PATCH is the surface that most needs it: reassigning an existing
				// agent's identity is the cheapest way to acquire a service account
				// you could not have been given at create time.
				if !s.authorizeSAAssignment(w, r, sa, agent.ProjectID, SurfaceAgentPatch) {
					return
				}
				agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
					MetadataMode:        store.GCPMetadataModeAssign,
					ServiceAccountID:    sa.ID,
					ServiceAccountEmail: sa.Email,
					ProjectID:           sa.ProjectID,
				}
			default:
				ValidationError(w, "invalid metadata_mode: must be 'block', 'passthrough', or 'assign'", nil)
				return
			}
			saWrite = &saAssignmentWrite{}
			if agentHasAssignModeIdentity(agent) {
				origin := store.SAAssignmentOriginUpdate
				if updates.GCPIdentity.MetadataMode == store.GCPMetadataModePassthrough {
					origin = store.SAAssignmentOriginHostPassthroughTranslation
				}
				ceiling, prov, ok := s.saAssignmentSourceCeiling(w, r,
					Resource{Type: "agent", ID: agent.ID, ParentType: "project", ParentID: agent.ProjectID}, ActionUpdate)
				if !ok {
					return
				}
				saWrite.Assignment = newSAAssignment(agent, origin, ceiling, prov)
			}
		}
	}

	// Writer (b) of ExplicitTimezone. Unlike config edits it is accepted in
	// any phase; a running container keeps its TZ until the next start.
	if updates.ExplicitTimezone != nil {
		if agent.AppliedConfig == nil {
			agent.AppliedConfig = &store.AgentAppliedConfig{}
		}
		// Warn only when the edit changes the zone the agent resolves to
		// while a container is live; any other phase picks the zone up at
		// its next start anyway. A same-zone re-pin that only clears the
		// legacy label, or an unpin that falls back to the same zone, leaves
		// the container as it is.
		live := phaseHasLiveContainer(agent.Phase)
		var zoneBefore string
		if live {
			tzBefore, err := s.agentTZ(ctx, agent)
			if err != nil {
				slog.WarnContext(ctx, "agent update: reading stored TZ settings failed; nothing written", "agent_id", agent.ID, "scope", tzReadScope(err))
				writeEnvSettingsUnavailable(w)
				return
			}
			zoneBefore = tzBefore.TZ
		}
		changed, err := applyExplicitTimezoneEdit(agent.AppliedConfig, *updates.ExplicitTimezone)
		if err != nil {
			ValidationError(w, err.Error(), map[string]interface{}{"field": "explicitTimezone"})
			return
		}
		timezoneChanged = changed
		if live && changed {
			tzAfter, err := s.agentTZ(ctx, agent)
			if err != nil {
				slog.WarnContext(ctx, "agent update: reading stored TZ settings failed; nothing written", "agent_id", agent.ID, "scope", tzReadScope(err))
				writeEnvSettingsUnavailable(w)
				return
			}
			if tzAfter.TZ != zoneBefore {
				warnings = append(warnings, explicitTimezoneNextStartWarning)
			}
		}
	}

	// The resolved TZ for the response, read before anything is written
	// when the caller may view the agent's env (ptone/scion#5655): a
	// stored settings read error answers 503 with nothing committed, and
	// never a lower-precedence zone. Callers without env view receive
	// neither key, as on GET. The writes below do not change any input of
	// the TZ chain beyond the in-memory agent already updated.
	var resolvedTimezone, timezoneSource *string
	if canViewAgentEnv(ctx, s, agent) {
		tz, tzErr := s.agentTZ(ctx, agent)
		if tzErr != nil {
			slog.WarnContext(ctx, "agent update: reading stored TZ settings failed; nothing written", "agent_id", agent.ID, "scope", tzReadScope(tzErr))
			writeEnvSettingsUnavailable(w)
			return
		}
		resolvedTimezone = &tz.TZ
		timezoneSource = &tz.Source
	}

	// SuspendPolicy update: warn if the harness cannot resume (design §4.6),
	// persist via conditional SetAgentSuspendPolicy with in-transaction
	// before/after audit when the value actually transitions, and report
	// suspensionInFlight if a stop or suspend is already in flight (design §4.2
	// point 3). Always run writeSuspendPolicyTx when updates.SuspendPolicy != nil
	// rather than trusting the handler-entry snapshot, so concurrent PATCHes
	// serialize on the row lock and derive audit + disposition from the atomic
	// transition result.
	if updates.SuspendPolicy != nil && *updates.SuspendPolicy == store.SuspendPolicyNever {
		if ok, harnessType, reason := s.harnessSupportsResume(ctx, agent); !ok {
			switch {
			case harnessType != "":
				warnings = append(warnings, fmt.Sprintf("harness %q does not support resume; this agent is never auto-suspended so suspendPolicy=%q has no effect", harnessType, store.SuspendPolicyNever))
			case reason != "":
				warnings = append(warnings, fmt.Sprintf("%s; suspendPolicy=%q may have no effect", reason, store.SuspendPolicyNever))
			default:
				warnings = append(warnings, fmt.Sprintf("unable to verify whether this agent's harness supports resume; suspendPolicy=%q may have no effect", store.SuspendPolicyNever))
			}
		}
	}

	needsRowUpdate := updates.Name != "" ||
		updates.Labels != nil ||
		updates.Annotations != nil ||
		updates.TaskSummary != "" ||
		updates.Config != nil ||
		updates.AgentRole != nil ||
		updates.GCPIdentity != nil ||
		updates.ExplicitTimezone != nil ||
		len(pendingExperimentOff) > 0

	var suspensionInFlight bool
	var suspendPolicyChanged bool
	writeSuspendPolicyTx := func(tx store.Store, effectiveLimit int64) error {
		target := *updates.SuspendPolicy
		changed, err := tx.SetAgentSuspendPolicy(ctx, agent.ID, target)
		if err != nil {
			return err
		}
		if changed && target == store.SuspendPolicyNever && effectiveLimit > 0 {
			if err := checkNeverSuspendQuotaAfterWriteInTx(ctx, tx, agent.ProjectID, effectiveLimit); err != nil {
				return err
			}
		}
		suspendPolicyChanged = changed
		if changed {
			// suspend_policy is a binary enum ("auto" / "never"), so a
			// conditional transition to target came atomically from the other
			// value.
			beforePolicy := store.SuspendPolicyAuto
			if target == store.SuspendPolicyAuto {
				beforePolicy = store.SuspendPolicyNever
			}
			policyAudit := &store.MutationAuditRecord{
				MutationType:  mutationTypeAgentSuspendPolicySet,
				TargetType:    "agent",
				TargetID:      agent.ID,
				BeforeSummary: beforePolicy,
				AfterSummary:  target,
				Timestamp:     time.Now(),
			}
			auditActorFromContext(ctx).ApplyActor(policyAudit)
			applyHubActorFallback(policyAudit)
			if err := tx.CreateMutationAudit(ctx, policyAudit); err != nil {
				return fmt.Errorf("agent update suspend policy audit: %w", err)
			}
		}
		if target == store.SuspendPolicyNever {
			fresh, err := tx.GetAgent(ctx, agent.ID)
			if err != nil {
				return err
			}
			suspensionInFlight = isAutoSuspendInFlight(fresh)
		}
		return nil
	}

	labelsChanged := updates.Labels != nil && !maps.Equal(before.labels, agent.Labels)

	// Re-check for an active workspace migration claim inside the write
	// transaction after updating/locking the agent row, preserving the
	// Agent -> Project lock order used by CommitProjectWorkspaceMigration.
	checkMigrationClaimTx := func(tx store.Store) error {
		if agent.ProjectID == "" {
			return nil
		}
		if _, err := tx.GetProjectForUpdate(ctx, agent.ProjectID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return checkWorkspaceMigrationClaimInStore(ctx, tx, agent.ProjectID)
	}

	if updates.SuspendPolicy != nil {
		runPatchTx := func(effectiveLimit int64) error {
			return s.store.WithTx(ctx, func(tx store.Store) error {
				if needsRowUpdate {
					if err := tx.UpdateAgent(ctx, agent); err != nil {
						return err
					}
					if updates.Name != "" {
						keys := api.IdentityKeysFor(agent.Slug, agent.Name)
						if err := tx.ReplaceAgentIdentityKeys(ctx, agent.ID, agent.ProjectID, keys); err != nil {
							return err
						}
					}
					if saWrite != nil {
						if err := saWrite.apply(r, tx, agent.ID); err != nil {
							return err
						}
					}
					if labelsChanged {
						if err := writeAgentLabelsAuditTx(ctx, tx, agent.ID, before.labels, agent.Labels); err != nil {
							return err
						}
					}
				}
				if err := writeSuspendPolicyTx(tx, effectiveLimit); err != nil {
					return err
				}
				return checkMigrationClaimTx(tx)
			})
		}
		var err error
		if *updates.SuspendPolicy == store.SuspendPolicyNever {
			err = s.withNeverSuspendQuotaLock(ctx, projectQuotaSubject(agent), agent.ProjectID, runPatchTx)
		} else {
			err = runPatchTx(0)
		}
		if err != nil {
			if errors.Is(err, store.ErrQuotaExceeded) || errors.Is(err, ErrQuotaLockContention) {
				writeQuotaReserveError(w, store.LimitMaxNeverSuspendAgentsPerProject, err)
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		agent.SuspendPolicy = *updates.SuspendPolicy
		// Derive disposition.applied from the store's atomic transition result
		// rather than the handler-entry snapshot.
		if suspendPolicyChanged {
			if *updates.SuspendPolicy == store.SuspendPolicyNever {
				before.suspendPolicy = store.SuspendPolicyAuto
			} else {
				before.suspendPolicy = store.SuspendPolicyNever
			}
		} else {
			before.suspendPolicy = *updates.SuspendPolicy
		}
	} else if updates.Name != "" {
		// Name and its identity key are written in the same transaction:
		// the key row is what makes the key's per-project uniqueness a
		// database invariant, so it must never be able to drift from the
		// Name it was computed from. agent.Name is already updates.Name at
		// this point (set above), so this is {Slug, the display name's key}
		// when they differ, or the single row {Slug} when the display name's
		// key already equals it (e.g. a freshly created agent) -- the same
		// api.IdentityKeysFor create and restore use, so all three writers
		// agree on this set byte-for-byte.
		keys := api.IdentityKeysFor(agent.Slug, agent.Name)
		err := s.store.WithTx(ctx, func(tx store.Store) error {
			if err := tx.UpdateAgent(ctx, agent); err != nil {
				return err
			}
			if err := tx.ReplaceAgentIdentityKeys(ctx, agent.ID, agent.ProjectID, keys); err != nil {
				return err
			}
			if saWrite != nil {
				if err := saWrite.apply(r, tx, agent.ID); err != nil {
					return err
				}
			}
			if labelsChanged {
				if err := writeAgentLabelsAuditTx(ctx, tx, agent.ID, before.labels, agent.Labels); err != nil {
					return err
				}
			}
			return checkMigrationClaimTx(tx)
		})
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
	} else if saWrite != nil {
		// The GCP identity and its service-account assignment are written
		// in one transaction: neither commits without the other.
		err := s.store.WithTx(ctx, func(tx store.Store) error {
			if err := tx.UpdateAgent(ctx, agent); err != nil {
				return err
			}
			if err := saWrite.apply(r, tx, agent.ID); err != nil {
				return err
			}
			if labelsChanged {
				if err := writeAgentLabelsAuditTx(ctx, tx, agent.ID, before.labels, agent.Labels); err != nil {
					return err
				}
			}
			return checkMigrationClaimTx(tx)
		})
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
	} else if labelsChanged {
		err := s.store.WithTx(ctx, func(tx store.Store) error {
			if err := tx.UpdateAgent(ctx, agent); err != nil {
				return err
			}
			if err := writeAgentLabelsAuditTx(ctx, tx, agent.ID, before.labels, agent.Labels); err != nil {
				return err
			}
			return checkMigrationClaimTx(tx)
		})
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
	} else if err := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.UpdateAgent(ctx, agent); err != nil {
			return err
		}
		return checkMigrationClaimTx(tx)
	}); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	if len(pendingFolded) > 0 {
		s.auditPendingConfig(ctx, agent.ID, mutationTypeAgentPendingConfigApplied, pendingFolded, pendingFoldTriggerUpdate)
	}
	if len(pendingSaved) > 0 {
		s.auditPendingConfig(ctx, agent.ID, mutationTypeAgentPendingConfigSaved, pendingSaved, "")
	}
	s.auditUnappliablePendingKeys(ctx, agent.ID, pendingUnappliable)
	s.auditDroppedPendingKeys(ctx, agent.ID, pendingDrops)
	if len(pendingSuperseded) > 0 {
		s.auditPendingConfig(ctx, agent.ID, mutationTypeAgentPendingConfigDiscarded, pendingSuperseded, pendingDiscardTriggerSuperseded)
	}
	if len(pendingExperimentOff) > 0 {
		s.auditPendingConfig(ctx, agent.ID, mutationTypeAgentPendingConfigDiscarded, pendingExperimentOff, pendingDiscardTriggerExperimentOff)
	}

	if updates.Avatar != nil && s.avatarService != nil {
		if _, err := s.avatarService.SetExplicit(ctx, agent.ProjectID, agent.ID, *updates.Avatar); err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
	}
	agent.Avatar = resolveAgentAvatar(ctx, s, agent)

	disposition := agentUpdateDisposition(before, agent, configApplied, configHeldForReincarnate, timezoneChanged, saWrite != nil && saWrite.Assignment != nil)
	if updates.Avatar != nil {
		disposition.Applied = append(disposition.Applied, "avatar")
		sort.Strings(disposition.Applied)
	}
	if len(configHeld) > 0 {
		disposition.Held = configHeld
	}
	writeJSON(w, http.StatusOK, agentUpdateResponse{
		Agent:              redactedAgentCopy(ctx, s, agent),
		ResolvedTimezone:   resolvedTimezone,
		TimezoneSource:     timezoneSource,
		Warnings:           warnings,
		Disposition:        disposition,
		SuspensionInFlight: suspensionInFlight,
	})
}

// isAutoSuspendInFlight reports whether a stop or suspend is already in flight
// on agent a (either an active idle-suspend claim, or a running agent whose
// run_intent has already been swapped to stopped).
func isAutoSuspendInFlight(a *store.Agent) bool {
	if a == nil {
		return false
	}
	if a.IdleSuspendClaimActive {
		return true
	}
	return a.Phase == string(state.PhaseRunning) && a.RunIntent == store.RunIntentStopped
}

// presentAgentPatchKeys lists the top-level wire keys an agent PATCH names,
// by the same presence rules applyAgentUpdate writes them with.
func presentAgentPatchKeys(name string, lbls, annotations map[string]string, taskSummary string, hasAgentRole, hasGCPIdentity, hasTimezone, hasSuspendPolicy, hasAvatar bool) []string {
	var keys []string
	if name != "" {
		keys = append(keys, "name")
	}
	if lbls != nil {
		keys = append(keys, "labels")
	}
	if annotations != nil {
		keys = append(keys, "annotations")
	}
	if taskSummary != "" {
		keys = append(keys, "taskSummary")
	}
	if hasAgentRole {
		keys = append(keys, "agentRole")
	}
	if hasGCPIdentity {
		keys = append(keys, "gcp_identity")
	}
	if hasTimezone {
		keys = append(keys, "explicitTimezone")
	}
	if hasSuspendPolicy {
		keys = append(keys, "suspendPolicy")
	}
	if hasAvatar {
		keys = append(keys, "avatar")
	}
	return keys
}

// writePatchRefusal answers an agent PATCH that names locked keys, by the
// precedence lockedPatchKeys documents: a deleted agent (409), then config
// in a phase that takes none (409, the phase message), then any other phase
// lock (409), then fixed keys that would change (400). details.fields maps
// each refused key to the reason.
func writePatchRefusal(w http.ResponseWriter, agent *store.Agent, ref *patchRefusal, hasConfig bool) {
	details := map[string]interface{}{"fields": ref.Fields}
	switch {
	case !agent.DeletedAt.IsZero():
		writeError(w, http.StatusConflict, ErrCodeConflict, "The agent is deleted and cannot be edited", details)
	case ref.Conflict && hasConfig && !configPatchPhase(agent.Phase):
		writeError(w, http.StatusConflict, ErrCodeConflict, configPatchPhaseMessage, details)
	case ref.Conflict:
		writeError(w, http.StatusConflict, ErrCodeConflict, "Some fields cannot be edited in the agent's current phase", details)
	default:
		ValidationError(w, "Some fields are set when the agent is created and cannot be changed", details)
	}
}

// configPatchPhaseMessage is the 409 for a config PATCH of an agent that
// has, or is creating or removing, a container.
const configPatchPhaseMessage = "Config can only be updated for agents in 'created', 'stopped', 'error' or 'suspended' phase"

// removedConfigEntries returns, by config json key, the entries a present,
// non-empty config key drops from the agent's inline config where the
// broker's start-time merge would keep them: it unites env and mcp_servers
// with the persisted maps and appends volumes to the persisted list, so a
// removal applies only at the next reincarnation. An emptied key is
// reported by reincarnateOnlyConfigEdits instead. present holds the
// request's lower-cased config keys. Auto-expose env keys, which the PATCH
// treats as untouched when absent, and TZ, which config.env never sets, are
// not counted. Volumes are named by target. canViewEnv gates env: a caller
// who cannot see the agent's env must not learn its key names, and their
// env map cannot be trusted to list every live key. Each list is sorted.
func removedConfigEntries(old, req *api.ScionConfig, present map[string]bool, canViewEnv bool) map[string][]string {
	if old == nil || req == nil {
		return nil
	}
	out := map[string][]string{}
	add := func(key string, removed []string) {
		if len(removed) > 0 {
			sort.Strings(removed)
			out[key] = removed
		}
	}
	if present["env"] && canViewEnv && len(req.Env) > 0 {
		var removed []string
		for k := range old.Env {
			if _, kept := req.Env[k]; kept || autoExposeEnvKeys[k] || k == agentTZEnvKey {
				continue
			}
			removed = append(removed, k)
		}
		add("env", removed)
	}
	if present["mcp_servers"] && len(req.MCPServers) > 0 {
		var removed []string
		for k, oldSrv := range old.MCPServers {
			newSrv, kept := req.MCPServers[k]
			if !kept || (!oldSrv.Disabled && newSrv.Disabled) {
				removed = append(removed, k)
			}
		}
		add("mcp_servers", removed)
	}
	if present["volumes"] && len(req.Volumes) > 0 {
		targets := make(map[string]bool, len(req.Volumes))
		for _, v := range req.Volumes {
			targets[v.Target] = true
		}
		var removed []string
		for _, v := range old.Volumes {
			if !targets[v.Target] {
				removed = append(removed, v.Target)
			}
		}
		add("volumes", removed)
	}
	return out
}

// removedEntriesWarnings returns the PATCH warnings naming the entries
// removedConfigEntries reports. Env keys recorded in ClearedFields are removed
// by the broker at the next start, whereas mcp_servers and volumes remain until
// the next reincarnation.
func removedEntriesWarnings(removed map[string][]string) []string {
	var out []string
	if r := removed["env"]; len(r) > 0 {
		out = append(out, "config.env: removed "+strings.Join(r, ", ")+" now; those variables will be removed at the next start")
	}
	for _, w := range []struct{ key, what string }{
		{"mcp_servers", "MCP servers"}, {"volumes", "volumes"},
	} {
		if r := removed[w.key]; len(r) > 0 {
			out = append(out, "config."+w.key+": removed "+strings.Join(r, ", ")+" now; the agent keeps those "+w.what+" until the next reincarnation (a plain start does not remove them)")
		}
	}
	return out
}

// configPatchPhase reports whether an agent PATCH may write config in
// phase: the phases with no container, whose next start creates one from
// AppliedConfig.
func configPatchPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseCreated, state.PhaseStopped, state.PhaseError, state.PhaseHalted, state.PhaseSuspended:
		return true
	}
	return false
}

// agentPatchSnapshot is the part of an agent an agent PATCH may write
// outside config, as it stood before the PATCH, so the disposition can
// leave out keys the request echoed unchanged.
type agentPatchSnapshot struct {
	name          string
	labels        map[string]string
	annotations   map[string]string
	taskSummary   string
	gcpIdentity   *store.GCPIdentityConfig
	suspendPolicy string
}

func agentPatchSnapshotOf(agent *store.Agent) agentPatchSnapshot {
	sp := agent.SuspendPolicy
	if sp == "" {
		sp = store.SuspendPolicyAuto
	}
	snap := agentPatchSnapshot{
		name:          agent.Name,
		labels:        maps.Clone(agent.Labels),
		annotations:   maps.Clone(agent.Annotations),
		taskSummary:   agent.TaskSummary,
		suspendPolicy: sp,
	}
	if agent.AppliedConfig != nil && agent.AppliedConfig.GCPIdentity != nil {
		id := *agent.AppliedConfig.GCPIdentity
		snap.gcpIdentity = &id
	}
	return snap
}

// agentUpdateDisposition builds the PATCH response's disposition: the wire
// keys whose value the request changed, listed by when the edit takes
// effect. A key sent with its current value is in no list, except
// gcp_identity when the PATCH records a service-account assignment for it
// (see saAssignmentRecorded below). Metadata, the
// GCP identity (writable only before the first start) and the timezone
// pin are applied; the config keys are split by configEditDisposition.
// held is reserved for config edits held while a container is live and is
// always empty, because such edits are refused; a timezone pin edited on a
// live agent is applied, with a warning only when the zone its next start
// gets changes. before is the agent as it stood before the writes, after
// the agent as written. saAssignmentRecorded reports that the PATCH wrote
// a service-account assignment row; gcp_identity is then listed under
// applied even when the request names the current account, because the
// row records this caller as its source.
func agentUpdateDisposition(before agentPatchSnapshot, after *store.Agent, configApplied, configHeldForReincarnate []string, timezoneChanged, saAssignmentRecorded bool) AgentUpdateDisposition {
	applied := append([]string{}, configApplied...)
	if after.Name != before.name {
		applied = append(applied, "name")
	}
	if !maps.Equal(after.Labels, before.labels) {
		applied = append(applied, "labels")
	}
	if !maps.Equal(after.Annotations, before.annotations) {
		applied = append(applied, "annotations")
	}
	if after.TaskSummary != before.taskSummary {
		applied = append(applied, "taskSummary")
	}
	var gcpAfter *store.GCPIdentityConfig
	if after.AppliedConfig != nil {
		gcpAfter = after.AppliedConfig.GCPIdentity
	}
	if saAssignmentRecorded || !reflect.DeepEqual(gcpAfter, before.gcpIdentity) {
		applied = append(applied, "gcp_identity")
	}
	if timezoneChanged {
		applied = append(applied, "explicitTimezone")
	}
	afterPolicy := after.SuspendPolicy
	if afterPolicy == "" {
		afterPolicy = store.SuspendPolicyAuto
	}
	if afterPolicy != before.suspendPolicy {
		applied = append(applied, "suspendPolicy")
	}
	sort.Strings(applied)
	return AgentUpdateDisposition{
		Applied:            applied,
		Held:               []string{},
		HeldForReincarnate: append([]string{}, configHeldForReincarnate...),
	}
}

// agentUpdateResponse is the agent PATCH response: the updated agent plus,
// for a caller who may view the agent's env, the container timezone it will
// get at its next start and the rung of the agent TZ chain that supplies it,
// and any warnings about the request. When included, resolvedTimezone is ""
// (source "none") when no TZ will be sent; pointers so "" still reaches the
// wire while unset means omitted.
type agentUpdateResponse struct {
	*store.Agent
	ResolvedTimezone *string  `json:"resolvedTimezone,omitempty"`
	TimezoneSource   *string  `json:"timezoneSource,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
	// Disposition names the keys the request changed, by when each takes
	// effect.
	Disposition AgentUpdateDisposition `json:"disposition"`
	// SuspensionInFlight is true when a PATCH setting suspendPolicy="never"
	// committed while a stop or suspend was already in flight (an active
	// idle-suspend claim, or a running agent whose run_intent is already
	// stopped); the in-flight operation is not canceled.
	SuspensionInFlight bool `json:"suspensionInFlight,omitempty"`
}

// checkBrokerAvailability verifies the agent's runtime broker is reachable.
// Returns true if the broker is available (or no broker is assigned).
// Returns false and writes a 503 error response if the broker is offline.
func (s *Server) checkBrokerAvailability(w http.ResponseWriter, r *http.Request, agent *store.Agent) bool {
	if s.brokerReachable(r.Context(), agent) {
		return true
	}
	RuntimeBrokerUnavailable(w, agent.RuntimeBrokerID, nil)
	return false
}

// brokerReachable reports whether the agent's runtime broker looks reachable,
// without writing a response. It returns true when no broker is assigned, and
// when the broker status cannot be read.
func (s *Server) brokerReachable(ctx context.Context, agent *store.Agent) bool {
	if agent.RuntimeBrokerID == "" {
		return true
	}

	// The control channel held by this node is the local fast path (no DB
	// query); brokerPresence checks it too.
	if s.controlChannel != nil && s.controlChannel.IsConnected(agent.RuntimeBrokerID) {
		return true
	}

	// Otherwise the broker's presence decides (brokerPresence: the registry
	// with hub.conduit on, and the legacy signals, which cover co-located
	// mode where there's no WebSocket).
	broker, err := s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil {
		s.agentLifecycleLog.Warn("Failed to check broker status", "brokerID", agent.RuntimeBrokerID, "error", err)
		// If we can't verify, let it through rather than blocking
		return true
	}

	return s.brokerRecordReachable(ctx, broker)
}

// brokerRecordReachable reports whether an already-loaded broker looks
// reachable: its presence (brokerPresence). It is the shared rule behind
// brokerReachable (lifecycle actions), the explicit-broker check in
// resolveRuntimeBroker (agent create), the retained-files purge and the move
// probes, so they cannot disagree about what "offline" means.
func (s *Server) brokerRecordReachable(ctx context.Context, broker *store.RuntimeBroker) bool {
	return s.brokerPresence(ctx, broker).Connected
}

func (s *Server) deleteAgent(w http.ResponseWriter, r *http.Request, id string) {
	agent, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.performAgentDelete(w, r, agent)
}

// performAgentDelete deletes an agent through the backend-driven engine
// (design ptone/scion#2483 §2.4): load, authorize, DeletedAt → 204, an
// active delete → join, placement pre-check → 409, broker availability →
// 503, claim, then start the
// engine and wait up to deleteSyncWait for its outcome. A fast delete answers
// 204 (or 502/409 on failure) exactly as before; a slow one answers 202
// {agentId, deletion} and its outcome arrives as events. A second DELETE
// joins the first and never gets 409 for the overlap.
func (s *Server) performAgentDelete(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	ctx := r.Context()
	ctx, span := tracer.Start(ctx, "hub.agent.delete")
	defer span.End()
	r = r.WithContext(ctx)
	// Note: HTTP error status is recorded by the otelhttp parent span.
	span.SetAttributes(
		attribute.String("scion.agent.id", agent.ID),
	)
	deadline := time.Now().Add(deleteSyncWaitFor(r))

	// Authorize through the shared agent-target rule: agent.delete on this
	// agent for every caller kind (an agent caller also needs the lifecycle
	// scope within the agent's project, and the delegation ceiling of every
	// live ancestor applies). Unknown caller kinds are denied.
	identity := GetIdentityFromContext(ctx)
	switch identity.(type) {
	case UserIdentity, AgentIdentity:
	default:
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"This action requires user or agent authentication", nil)
		return
	}
	if denial := s.authorizeAgentTargetAction(ctx, identity, agent, ActionDelete); denial != nil {
		writeAgentTargetDenial(w, r, identity, agent, ActionDelete, denial)
		return
	}
	// Whether the response may carry the deletion detail (failure code,
	// error text, claim): platform admins only (ptone/scion#3122).
	// Evaluated once here and passed to every writer below.
	isAdmin := callerSeesDeletionDetail(ctx)

	query := r.URL.Query()
	// Default deleteFiles and removeBranch to true for full cleanup.
	// Callers can explicitly set them to "false" to preserve files/branches.
	params := agentDeleteParams{
		deleteFiles:  query.Get("deleteFiles") != "false",
		removeBranch: query.Get("removeBranch") != "false",
		force:        query.Get("force") == "true",
		requestedBy:  identity.ID(),
	}
	// Execution containers hold human CLI credentials in $HOME (ptone/scion#8812
	// §3.4 I1/S8): a caller holding agent.delete without attach (such as a
	// project admin/owner) must not be able to preserve the container's files on
	// delete and inherit $HOME by creating a same-named agent. Force
	// deleteFiles=true unless the caller passes ActionAttach; if the attach
	// decision is indeterminate, fail closed with 503 rather than silently
	// overwriting the caller's deleteFiles=false choice.
	if isShellAgent(agent) && !params.deleteFiles {
		if denial := s.authorizeAgentTargetAction(ctx, identity, agent, ActionAttach); denial != nil {
			if denial.Indeterminate() {
				writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
					"Could not verify execution container attach authorization; retry", nil)
				return
			}
			params.deleteFiles = true
		}
	}

	for attempt := 0; ; attempt++ {
		// Idempotency: an already-deleted agent returns 204, except when
		// force=true targets a soft-deleted row whose retained-files purge is
		// under trajectory capture custody hold (P6.2 R3b/N2).
		if !agent.DeletedAt.IsZero() {
			if params.force && agent.IsUnderCaptureHold() {
				s.forceDeletePurgeHeldAgent(w, r, identity, agent, query.Get("reason"))
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// A live delete: join it rather than starting a second one. Never write
		// a force_delete audit/gap pair here because no forced dispatch is made.
		if deletionActive(agent) {
			s.joinAgentDeletion(w, r, agent.ID, agent.DeletionClaim, deadline, isAdmin)
			return
		}

		// The placement pre-check first (the claim repeats it on the row it
		// re-reads): an agent whose saved placement is inconsistent is
		// refused with its specific 409 whether or not its Runtime Broker
		// is reachable, force or not (ptone/scion#4959).
		if err := s.deletePlacementPreCheckRow(ctx, agent); err != nil {
			if !writeRuntimeTargetRefusal(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}

		// Advisory pre-claim authority-chain guard (not atomic with the delete
		// claim): deleting an agent that has live descendants on active
		// delegation edges would break their standing. Refuse with a
		// structured 409 listing the affected descendants unless force=true.
		if !params.force {
			descendants, truncated, err := findLiveChainDescendants(ctx, s.store, agent)
			if err != nil {
				if requestEnded(ctx, err) {
					writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeError,
						"delete cancelled before live descendant check completed", nil)
					return
				}
				s.agentLifecycleLog.Error("agent delete: failed to check live descendants",
					"agent_id", agent.ID, "project_id", agent.ProjectID, "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Failed to check live descendant agents before deletion", nil)
				return
			}
			if len(descendants) > 0 || truncated {
				writeAgentHasLiveDescendantsRefusal(w, agent, descendants, truncated)
				return
			}
		}

		// Tokenomics P6.2 H4/O5/R1: check project.trajectory.force_delete before
		// claiming whenever force=true targets an agent already under capture
		// hold (regardless of deleteFiles), or a non-held agent whose delete
		// removes files under custody hold. Audit and gap rows are written only
		// after the claim succeeds so no false gap is recorded on a lost race,
		// soft-deleted 204, or live-delete join (R3).
		retention, retainFiles := s.softDeleteSettings()
		wouldSoft := retention > 0 && !params.force && !params.hard && !agent.IsIncompleteCreate()
		preRemovesFiles := api.DeleteRemovesAgentFiles(params.deleteFiles, wouldSoft, retainFiles, false, false)
		if params.force && (agent.IsUnderCaptureHold() || (preRemovesFiles && s.shouldCaptureHold(ctx, agent, false))) {
			if !s.authorizeTrajectoryForceDelete(ctx, identity, agent) {
				writeError(w, http.StatusForbidden, ErrCodeCaptureForceDeleteForbidden,
					"Access denied: project.trajectory.force_delete is required to force-delete an agent under trajectory capture custody hold",
					map[string]interface{}{
						"agentId":   agent.ID,
						"projectId": agent.ProjectID,
					})
				return
			}
		}

		// Verify the broker is reachable before claiming, to avoid orphaned
		// containers. Force bypasses this so stuck agents can always be
		// cleaned up; managed agents have no broker; a created row with no
		// launch in flight, and a create the broker refused before it
		// created any container, dispatch best-effort (deleteSkipsBrokerCheck);
		// a finalizing row already ran its teardown, and its re-claim skips
		// the dispatch (ptone/scion#2890).
		finalizing := agent.DeletionState == store.DeletionStateFinalizing
		if !isManagedAgentRuntime(agent.Runtime) && !deleteSkipsBrokerCheck(agent) && !finalizing && !params.force && !s.checkBrokerAvailability(w, r, agent) {
			return
		}
		// Tokenomics P6.2 rollout-skew guard (ptone/scion#10610): before
		// claiming a non-forced delete that would send captureHold=true to a
		// runtime broker, verify the broker advertises Capabilities.CaptureHold.
		// An older broker ignores captureHold and deletes files without holding.
		if !isManagedAgentRuntime(agent.Runtime) && !deleteSkipsBrokerCheck(agent) && !finalizing && !params.force && preRemovesFiles && s.shouldCaptureHold(ctx, agent, false) {
			if err := s.checkBrokerCaptureHoldCapability(ctx, agent); err != nil {
				if !writeRuntimeTargetRefusal(w, err) {
					writeErrorFromErr(w, err, "")
				}
				return
			}
		}

		plan, err := s.claimAgentDeletion(ctx, agent.ID, params)
		if err != nil {
			// A placement refusal carries its details, as the engine's
			// answer for the same refusal does.
			if !writeRuntimeTargetRefusal(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
		if plan != nil {
			planRemovesFiles := api.DeleteRemovesAgentFiles(plan.req.DeleteFiles, plan.req.Soft, plan.req.Soft && !plan.req.DeleteFiles, false, false)
			if plan.req.Force && !plan.skipDispatch && (plan.wasHeld || (planRemovesFiles && s.shouldCaptureHold(ctx, plan.snapshot, false))) {
				if !s.authorizeTrajectoryForceDelete(ctx, identity, plan.snapshot) {
					s.restoreClaimedDeletionAfterForceGateFailure(ctx, plan)
					writeError(w, http.StatusForbidden, ErrCodeCaptureForceDeleteForbidden,
						"Access denied: project.trajectory.force_delete is required to force-delete an agent under trajectory capture custody hold",
						map[string]interface{}{
							"agentId":   plan.snapshot.ID,
							"projectId": plan.snapshot.ProjectID,
						})
					return
				}
				if err := s.recordTrajectoryForceDeleteAuditAndGap(ctx, plan.snapshot, query.Get("reason")); err != nil {
					s.restoreClaimedDeletionAfterForceGateFailure(ctx, plan)
					s.agentLifecycleLog.Error("agent force_delete: failed to record audit/gap rows before dispatch",
						"agent_id", plan.snapshot.ID, "project_id", plan.snapshot.ProjectID, "error", err)
					writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
						"Failed to record trajectory force-delete audit", nil)
					return
				}
				plan.forceAuditWritten = true
			}
			s.events.PublishAgentStatus(ctx, plan.snapshot)
			done := s.runAgentDeletion(ctx, plan)
			s.awaitAgentDeletion(w, r, plan, done, deadline, isAdmin)
			return
		}

		// The claim affected no row: re-read and decide.
		fresh, err := s.store.GetAgent(ctx, agent.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		agent = fresh
		if attempt >= 2 && agent.DeletedAt.IsZero() && !deletionActive(agent) {
			// Three claim misses on a row that is neither deleted nor
			// deleting (a racing write each time): let the row decide rather
			// than answering 409 to a DELETE. Join for a claim after the one
			// read here, so an older failed or cleared marker is not taken
			// as this delete's outcome; with no later claim the join answers
			// 202 at the deadline.
			s.joinAgentDeletion(w, r, agent.ID, agent.DeletionClaim+1, deadline, isAdmin)
			return
		}
	}
}

// awaitAgentDeletion waits for this request's engine up to deadline and
// writes the outcome; on a lost claim it joins whichever delete holds the row.
// isAdmin is callerSeesDeletionDetail for the request (see writeDeletionFailure).
func (s *Server) awaitAgentDeletion(w http.ResponseWriter, r *http.Request, plan *agentDeletionPlan, done <-chan deletionOutcome, deadline time.Time, isAdmin bool) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case out := <-done:
		switch out.kind {
		case deletionOutcomeDeleted:
			w.WriteHeader(http.StatusNoContent)
		case deletionOutcomeHeld:
			s.writeDeleteAccepted(w, r.Context(), plan.snapshot.ID, isAdmin)
		case deletionOutcomeFailed:
			writeDeletionFailureWithRefusal(w, plan.snapshot.ID, out.code, out.message, out.retryAfter, out.refusal, isAdmin)
		default: // lost: someone else holds the row now
			s.joinAgentDeletion(w, r, plan.snapshot.ID, plan.claim, deadline, isAdmin)
		}
	case <-timer.C:
		s.writeDeleteAccepted(w, r.Context(), plan.snapshot.ID, isAdmin)
	case <-r.Context().Done():
		// The client went away; the engine keeps running detached.
	}
}

const (
	// scheduledEventReasonTargetDeleted is recorded on a pending scheduled
	// event cancelled because its target agent was deleted.
	scheduledEventReasonTargetDeleted = "target agent deleted"
	// scheduledEventReasonCreatorDeleted is recorded on a pending one-shot
	// scheduled event cancelled because its creating (authority) agent was
	// deleted (ptone/scion#5408).
	scheduledEventReasonCreatorDeleted = "creating agent deleted"
)

// cancelScheduledEventsForAgent cancels all pending scheduled events that
// target the given agent ("target agent deleted") or whose recorded authority
// is that agent ("creating agent deleted", ptone/scion#5408), preventing
// orphaned events from firing after deletion. Target match takes precedence
// over creator match so self-targeted events record "target agent deleted".
//
// It pages through every pending event of the project (following
// NextCursor), so an agent's events on later pages are cancelled too
// (AC11, ptone/scion#7883).
func (s *Server) cancelScheduledEventsForAgent(ctx context.Context, agent *store.Agent) {
	var pending []store.ScheduledEvent
	cursor := ""
	for {
		result, err := s.store.ListScheduledEvents(ctx, store.ScheduledEventFilter{
			ProjectID: agent.ProjectID,
			Status:    store.ScheduledEventPending,
		}, store.ListOptions{Limit: 1000, Cursor: cursor, SkipTotalCount: true})
		if err != nil {
			s.agentLifecycleLog.Warn("Failed to list scheduled events for cleanup",
				"agent_id", agent.ID, "error", err)
			break
		}
		pending = append(pending, result.Items...)
		if result.NextCursor == "" || result.NextCursor == cursor || len(result.Items) == 0 {
			break
		}
		cursor = result.NextCursor
	}

	var cancelled int
	for _, evt := range pending {
		var reason string
		switch {
		case eventTargetsAgent(evt, agent):
			reason = scheduledEventReasonTargetDeleted
		case evt.ScheduleID == "" && s.eventAuthoredByAgent(evt, agent.ID):
			reason = scheduledEventReasonCreatorDeleted
		default:
			continue
		}
		// The cancel only changes an event that is still pending. An event
		// that fired or was claimed after the list above keeps its status.
		if err := s.store.CancelScheduledEventWithReason(ctx, evt.ID, reason); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				// No longer pending: it fired or was claimed between
				// the list and this cancel. That is a normal outcome,
				// so keep its status and leave its timer alone. If this
				// replica is firing it, the timer stays registered until
				// fireEvent returns, and StopEventTimer would cancel the
				// context of the running handler and of its final
				// status write. If another replica claimed it, this
				// replica's timer loses the claim and skips by itself.
				s.agentLifecycleLog.Debug("Scheduled event no longer pending; not cancelled",
					"event_id", evt.ID, "agent_id", agent.ID)
				continue
			}
			s.agentLifecycleLog.Warn("Failed to cancel scheduled event",
				"event_id", evt.ID, "agent_id", agent.ID, "error", err)
			continue
		}
		// The stored event is already cancelled above, so only the
		// in-memory timer is left to stop. CancelEvent would try to cancel
		// the stored event again and fail with ErrNotFound.
		if s.scheduler != nil {
			s.scheduler.StopEventTimer(evt.ID)
		}
		cancelled++
	}

	if cancelled > 0 {
		s.agentLifecycleLog.Info("Cancelled scheduled events for deleted agent",
			"agent_id", agent.ID, "agent_name", agent.Name, "cancelled", cancelled)
	}
}

// eventTargetsAgent reports whether a scheduled event's payload targets
// agent, by ID or Slug only. Name is a mutable display field, not an
// identifier, so it must not be used to select an agent's scheduled events.
func eventTargetsAgent(evt store.ScheduledEvent, agent *store.Agent) bool {
	if evt.EventType == scheduledEventTypeExec {
		// Exec events match strictly by resolved agentId, never by agentName/slug
		// (ptone/scion#7884, design D4).
		targetID := execPayloadTarget(evt.Payload)
		return targetID != "" && targetID == agent.ID
	}
	var payload struct {
		AgentID   string `json:"agentId"`
		AgentName string `json:"agentName"`
	}
	if err := json.Unmarshal([]byte(evt.Payload), &payload); err != nil {
		return false
	}
	if payload.AgentID != "" && payload.AgentID == agent.ID {
		return true
	}
	if payload.AgentName != "" && payload.AgentName == agent.Slug {
		return true
	}
	return false
}

// eventAuthoredByAgent reports whether a scheduled event's recorded authority
// (InitiatorAttribution, never CreatedBy) is the given agent.
func (s *Server) eventAuthoredByAgent(evt store.ScheduledEvent, agentID string) bool {
	if agentID == "" {
		return false
	}
	initiator := s.scheduledInitiator(evt.InitiatorAttribution)
	return !initiator.LegacyUnknown &&
		initiator.PrincipalKind == store.DelegationPrincipalAgent &&
		initiator.PrincipalID == agentID
}

// eventAuthorityAgentGone reports whether a one-shot scheduled event's recorded
// authority is an agent whose row is gone or soft-deleted. Any other authority
// (a live agent, a user, legacy attribution) returns false, nil.
func (s *Server) eventAuthorityAgentGone(ctx context.Context, evt store.ScheduledEvent) (bool, error) {
	initiator := s.scheduledInitiator(evt.InitiatorAttribution)
	if initiator.LegacyUnknown || initiator.PrincipalKind != store.DelegationPrincipalAgent || initiator.PrincipalID == "" {
		return false, nil
	}
	agent, err := s.store.GetAgent(ctx, initiator.PrincipalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	return agent == nil || !agent.DeletedAt.IsZero(), nil
}

func (s *Server) handleAgentAction(w http.ResponseWriter, r *http.Request, id, action string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx, span := tracer.Start(r.Context(), "hub.agent.action")
	defer span.End()
	// Note: HTTP error status is recorded by the otelhttp parent span.
	span.SetAttributes(
		attribute.String("scion.agent.id", id),
		attribute.String("scion.agent.action", action),
	)
	r = r.WithContext(ctx)

	// For actions other than status/token refresh and outbound-message
	// (self-access), we require user or agent authentication
	// with appropriate scopes. Self-access endpoints enforce their own auth checks.
	selfAccess := action == api.AgentActionStatus ||
		action == api.AgentActionMetrics ||
		action == api.AgentActionTokenRefresh ||
		action == api.AgentActionRefreshToken ||
		action == api.AgentActionJiraToken ||
		action == api.AgentActionOutboundMessage ||
		action == api.AgentActionProactiveEligibility

	// --- set_message_mode action: own permission model (D7) ---
	// Mode changes are human-only and use agent.set_message_mode permission,
	// not lifecycle authorization. Must be routed before the generic authz block.
	if action == api.AgentActionSetMessageMode {
		s.handleSetMessageMode(w, r, id)
		return
	}

	// --- reincarnate action: own permission model (design §3.8, decision D2) ---
	// A self-reincarnation is allowed for any role with no scope check, which
	// the generic lifecycle-authz block below does not support. Must be
	// routed before it, like set_message_mode above.
	if action == api.AgentActionReincarnate {
		s.handleReincarnateAgent(w, r, id)
		return
	}

	// --- Message action: routed through authorizeAgentMessage (D1) ---
	// Messaging is a first-class axis, split from lifecycle/attach. The choke
	// point handles user senders, agent senders, mode checks, and piercing.
	if action == api.AgentActionMessage {
		identity := GetIdentityFromContext(r.Context())
		if identity == nil {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "This action requires user or agent authentication", nil)
			return
		}

		// Self-message is handled inside authorizeAgentMessage as a
		// self-access exemption, separate from system-plane (D8).
		isSystemPlane := false

		targetAgent, err := s.store.GetAgent(r.Context(), id)
		// A caller who cannot read the target agent's project gets exactly
		// the unknown-agent answer for a soft-deleted target; a reader keeps
		// the answer it gets today. canReadProject fails closed: a lookup
		// fault counts as no read.
		if err == nil && (targetAgent == nil ||
			(!targetAgent.DeletedAt.IsZero() && !s.canReadProject(r.Context(), identity, targetAgent.ProjectID))) {
			err = store.ErrNotFound
		}
		if err != nil {
			// A visitor gets the one refusal for an unknown agent too
			// (admitVisitorSubRoute already refused it before here).
			if isVisitorIdentity(identity) && errors.Is(err, store.ErrNotFound) {
				writeVisitorRefusal(w)
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		if !admitDelegatedAgentHandler(w, r, opAgentActionMessage, targetAgent) {
			return
		}

		// Raw keystroke delivery through /message has been removed. A body
		// carrying the retired raw field (top level or structured_message)
		// is rejected with raw_input_removed before authorizeAgentMessage
		// or any decode, persistence or dispatch runs; every other body
		// falls through with its bytes restored.
		if s.rejectRetiredRawMessageBody(w, r, rawIngressAgentMessage,
			agentKeysAuditTarget{AgentID: targetAgent.ID, ProjectID: targetAgent.ProjectID},
			rawInputRemovedReplacement, rawTombstonePreAuthMaxBodyBytes, "structured_message") {
			return
		}

		allowed, reason, decision := s.authorizeAgentMessage(r.Context(), identity, targetAgent, isSystemPlane)
		messaging.RecordStep(r.Context(), "message_authorized")
		if !allowed && isVisitorIdentity(identity) {
			// A visitor's refusal names no reason or message mode.
			writeVisitorRefusal(w)
			return
		}
		if !allowed {
			// Use typed denial code from the decision (agent path) or
			// fall back to reason-based mapping (user path).
			denialCode := mapReasonToCode(reason)
			if decision != nil && decision.Code != "" {
				denialCode = string(decision.Code)
			}
			slog.Warn("message authorization denied",
				"sender_type", identity.Type(),
				"sender_id", identity.ID(),
				"target_agent", id,
				"reason", reason,
				"denial_code", denialCode,
			)
			writeError(w, http.StatusForbidden, ErrCodeMessageDenied,
				"Message delivery denied", map[string]interface{}{
					"reason":        denialCode,
					"senderMode":    s.getSenderMode(r.Context(), identity),
					"recipientMode": targetAgent.MessageMode,
				})
			return
		}
		// Authorization passed — fall through to action dispatch below.
		goto actionDispatch
	}

	// --- Interrupt action: authorizeAgentMessage parity, excluding visitors and delegated agents ---
	if action == api.AgentActionInterrupt {
		identity := GetIdentityFromContext(r.Context())
		if identity == nil {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "This action requires user or agent authentication", nil)
			return
		}
		if isVisitorIdentity(identity) {
			writeVisitorRefusal(w)
			return
		}
		if isDelegatedAgentIdentity(identity) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Delegated agent credentials cannot interrupt agents", nil)
			return
		}
		targetAgent, err := s.store.GetAgent(r.Context(), id)
		if err == nil && (targetAgent == nil ||
			(!targetAgent.DeletedAt.IsZero() && !s.canReadProject(r.Context(), identity, targetAgent.ProjectID))) {
			err = store.ErrNotFound
		}
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		allowed, reason, decision := s.authorizeAgentMessage(r.Context(), identity, targetAgent, false)
		if !allowed {
			denialCode := mapReasonToCode(reason)
			if decision != nil && decision.Code != "" {
				denialCode = string(decision.Code)
			}
			slog.Warn("interrupt authorization denied",
				"sender_type", identity.Type(),
				"sender_id", identity.ID(),
				"target_agent", id,
				"reason", reason,
				"denial_code", denialCode,
			)
			writeError(w, http.StatusForbidden, ErrCodeMessageDenied,
				"Message delivery denied", map[string]interface{}{
					"reason":        denialCode,
					"senderMode":    s.getSenderMode(r.Context(), identity),
					"recipientMode": targetAgent.MessageMode,
				})
			return
		}
		senderClass := chatSenderHuman
		if _, ok := identity.(AgentIdentity); ok {
			senderClass = chatSenderAgent
		}
		if !s.allowChatSend(w, identity.ID(), senderClass) {
			return
		}
		agentinterrupt.Handle(w, r, targetAgent, agentInterruptDeps(s))
		return
	}

	// --- Keys action: ExecuteAgentKeys (task 2.2, contract §3) ---
	// This is the sole authoritative operation for the keys action on this
	// route: bounded strict body decode, one minted operation ID, target
	// resolution (this route's own lookup, same as every other top-level
	// action), authorizeAgentKeys, admission and one typed dispatch. It
	// writes its own response for every outcome and never falls through to
	// actionDispatch -- unlike every other action below, keys does not
	// share the generic switch's dispatch handlers or its differently-shaped
	// !selfAccess 403 (see execute_agent_keys.go for the full flow).
	//
	// No separate nil-identity guard: authorizeAgentKeys already fails
	// closed (keys_denied) on a nil identity, and the shared auth
	// middleware answers an unauthenticated request with 401 before this
	// handler ever runs — an extra guard here would be dead code.
	if action == api.AgentActionKeys {
		s.handleAgentActionKeysTopLevel(w, r, id)
		return
	}

	if !selfAccess {
		userIdent := GetUserIdentityFromContext(r.Context())
		agentIdent := GetAgentIdentityFromContext(r.Context())
		if userIdent == nil && agentIdent == nil {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "This action requires user or agent authentication", nil)
			return
		}
		// Every caller needs the action's exact permission on the target
		// through the shared agent-target rule.
		targetAgent, err := s.store.GetAgent(r.Context(), id)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		identity := GetIdentityFromContext(r.Context())
		authzAction := agentActionPermission(action)
		if denial := s.authorizeAgentTargetAction(r.Context(), identity, targetAgent, authzAction); denial != nil {
			writeAgentTargetDenial(w, r, identity, targetAgent, authzAction, denial)
			return
		}
	}

actionDispatch:

	switch action {
	case api.AgentActionStatus:
		s.updateAgentStatus(w, r, id)
	case api.AgentActionStart, api.AgentActionStop, api.AgentActionSuspend, api.AgentActionRestart:
		s.handleAgentLifecycle(w, r, id, action)
	case api.AgentActionSnapshotTag:
		s.handleAgentSnapshotTag(w, r, id)
	case api.AgentActionRevert:
		s.handleAgentRevert(w, r, id)
	case api.AgentActionMessage:
		s.handleAgentMessage(w, r, id)
	case api.AgentActionExec:
		s.handleAgentExec(w, r, id)
	case api.AgentActionResetAuth:
		s.handleAgentResetAuth(w, r, id)
	case api.AgentActionRestore:
		s.restoreAgent(w, r, id)
	case api.AgentActionTokenRefresh:
		s.handleAgentTokenRefresh(w, r, id)
	case api.AgentActionRefreshToken:
		s.handleAgentGitHubTokenRefresh(w, r, id)
	case api.AgentActionJiraToken:
		s.handleAgentJiraTokenRefresh(w, r, id)
	case api.AgentActionOutboundMessage:
		s.handleAgentOutboundMessage(w, r, id)
	case api.AgentActionProactiveEligibility:
		s.handleAgentProactiveEligibility(w, r, id)
	case api.AgentActionMetrics:
		s.handleAgentMetrics(w, r, id)
	case api.AgentActionMessages:
		// Defence-in-depth: this action is normally intercepted earlier in
		// handleAgentRoute (before the POST-only gate) so that GET requests
		// are served. This case handles the unlikely path where the request
		// reaches handleAgentAction directly.
		s.handleAgentMessages(w, r, id)
	case api.AgentActionEnv:
		agent, err := s.store.GetAgent(r.Context(), id)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		s.submitAgentEnv(w, r, agent.ProjectID, id)
	default:
		NotFound(w, "Action")
	}
}

func (s *Server) handleAgentExec(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	var req struct {
		Command []string `json:"command"`
		Timeout int      `json:"timeout,omitempty"`
	}
	if !readBoundedAgentJSON(w, r, maxSettingsBodySize, &req) {
		return
	}
	if len(req.Command) == 0 {
		ValidationError(w, "command is required", nil)
		return
	}
	if req.Timeout < 0 {
		ValidationError(w, "timeout must be non-negative", nil)
		return
	}

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Managed agents: return formatted interaction state instead of exec.
	if isManagedAgentRuntime(agent.Runtime) {
		output, err := formatManagedAgentLook(ctx, agent)
		if err != nil {
			RuntimeError(w, "Failed to get managed agent state: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Output   string `json:"output"`
			ExitCode int    `json:"exitCode"`
		}{
			Output:   output,
			ExitCode: 0,
		})
		return
	}

	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		ServiceNotReady(w, "Exec dispatch is not available yet — the server may still be starting up")
		return
	}

	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		ServiceNotReady(w, "Agent has no runtime broker assigned — the server may still be starting up")
		return
	}

	// Read before the dispatch: the reconcile below only counts the agent
	// as unseen if nothing reported it from here on. last_seen may be
	// stamped by another hub replica, so this assumes replica clocks agree
	// to well within an exec's duration (NTP). No margin is subtracted: skew
	// can only matter for a status report racing a real disappearance
	// (start, restart and stop are caught by the run ID, state_version and
	// start-claim guards), and the next heartbeat corrects that case.
	dispatchedAt := time.Now()
	output, exitCode, err := dispatcher.DispatchAgentExec(ctx, agent, req.Command, req.Timeout)
	if err != nil {
		// The dispatcher's placement backstop refused before anything was
		// sent: its own 409 and code.
		if writeRuntimeTargetRefusal(w, err) {
			return
		}
		if isBrokerAgentNotFound(err) {
			// The broker answered that the agent has no running container
			// (e.g. its pod is gone): a state conflict, not a broker
			// failure (ptone/scion#3443). Record it on the agent too
			// (ptone/scion#3470). This runs before the 409 on purpose: the
			// response is buffered until the handler returns anyway, and a
			// caller that re-reads the agent after the 409 sees the
			// reconciled phase. The write is one list query plus one
			// conditional update, bounded by execReconcileTimeout.
			s.reconcileExecAgentNotFound(ctx, agent, dispatchedAt)
			writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
				"Agent has no running container on its runtime broker; start or restart the agent and retry", nil)
			return
		}
		if writeBrokerRuntimeUnavailable(w, err, agent.Runtime) {
			return
		}
		if writeBrokerOutcomeUnknown(w, err) {
			return
		}
		if writeBrokerRoutedUnavailable(w, err) {
			return
		}
		RuntimeError(w, "Failed to execute command on runtime broker: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, struct {
		Output   string `json:"output"`
		ExitCode int    `json:"exitCode"`
	}{
		Output:   output,
		ExitCode: exitCode,
	})
}

// handleAgentTokenRefresh handles POST /api/v1/agents/{id}/token/refresh.
// An agent can refresh its own token before it expires to get a new token
// with a fresh expiry. This is a self-access operation: the agent must present
// a valid token whose subject matches the target agent ID.
func (s *Server) handleAgentTokenRefresh(w http.ResponseWriter, r *http.Request, id string) {
	agentIdent := GetAgentIdentityFromContext(r.Context())
	if agentIdent == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
			"agent authentication required for token refresh", nil)
		return
	}

	// Enforce self-access: agents can only refresh their own token
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"agents can only refresh their own token", nil)
		return
	}

	// Require the token refresh scope
	if !agentIdent.HasScope(ScopeAgentTokenRefresh) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"missing required scope: agent:token:refresh", nil)
		return
	}

	if s.agentTokenService == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"agent token service not available", nil)
		return
	}

	// Agent-token authentication requires a non-empty JTI and an active
	// recorded credential, including on refresh. Always re-evaluate the
	// presented token's credential status against the store.
	oldCredentialID := GetAgentCredentialIDFromContext(r.Context())
	cred, credErr := evaluateAgentCredentialStatus(r.Context(), s.store, agentIdent.TokenID(), agentIdent.ID())
	switch {
	case errors.Is(credErr, errAgentCredentialRevoked):
		refuseAgentToken(r.Context(), w, s.authConfig.Logger, agentTokenCauseRefreshRevoked, "agent_id", id)
		return
	case errors.Is(credErr, errAgentCredentialNotFound):
		refuseAgentToken(r.Context(), w, s.authConfig.Logger, agentTokenCauseRefreshUnrecorded, "agent_id", id)
		return
	case errors.Is(credErr, errAgentCredentialEmptyJTI):
		refuseAgentToken(r.Context(), w, s.authConfig.Logger, agentTokenCauseRefreshMissingJTI, "agent_id", id)
		return
	case errors.Is(credErr, errAgentCredentialSubjectMismatch):
		refuseAgentToken(r.Context(), w, s.authConfig.Logger, agentTokenCauseRefreshSubjectMismatch, "agent_id", id)
		return
	case credErr != nil:
		slog.Error("Token refresh: credential status lookup failed",
			"agent_id", id, "error", credErr)
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"unable to verify credential status", nil)
		return
	default:
		if oldCredentialID == "" {
			oldCredentialID = cred.ID
		}
	}

	// Look up the agent record to re-derive scopes from the stored role.
	// This is critical for backward compatibility: legacy agents created
	// before the role system have tokens with old scope sets (missing
	// ScopeProjectRead, etc.). Copying old scopes verbatim on refresh
	// would perpetuate the gap. AuthorizeAgentToken re-derives the
	// scopes from the stored role and bounds them by the agent's chain
	// ceiling, with the stored ancestry.
	agent, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		slog.Warn("Token refresh: failed to look up agent for role-based scope derivation",
			"agent_id", id, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to look up agent record", nil)
		return
	}

	// A deleted or suspended agent gets no new token. A nil agent (a lookup
	// with no row and no error) is left to AuthorizeAgentToken, which refuses it.
	if agent != nil && !agent.DeletedAt.IsZero() {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"agent has been deleted", nil)
		return
	}
	if agent != nil && agent.Phase == string(state.PhaseSuspended) {
		logAgentTokenRefusal(r.Context(), s.authConfig.Logger, agentTokenCauseRefreshSuspended,
			"agent_id", id,
			"project_id", agent.ProjectID,
			"phase", agent.Phase,
			"suspend_reason", agent.SuspendReason,
		)
		recordAgentTokenIssueDenied(r.Context(), s.store, agent, &agentTokenIssueError{
			Site:      mintSiteRefresh,
			Suspended: true,
			Err:       errAgentTokenRefreshSuspended,
		})
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"agent is suspended", nil)
		return
	}

	// The refreshed token keeps the run binding of the presented one: a
	// token issued without a run stays without one.
	grant, err := authorizeAgentTokenAt(r.Context(), s, s.store, agent, mintSiteRefresh)
	var newToken string
	if err == nil {
		newToken, err = signAndRecordAgentToken(r.Context(), s, s.store, *grant, presentedAgentTokenRunID(r.Context()))
	}
	if err != nil {
		if writeAgentTokenIssueError(w, err) {
			return
		}
		slog.Error("Token refresh: token not issued", "agent_id", id, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, agentTokenRecordFailedMessage, nil)
		return
	}

	// Revoke the old credential now that a new token has been issued (best-effort)
	if oldCredentialID != "" {
		revokeAgentCredentialBestEffort(r.Context(), s.store, id, oldCredentialID, "refreshed")
	}

	// Parse the new token to extract the expiry for the response.
	newClaims, err := s.agentTokenService.ValidateAgentToken(newToken)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to validate refreshed token", nil)
		return
	}
	expiresAt := newClaims.Expiry.Time()

	// Build the generalized tokens[] array.
	// App tokens are always present; transport tokens are added when
	// the hub has a transport minter configured.
	tokens := []RefreshTokenEntry{
		{
			Layer:     "app",
			Type:      "scion_access",
			Value:     newToken,
			ExpiresIn: int(time.Until(expiresAt).Seconds()),
		},
	}

	// Mint a transport token if transport auth is configured. A mint
	// failure does not fail the refresh (the app token is still valid), but
	// it is reported to the agent in transportError so it can be surfaced
	// there (sciontool doctor, agent logs) rather than only in hub logs.
	// The underlying error stays in hub logs; the agent gets a fixed,
	// non-sensitive description.
	transportError := ""
	if s.transportMinter != nil && s.transportAudience != "" {
		tToken, tExpiry, tErr := s.transportMinter.MintIDToken(r.Context(), s.transportAudience)
		if tErr != nil {
			slog.Warn("Failed to mint transport token during refresh",
				"agent_id", id, "error", tErr)
			transportError = TransportMintFailedMessage
		} else if tToken == "" {
			slog.Warn("Transport token minter returned an empty token during refresh",
				"agent_id", id)
			transportError = TransportMintFailedMessage
		} else {
			tokens = append(tokens, RefreshTokenEntry{
				Layer:     "transport",
				Type:      "google_oidc",
				Value:     tToken,
				ExpiresIn: int(time.Until(tExpiry).Seconds()),
				Audience:  s.transportAudience,
			})
		}
	}

	// Response includes both the legacy single-token fields (backward compat)
	// and the generalized tokens[] array. Old clients ignore tokens[];
	// new clients prefer tokens[].
	resp := map[string]interface{}{
		"token":      newToken,
		"expires_at": expiresAt.UTC().Format(time.RFC3339),
		"tokens":     tokens,
	}
	if transportError != "" {
		resp["transportError"] = transportError
	}
	// Conduit grant verification keys (hub.conduit on): the agent's target
	// refreshes its key set here as well as from each Welcome. Omitted when
	// the experiment is off or the keys are unavailable.
	if keys := s.conduitRefreshGrantKeys(r.Context()); len(keys) > 0 {
		resp["conduit_grant_keys"] = keys
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAgentResetAuth handles POST /api/v1/agents/{id}/reset-auth.
// It generates a fresh token and pushes it into the running agent container
// via the runtime broker, restarting the agent's token refresh loop without
// a full container restart.
//
// With {"reissue_scopes": true} it re-issues the agent's role scopes from its
// delegator's current authority instead (handleAgentScopeReissue): super-admin
// only, optionally as a dry run.
func (s *Server) handleAgentResetAuth(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	reissue, err := decodeScopeReissueRequest(r)
	if err != nil {
		ValidationError(w, "invalid reset-auth request body", nil)
		return
	}
	if reissue.ReissueScopes {
		s.handleAgentScopeReissue(w, r, id, reissue)
		return
	}
	if reissue.DryRun {
		ValidationError(w, "dry_run applies only with reissue_scopes", nil)
		return
	}

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	disp := s.GetDispatcher()
	if disp == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"agent dispatcher not configured", nil)
		return
	}

	if err := disp.DispatchAgentResetAuth(ctx, agent); err != nil {
		slog.Error("Failed to reset agent auth", "agent_id", id, "error", err)
		// The dispatcher's placement backstop refused before anything was
		// sent: its own 409 and code.
		if writeRuntimeTargetRefusal(w, err) {
			return
		}
		if writeAgentTokenRecordError(w, err) {
			return
		}
		if writeBrokerRuntimeUnavailable(w, err, agent.Runtime) {
			return
		}
		// The credential was written but the running agent did not confirm
		// the reload: the caller sees a failure with its own code.
		if writeBrokerReloadUnconfirmed(w, err) {
			return
		}
		if writeAgentTokenIssueError(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"auth reset failed: "+err.Error(), nil)
		return
	}

	slog.Info("Agent auth reset dispatched", "agent_id", id)
	writeJSON(w, http.StatusOK, map[string]string{
		"message": "Auth reset dispatched successfully",
	})
}

// skillResolutionErrorCode is the broker's code for a required-skill
// resolution failure.
const skillResolutionErrorCode = api.BrokerErrCodeSkillResolution

// workspaceStorageUnconfiguredErrorCode is the broker's code for a create
// with no bucket to download the workspace upload from.
const workspaceStorageUnconfiguredErrorCode = api.BrokerErrCodeWorkspaceStorageUnconfigured

// harnessConfigUnusableErrorCode is the runtime broker's error code for a
// harness-config whose provisioner cannot run (ptone/scion#3132).
const harnessConfigUnusableErrorCode = api.BrokerErrCodeHarnessConfigUnusable

// storageMigrationRequiredErrorCode is the runtime broker's error code for
// an agent start refused because its storage would be placed differently
// than configured before server.project_storage (ptone/scion#6371).
const storageMigrationRequiredErrorCode = api.BrokerErrCodeStorageMigrationRequired

// projectStorageUnavailableErrorCode is the runtime broker's error code for
// an agent create, start or restart refused because the broker does not see
// the project storage share (ptone/scion#5823).
const projectStorageUnavailableErrorCode = api.BrokerErrCodeProjectStorageUnavailable

// dispatchCreateErrorResponse classifies a failed create/provision dispatch to
// the runtime broker and writes the matching HTTP response.
//
// Every dispatch failure used to fold into RuntimeError's 502, regardless of
// what the broker actually reported. The broker now returns 404 naming the
// resource when a configured harness-config or template name does not
// resolve anywhere it looked (pkg/runtimebroker/handlers.go), and that
// status code survives the HTTP hop as a *brokerStatusError — so it is
// checked here before falling back to the generic "runtime broker failed"
// 502 every other failure still gets (ptone/scion#1316 fault 3).
//
// A required-skill resolution failure is relayed verbatim: the broker's
// status, message, details and Retry-After, with no hub prefix (#2546 R2).
//
// A broker 409 conflict, such as an agent name still held by a stopped
// container, is relayed as a 409 by relayBrokerRefusal (ptone/scion#3501).
//
// Any other failure gets the generic 502. When the broker answered
// runtime_error with a well-formed details.cause code, details.cause
// carries that code and nothing else (brokerRuntimeCauseDetails).
//
// A delete that claimed agentID while the create was in flight refuses the
// dispatch's run-ID write (store.ErrDeleteInProgress); that answers 409
// delete_in_progress, as start does (ptone/scion#2550).
func dispatchCreateErrorResponse(w http.ResponseWriter, err error, agentID string) {
	dispatchCreateErrorResponseWithDefaultTier(w, err, agentID, nil, "")
}

func dispatchCreateErrorResponseWithDefaultTier(w http.ResponseWriter, err error, agentID string, tier *defaultTier, mode string) {
	dispatchCreateErrorResponseForBroker(w, err, agentID, tier, mode, nil)
}

func dispatchCreateErrorResponseForBroker(w http.ResponseWriter, err error, agentID string, tier *defaultTier, mode string, broker *store.RuntimeBroker) {
	if writeAgentTokenRecordError(w, err) {
		return
	}
	if ref := deleteClaimedDuringDispatch(err, agentID); ref != nil {
		ref.write(w)
		return
	}
	if writeAgentTokenIssueError(w, err) {
		return
	}
	if writeSecretResolutionError(w, err) {
		return
	}
	if writeBrokerRecordReadError(w, err) {
		return
	}
	// A bound application the broker cannot realize, or one whose apply is
	// incomplete, is a typed refusal (412 / 409), not a broker failure.
	if writeAppDispatchError(w, err) {
		return
	}
	// The project's clone URL is one provisioning refuses: 422 with the
	// refusal's fixed text, as at project create.
	if writeSharedCloneSourceRefused(w, err) {
		return
	}

	switch {
	case relayDispatchRefusal(w, err):
		// Response already written.
	case relayWorkspaceStorageUnconfigured(w, err):
		// Response already written.
	case relayBrokerRefusalWithDefaultTier(w, err, tier, mode):
		// Response already written.
	case relayIdentityMappingErrorWithDefaultTier(w, err, tier, mode):
		// Response already written.
	case writeCreateBrokerRuntimeUnavailable(w, err, "", broker):
		// Response already written.
	case isBrokerStatus(err, http.StatusNotFound):
		message := err.Error()
		var se *brokerStatusError
		if errors.As(err, &se) {
			message = se.brokerErrorMessage()
		}
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "Failed to dispatch to runtime broker: "+message, nil)
	default:
		// A broker runtime_error may carry a fixed details.cause code (for
		// example runtime_forbidden, ptone/scion#4555), a template_error a
		// missing file's base name, a local_worktree_refused a bounded
		// reason; relay only those (brokerFailureDetails).
		writeError(w, http.StatusBadGateway, ErrCodeRuntimeError, "Failed to dispatch to runtime broker: "+err.Error(), brokerFailureDetails(err))
	}
}

// writeCreateBrokerRuntimeUnavailable relays a broker's runtime_unavailable or
// broker_draining 503 on create, provision, or finalize via
// writeBrokerRuntimeUnavailable, appending valid profile names from
// broker.Profiles when a profile_unresolved refusal is returned and the Hub
// has a profile list for the target broker (ptone/scion#3817).
func writeCreateBrokerRuntimeUnavailable(w http.ResponseWriter, err error, runtime string, broker *store.RuntimeBroker) bool {
	if isBrokerRuntimeUnavailable(err) {
		if detail, ok := brokerProfileUnresolved(err); ok {
			msg := brokerCreateProfileUnresolvedMessage(detail)
			if names := knownBrokerProfileNames(broker); len(names) > 0 {
				msg += " (available profiles: " + strings.Join(names, ", ") + ")"
			}
			writeError(w, http.StatusServiceUnavailable, brokerCodeRuntimeUnavailable, msg, nil)
			return true
		}
	}
	return writeBrokerRuntimeUnavailable(w, err, runtime)
}

func (s *Server) writeFinalizeBrokerRuntimeUnavailable(ctx context.Context, w http.ResponseWriter, agent *store.Agent, err error) bool {
	if !isBrokerRuntimeUnavailable(err) && !isBrokerDraining(err) {
		return false
	}
	var broker *store.RuntimeBroker
	var rt string
	if agent != nil {
		rt = agent.Runtime
		if agent.RuntimeBrokerID != "" {
			if b, bErr := s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID); bErr == nil {
				broker = b
			}
		}
	}
	return writeCreateBrokerRuntimeUnavailable(w, err, rt, broker)
}

func knownBrokerProfileNames(broker *store.RuntimeBroker) []string {
	_ = broker
	return nil
}

func isPrintableProfileName(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x21 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// skillResolutionDispatchError returns the broker's typed required-skill
// resolution failure (error code skill_resolution_failed) carried by err.
func skillResolutionDispatchError(err error) (*brokerStatusError, bool) {
	var se *brokerStatusError
	if errors.As(err, &se) && se.brokerErrorCode() == skillResolutionErrorCode {
		return se, true
	}
	return nil, false
}

// isSkillResolutionDispatchError reports whether err is the broker's typed
// required-skill resolution failure (error code skill_resolution_failed).
func isSkillResolutionDispatchError(err error) bool {
	_, ok := skillResolutionDispatchError(err)
	return ok
}

// relaySkillResolutionError writes the broker's required-skill resolution
// failure verbatim -- its status, code, message, details and Retry-After,
// with no hub prefix -- and reports whether it did. For any other error it
// writes nothing and returns false, so the caller keeps its own handling.
//
// The broker reports a skill the caller cannot read as not_found (404), the
// same as a skill that does not exist, so relaying the status unchanged
// keeps the two indistinguishable.
//
// Only the skill and cause details reach the client. The broker also sends
// its start markers (startAttempted, runId, currentRunId); the dispatcher
// reads those to settle the agent's run ID before this point, and they are
// not part of the error the client sees.
func relaySkillResolutionError(w http.ResponseWriter, err error) bool {
	se, ok := skillResolutionDispatchError(err)
	if !ok {
		return false
	}
	if se.RetryAfter != "" {
		w.Header().Set("Retry-After", se.RetryAfter)
	}
	writeError(w, se.StatusCode, skillResolutionErrorCode, se.brokerErrorMessage(), skillResolutionClientDetails(se.brokerErrorDetails()))
	return true
}

// relayWorkspaceStorageUnconfigured writes the broker's refusal to create an
// agent whose workspace upload it has no bucket for, keeping the broker's
// status (422), code and message instead of the generic 502, and reports
// whether it did (ptone/scion#3422).
func relayWorkspaceStorageUnconfigured(w http.ResponseWriter, err error) bool {
	var se *brokerStatusError
	if !errors.As(err, &se) || se.brokerErrorCode() != workspaceStorageUnconfiguredErrorCode {
		return false
	}
	writeError(w, se.StatusCode, workspaceStorageUnconfiguredErrorCode, "Failed to dispatch to runtime broker: "+se.brokerErrorMessage(), nil)
	return true
}

// relayBrokerRefusal writes a broker refusal of a dispatch -- 422
// harness_config_unusable, 422 storage_migration_required, 422
// git_config_refused, 422 image_digest_required, 422
// shared_dir_storage_unconfigured, 403 forbidden,
// 400 validation_error, 404 not_found, 409 conflict or 503
// project_storage_unavailable -- with the broker's status, code and message
// instead of the generic 502, and reports whether it did. For any other error
// it writes nothing and returns false.
//
// The 422 harness_config_unusable and 403 forbidden answers are the broker's
// refusal of the harness-config a dispatch would run: its provisioner cannot
// run it, or the broker's harness-config policy does not allow it
// (ptone/scion#3132). The broker's start markers in error.details are not
// relayed, as for a skill resolution failure.
//
// The 400 validation_error is relayed the same way: the broker
// answers it for a request it refuses as invalid (its ValidationError
// helper and the start-context checks), usually a request the caller must
// fix, so it is not a "runtime broker failed" 502 (ptone/scion#2666).
//
// The 409 conflict is the broker's answer when the agent name is still held
// by a stopped container: the broker maps every runtime's name-in-use error
// to agent.ErrContainerNameInUse and answers 409 conflict with that fixed
// text. Its other 409 conflicts (a run holding the name, a create already in
// progress, a refused re-provision) are conflicts for the caller to resolve
// as well, so the status and code are keyed on, never the message text
// (ptone/scion#3501).
func relayBrokerRefusal(w http.ResponseWriter, err error) bool {
	return relayBrokerRefusalWithDefaultTier(w, err, nil, "")
}

func relayBrokerRefusalWithDefaultTier(w http.ResponseWriter, err error, tier *defaultTier, mode string) bool {
	var se *brokerStatusError
	if !errors.As(err, &se) {
		return false
	}
	code := se.brokerErrorCode()
	switch {
	case se.StatusCode == http.StatusUnprocessableEntity && (code == api.LaunchCodeContainerConfig || code == api.LaunchCodeVolumeMountFailed):
		reason, _ := se.brokerErrorDetails()[api.BrokerErrDetailReason].(string)
		hint := api.ImageVolumeFailureHint(code, reason)
		if hint == "" {
			return false
		}
		writeError(w, se.StatusCode, code, hint, map[string]any{api.BrokerErrDetailReason: reason})
		return true
	case se.StatusCode == http.StatusPreconditionFailed && code == ErrCodeExperimentDisabled &&
		se.brokerErrorDetails()["experiment"] == experiments.K8sOCIImageVolumes:
		writeError(w, se.StatusCode, code, "image volumes require the "+experiments.K8sOCIImageVolumes+" experiment on the Hub",
			map[string]interface{}{"experiment": experiments.K8sOCIImageVolumes})
		return true
	case se.StatusCode == http.StatusBadRequest && code == api.LaunchCodeUnsupportedVolumeType:
		writeError(w, se.StatusCode, code, "an agent volume uses a type not supported by this runtime", nil)
		return true
	case se.StatusCode == http.StatusBadRequest && code == ErrCodeValidationError:
	case se.StatusCode == http.StatusBadRequest && code == hostedguard.ErrorCode:
		// A hosted broker refused member-written config. The broker's
		// text names the field and entry only, never a host path or value.
	case se.StatusCode == http.StatusBadRequest && code == api.LaunchCodeAgentPolicyRefused:
		// A broker policy refused the start (operator agent_policy or
		// host-networking metadata policy). The broker's text is fixed or
		// bounded public text, never a host path or raw runtime error.
	case se.StatusCode == http.StatusBadRequest && code == api.LaunchCodeWorkspaceNotPermitted:
		// Hosted broker refused an absolute workspace path. Answer with the
		// hub's own fixed, path-free text keyed strictly on the allowlisted
		// details.reason enum so a broker can never leak host paths or
		// permitted-root paths through this code.
		reason := brokerWorkspaceNotPermittedReason(se)
		writeError(w, se.StatusCode, code, api.WorkspaceNotPermittedMessage(reason), workspaceNotPermittedClientDetails(reason))
		return true
	case se.StatusCode == http.StatusPreconditionFailed && code == api.BrokerErrCodeUnsupportedCapability:
	case se.StatusCode == http.StatusPreconditionFailed &&
		(code == api.LaunchCodePrivateStatePermissions || code == api.LaunchCodeRetiredProjectLayout):
		// Broker on-disk layout refusal (ptone/scion#11151, ptone/scion#11152).
		// Relay only known path-free messages and the allowlisted
		// details.experiment key so host paths or internal broker markers never
		// leak to clients.
		writeError(w, se.StatusCode, code, brokerLayoutRefusalMessage(code, se.brokerErrorMessage()), brokerLayoutClientDetails(se.brokerErrorDetails()))
		return true
	case se.StatusCode == http.StatusUnprocessableEntity && code == harnessConfigUnusableErrorCode:
	case se.StatusCode == http.StatusUnprocessableEntity && code == storageMigrationRequiredErrorCode:
	case se.StatusCode == http.StatusUnprocessableEntity && code == api.BrokerErrCodeGitConfigRefused:
		// The repository's git config sets keys agents may not be given.
		// The broker's text names every refused key and its remedy, never
		// a value or a host path.
	case se.StatusCode == http.StatusUnprocessableEntity && code == api.LaunchCodeImageDigestRequired:
		// The runtime requires a sha256 digest-pinned image and rejected or
		// could not resolve the supplied image reference. The broker's text
		// carries only the fixed reason, credential-redacted image reference,
		// and remediation — never broker paths, credentials, or raw upstream
		// error text.
	case se.StatusCode == http.StatusUnprocessableEntity && code == api.LaunchCodeSharedDirStorageUnconfigured:
		// The Kubernetes runtime refused to create a shared-dir PVC without
		// NFS project storage or shared_dir_storage_class. Answer with the
		// hub's own fixed, path-free text so an untrusted or older broker
		// cannot leak namespaces or claim names through this code.
		writeError(w, se.StatusCode, code, sharedDirStorageUnconfiguredRefusalMessage, nil)
		return true
	case se.StatusCode == http.StatusServiceUnavailable && code == projectStorageUnavailableErrorCode:
		// The broker does not see the project storage share. Its message is
		// relayed only when it is one of the known path-free texts; a broker
		// built before those texts put the host mount path in the message,
		// so anything else is replaced by a fixed text.
		writeError(w, se.StatusCode, code, projectStorageRefusalMessage(se.brokerErrorMessage()), nil)
		return true
	case se.StatusCode == http.StatusConflict && code == projectPathNotInitializedErrorCode:
		// The broker's text names a host path: answer with the hub's own
		// path-free text. Callers that hold the agent use
		// relayProjectPathRefusal first, which may add the provider path.
		writeError(w, se.StatusCode, code, projectPathRefusalGeneric, nil)
		return true
	case se.StatusCode == http.StatusConflict && code == ErrCodeConflict:
	case se.StatusCode == http.StatusNotFound && code == ErrCodeNotFound:
		// A configured harness-config or template that did not resolve on the
		// broker during create, start, or restart (ptone/scion#1316, #5433,
		// #5682). Matches only ErrCodeNotFound, not agent_not_found or plain
		// non-JSON 404s.
	case se.StatusCode == http.StatusForbidden && code == ErrCodeForbidden:
		// Harness-config policy is today the broker's only producer of a
		// 403 "forbidden". If the broker ever sends 403 forbidden with a
		// different meaning, give that refusal its own code or revisit
		// this mapping, or it will be relayed as a policy refusal.
	default:
		return false
	}
	msg := se.brokerErrorMessage()
	if tier != nil && se.StatusCode == http.StatusBadRequest && code == ErrCodeValidationError && isBrokerGCPIdentityError(msg) {
		msg += tier.BrokerRejectionSuffix(mode)
	}
	writeError(w, se.StatusCode, code, msg, nil)
	return true
}

// brokerWorkspaceNotPermittedReason returns the allowlisted
// workspace_not_permitted reason code from se's error.details, or "" if absent
// or unrecognized.
func brokerWorkspaceNotPermittedReason(se *brokerStatusError) string {
	if se == nil {
		return ""
	}
	reason, _ := se.brokerErrorDetails()[api.BrokerErrDetailReason].(string)
	return api.NormalizeWorkspaceNotPermittedReason(reason)
}

// workspaceNotPermittedClientDetails returns the allowlisted details map for a
// relayed workspace_not_permitted refusal, or nil when reason is empty.
func workspaceNotPermittedClientDetails(reason string) map[string]interface{} {
	norm := api.NormalizeWorkspaceNotPermittedReason(reason)
	if norm == "" {
		return nil
	}
	return map[string]interface{}{api.BrokerErrDetailReason: norm}
}

// brokerWorkspaceNotPermittedRefusal reports whether err carries a runtime
// broker's 400 workspace_not_permitted refusal and returns its status, code,
// and the hub's fixed client-safe message.
func brokerWorkspaceNotPermittedRefusal(err error) (status int, code, message string, ok bool) {
	var se *brokerStatusError
	if !errors.As(err, &se) || se == nil || se.StatusCode != http.StatusBadRequest ||
		se.brokerErrorCode() != api.LaunchCodeWorkspaceNotPermitted {
		return 0, "", "", false
	}
	reason := brokerWorkspaceNotPermittedReason(se)
	return se.StatusCode, api.LaunchCodeWorkspaceNotPermitted, api.WorkspaceNotPermittedMessage(reason), true
}

// sharedDirStorageUnconfiguredRefusalMessage is the hub's fixed, path-free
// text for a broker's 422 shared_dir_storage_unconfigured refusal.
const sharedDirStorageUnconfiguredRefusalMessage = "shared directory storage is not configured: set shared_dir_storage_class to a ReadWriteMany storage class, configure NFS project storage, or disable default_scratchpad and remove the project's shared directories"

// brokerSharedDirStorageRefusal reports whether err carries a runtime broker's
// 422 shared_dir_storage_unconfigured refusal and returns its status, code,
// and the hub's fixed client-safe message.
func brokerSharedDirStorageRefusal(err error) (status int, code, message string, ok bool) {
	var se *brokerStatusError
	if !errors.As(err, &se) || se == nil || se.StatusCode != http.StatusUnprocessableEntity ||
		se.brokerErrorCode() != api.LaunchCodeSharedDirStorageUnconfigured {
		return 0, "", "", false
	}
	return se.StatusCode, api.LaunchCodeSharedDirStorageUnconfigured, sharedDirStorageUnconfiguredRefusalMessage, true
}

// projectStorageRefusalFallback is the hub's text for a broker's 503
// project_storage_unavailable whose message is not one of the known
// path-free texts (scionrt.ProjectShareClientTexts).
const projectStorageRefusalFallback = "project storage share is not available on the runtime broker; the broker log has the details"

// projectStorageRefusalMessage returns msg when it is one of the runtime
// broker's known path-free project storage refusal texts, and
// projectStorageRefusalFallback otherwise.
func projectStorageRefusalMessage(msg string) string {
	if slices.Contains(scionrt.ProjectShareClientTexts(), msg) {
		return msg
	}
	return projectStorageRefusalFallback
}

// brokerProjectStorageRefusal reports whether err carries a runtime broker's
// 503 project_storage_unavailable, and returns its status, code and message
// filtered by projectStorageRefusalMessage. Every hub path that reports
// that refusal, as a response or as recorded text, uses it, so an older
// broker's path-bearing message never reaches a client.
func brokerProjectStorageRefusal(err error) (status int, code, message string, ok bool) {
	var se *brokerStatusError
	if !errors.As(err, &se) || se == nil || se.StatusCode != http.StatusServiceUnavailable ||
		se.brokerErrorCode() != projectStorageUnavailableErrorCode {
		return 0, "", "", false
	}
	return se.StatusCode, projectStorageUnavailableErrorCode, projectStorageRefusalMessage(se.brokerErrorMessage()), true
}

// skillResolutionClientDetails keeps the skill and cause entries of a
// broker skill resolution failure's details, or returns nil when neither is
// present.
func skillResolutionClientDetails(details map[string]interface{}) map[string]interface{} {
	var out map[string]interface{}
	for _, k := range []string{"skill", "cause"} {
		if v, ok := details[k]; ok {
			if out == nil {
				out = make(map[string]interface{}, 2)
			}
			out[k] = v
		}
	}
	return out
}

// brokerLayoutRefusalMessage returns msg when it is one of the Runtime Broker's
// known path-free refusal texts for a layout refusal code
// (private_state_permissions or retired_project_layout), and the fixed default
// text for code otherwise. This guarantees no host path can leak through the
// Hub even from an unexpected or older broker message.
func brokerLayoutRefusalMessage(code, msg string) string {
	switch code {
	case api.LaunchCodePrivateStatePermissions:
		const defaultMsg = "broker state directories are group or world writable; run scion doctor on the broker host"
		disabledMsg := fmt.Sprintf("broker state directories are group or world writable; automatic repair is disabled on this hub (experiment %s); run scion doctor on the broker host", experiments.BrokerLayoutRepair)
		if msg == defaultMsg || msg == disabledMsg {
			return msg
		}
		return defaultMsg
	case api.LaunchCodeRetiredProjectLayout:
		const defaultMsg = "the project directory on this broker uses a retired layout; run scion doctor on the broker host"
		disabledMsg := fmt.Sprintf("the project directory on this broker uses a retired layout; automatic repair is disabled on this hub (experiment %s); run scion doctor on the broker host", experiments.BrokerLayoutRepair)
		if msg == defaultMsg || msg == disabledMsg {
			return msg
		}
		return defaultMsg
	default:
		return "broker layout check failed; run scion doctor on the broker host"
	}
}

// brokerLayoutClientDetails keeps only the allowlisted details.experiment key
// (when it names experiments.BrokerLayoutRepair) from a broker layout refusal,
// dropping internal markers such as startAttempted or runId.
func brokerLayoutClientDetails(details map[string]interface{}) map[string]interface{} {
	if exp, ok := details["experiment"].(string); ok && exp == experiments.BrokerLayoutRepair {
		return map[string]interface{}{"experiment": exp}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Passthrough-to-assign translation for cloudrun-sandbox runtimes
// ---------------------------------------------------------------------------

// resolvePassthroughProfile resolves the one runtime profile an agent runs
// under on broker and reports whether it has the "cloudrun-sandbox" type:
// such a profile runs gVisor sandboxes that cannot reach the real GCE
// metadata server. resolvedProfile is that profile's name, or "" when none
// resolves.
// profileName is the agent's effective profile (see
// effectiveRuntimeProfileName); resolveAgentRuntimeProfileType falls back to
// the broker's default profile, then to a sole profile. A profile that cannot
// be resolved (including any flat Runtime Broker, which stores no profiles)
// is reported as not cloudrun-sandbox, so no host service account is
// assigned on a guess.
func resolvePassthroughProfile(broker *store.RuntimeBroker, profileName string) (resolvedProfile string, isSandbox bool) {
	_ = profileName
	if broker == nil || broker.RuntimeTarget == nil {
		return "", false
	}
	return "", broker.RuntimeTarget.Type == "cloudrun-sandbox"
}

// translatePassthroughForSandbox translates a passthrough GCP identity config
// to assign mode when the runtime profile the agent resolves to on the target
// broker has the cloudrun-sandbox type. The mode follows that one profile's
// type: other profiles the broker also offers play no part.
//
// project supplies the project's active profile when the agent names none
// (effectiveRuntimeProfileName); it may be nil only where the project has no
// active profile to contribute.
//
// Whenever the profile resolves, it is recorded on the agent
// (pinResolvedProfile: AppliedConfig.Profile and CreateInputs.Profile, when
// empty) in the same change as the mode, whichever way the mode goes.
// Later starts and reincarnations then run under the profile the mode was
// decided on, rather than one resolved afresh from the project's active
// profile or the broker's default at that time. A profile that cannot be
// resolved is not recorded.
//
// Inside gVisor sandboxes the real GCE metadata server at 169.254.169.254 is
// unreachable, so passthrough mode produces no credentials. The translation
// uses the broker's registered host service account — semantically equivalent
// to passthrough (same identity) — and the assign machinery (metadata
// emulator → hub gcp-token endpoint → IAM impersonation) works inside the
// sandbox.
//
// The GCP setting is left unchanged when:
//   - the agent's config is not passthrough,
//   - the agent's profile cannot be resolved (passthrough is kept and no
//     profile is recorded),
//   - the agent's resolved profile is not a cloudrun-sandbox profile
//     (passthrough is kept and the profile is recorded), or
//   - the broker has no host SA registered (leaves passthrough as-is with a
//     warning; the profile is recorded).
//
// Otherwise the translation makes the Hub impersonate the host service
// account, so it is gated for every passthrough source (explicit, PATCH,
// project default, hub default, scheduled) in this one place:
//  1. gcpIamCheckMode must be enforce, as for any hub-scoped assignment;
//  2. the creator on ctx must pass the passthrough gate for this broker
//     (evaluatePassthroughIdentity: broker owner or admin, plus actAs on the
//     host service account);
//  3. the record used must pass the shared service-account rules
//     (saAssignPolicyPreconditions).
//
// A refusal is a *passthroughTranslationDenied and leaves no record or
// assignment behind; checks 1 and 2 run before any record is created. r
// names the request in denial logs and may be nil (the scheduler).
//
// On success the agent's AppliedConfig.GCPIdentity is rewritten in place to
// assign mode with the broker's host SA, and a GCPServiceAccount record is
// created if one does not already exist for the email.
func (s *Server) translatePassthroughForSandbox(
	ctx context.Context,
	r *http.Request,
	agent *store.Agent,
	brokerID string,
	project *store.Project,
) error {
	if agent.AppliedConfig == nil || agent.AppliedConfig.GCPIdentity == nil {
		return nil
	}
	if agent.AppliedConfig.GCPIdentity.MetadataMode != store.GCPMetadataModePassthrough {
		return nil
	}

	if brokerID == "" {
		return fmt.Errorf("cannot translate passthrough: no broker ID")
	}

	broker, err := s.store.GetRuntimeBroker(ctx, brokerID)
	if err != nil {
		return fmt.Errorf("load broker %s: %w", brokerID, err)
	}
	profileName := effectiveRuntimeProfileName(agent.AppliedConfig.Profile, project)
	resolvedProfile, isSandbox := resolvePassthroughProfile(broker, profileName)
	pinResolvedProfile(agent.AppliedConfig, resolvedProfile)
	if !isSandbox {
		return nil // not a sandbox profile — passthrough works as-is
	}

	if broker.GCPHostServiceAccountEmail == "" {
		// The broker has no host SA registered, so there is nothing to
		// translate to. Explicit passthrough is refused earlier by the
		// passthrough gate; a default passthrough is left as-is and the
		// agent gets no credentials.
		slog.WarnContext(ctx, "cloudrun-sandbox broker has no host SA — cannot translate passthrough to assign",
			"broker_id", broker.ID, "broker_name", broker.Name)
		return nil
	}

	// 1. Hub-scoped impersonation needs gcpIamCheckMode=enforce.
	mode := s.saAssignCheckModeValue()
	if mode != SAAssignCheckEnforce {
		slog.WarnContext(ctx, "passthrough translation refused: gcpIamCheckMode is not enforce",
			"broker_id", broker.ID, "mode", mode)
		return &passthroughTranslationDenied{status: http.StatusForbidden, code: ErrCodeForbidden,
			msg: passthroughTranslationModeDeniedMsg}
	}
	// 2. The creator must pass the passthrough gate for this broker.
	projectID := agent.ProjectID
	if projectID == "" && project != nil {
		projectID = project.ID
	}
	if d := s.evaluatePassthroughIdentity(ctx, r, broker, projectID, SurfacePassthroughTranslation); d != nil {
		return &passthroughTranslationDenied{status: http.StatusForbidden, code: ErrCodeForbidden, msg: d.msg}
	}

	// Ensure a GCPServiceAccount record exists for the broker's host SA.
	sa, err := s.ensureHostSARecord(ctx, broker)
	if err != nil {
		return fmt.Errorf("ensure host SA record: %w", err)
	}

	// 3. The shared service-account rules, on the record actually used.
	if pre := saAssignPolicyPreconditions(sa, agent.ProjectID, mode); pre != nil {
		slog.WarnContext(ctx, "passthrough translation refused by service-account rules",
			"broker_id", broker.ID, "sa_id", sa.ID, "rule", string(pre.Kind))
		switch pre.Kind {
		case saAssignPreconditionUnverified:
			return &passthroughTranslationDenied{status: http.StatusBadRequest,
				code: ErrCodeIdentityNotVerified, msg: identityNotVerifiedMessage(sa)}
		case saAssignPreconditionHubMode:
			return &passthroughTranslationDenied{status: http.StatusForbidden, code: ErrCodeForbidden,
				msg: passthroughTranslationModeDeniedMsg}
		default:
			return &passthroughTranslationDenied{status: http.StatusBadRequest,
				code: ErrCodeValidationError, msg: msgSANotAvailableInProject}
		}
	}

	slog.InfoContext(ctx, "translated passthrough to assign for cloudrun-sandbox",
		"agent", agent.Name, "broker", broker.Name,
		"sa_email", sa.Email, "sa_id", sa.ID)

	agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
		MetadataMode:        store.GCPMetadataModeAssign,
		ServiceAccountID:    sa.ID,
		ServiceAccountEmail: sa.Email,
		ProjectID:           sa.ProjectID,
	}

	// Mark the translation so operators and the UI can distinguish a
	// hub-translated assign from a user-requested one.
	if agent.Annotations == nil {
		agent.Annotations = make(map[string]string)
	}
	agent.Annotations["scion.dev/gcp-identity-translated-from"] = "passthrough"

	return nil
}

// SurfacePassthroughTranslation labels the passthrough gate's audit record
// when it runs for translation to assign mode on a cloudrun-sandbox profile.
const SurfacePassthroughTranslation = "passthrough-translation"

// passthroughTranslationModeDeniedMsg is the refusal when translation would
// need hub-scoped impersonation outside gcpIamCheckMode=enforce.
const passthroughTranslationModeDeniedMsg = "GCP identity passthrough on a cloudrun-sandbox profile uses the " +
	"broker's host service account through the Hub, which requires gcpIamCheckMode=enforce"

// passthroughTranslationDenied is a refusal from
// translatePassthroughForSandbox. HTTP callers write it with write; other
// callers (the scheduler) fail with its message.
type passthroughTranslationDenied struct {
	status int
	code   string
	msg    string
}

func (d *passthroughTranslationDenied) Error() string { return d.msg }

func (d *passthroughTranslationDenied) write(w http.ResponseWriter) {
	writeError(w, d.status, d.code, d.msg, nil)
}

// writePassthroughTranslationError writes a translation failure: a refusal
// with its own status, a host record conflict as 409, a failed impersonation
// probe as 502, anything else as a 500.
func writePassthroughTranslationError(w http.ResponseWriter, err error) {
	var denied *passthroughTranslationDenied
	if errors.As(err, &denied) {
		denied.write(w)
		return
	}
	if errors.Is(err, errHostSARecordConflict) {
		Conflict(w, errHostSARecordConflict.Error())
		return
	}
	if errors.Is(err, errHostSARecordUnverifiable) {
		writeError(w, http.StatusBadGateway, "gcp_verification_failed", errHostSARecordUnverifiable.Error(), nil)
		return
	}
	writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError,
		"failed to configure GCP identity for sandbox runtime: "+err.Error(), nil)
}

// hostSATranslationCreator is the CreatedBy of the hub-scoped records that
// translatePassthroughForSandbox creates for a broker's host service account.
const hostSATranslationCreator = store.HostSATranslationCreator

// errHostSARecordConflict: the broker's host service account is registered at
// project scope or managed by the Hub, so a hub-scoped record for it would
// make it reachable from every project.
var errHostSARecordConflict = errors.New("the broker's host service account is registered as a " +
	"project-scoped or Hub-managed service account; it cannot be used through sandbox passthrough translation")

// errHostSARecordUnverifiable: the Hub could not confirm it can impersonate
// the broker's host service account, so no record is created for it.
var errHostSARecordUnverifiable = errors.New("the Hub could not verify that it can impersonate the " +
	"broker's host service account")

// ensureHostSARecord looks up or creates the hub-scoped GCPServiceAccount
// record that sandbox passthrough translation assigns for a broker's host
// service account. The assign flow (JWT scope minting, gcp-token endpoint)
// needs a real ServiceAccountID foreign key.
//
// The record is bound to the broker: only a record this function created for
// the same broker (ScopeID == broker.ID, CreatedBy ==
// hostSATranslationCreator) is reused. ScopeID selects the record here and is
// never a reachability input; a hub-scoped record is reachable from every
// project either way. Two brokers sharing a host service account each get
// their own record.
//
// An email that has any project-scoped or Hub-managed record is refused
// (errHostSARecordConflict), on reuse as well as on create, so translation
// never widens such an account to hub scope.
//
// A new record is marked verified only after the Hub's impersonation probe
// succeeds (VerifyImpersonation); with no token generator, or when the probe
// fails, nothing is created (errHostSARecordUnverifiable).
func (s *Server) ensureHostSARecord(
	ctx context.Context,
	broker *store.RuntimeBroker,
) (*store.GCPServiceAccount, error) {
	email := broker.GCPHostServiceAccountEmail

	// Every record with this email, in every scope. Emails are compared
	// ignoring letter case: not every writer normalizes them, and a record
	// that differs only in case is the same account. The store's fold
	// predicate selects the rows and strings.EqualFold rechecks each one.
	all, err := s.store.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{EmailFold: email})
	if err != nil {
		return nil, fmt.Errorf("lookup SA by email %s: %w", email, err)
	}
	for i := range all {
		if !strings.EqualFold(all[i].Email, email) {
			continue
		}
		if all[i].Scope != store.ScopeHub || all[i].Managed {
			slog.WarnContext(ctx, "passthrough translation refused: host SA has a project-scoped or managed record",
				"broker", broker.ID, "sa_id", all[i].ID, "scope", all[i].Scope, "managed", all[i].Managed)
			return nil, errHostSARecordConflict
		}
	}
	if sa := brokerHostSARecord(all, email, broker.ID); sa != nil {
		return sa, nil
	}

	s.mu.RLock()
	gen := s.gcpTokenGenerator
	s.mu.RUnlock()
	if gen == nil {
		return nil, errHostSARecordUnverifiable
	}
	if verifyErr := gen.VerifyImpersonation(ctx, email); verifyErr != nil {
		slog.WarnContext(ctx, "passthrough translation refused: impersonation probe failed",
			"broker", broker.ID, "sa_email", email, "error", verifyErr)
		return nil, errHostSARecordUnverifiable
	}

	// ScopeID is provenance for hub-scoped accounts; the broker ID binds the
	// record to this broker (see brokerHostSARecord).
	projectID := broker.GCPHostProjectID
	if projectID == "" {
		projectID = projectIDFromServiceAccountEmail(email)
	}
	now := time.Now()
	sa := &store.GCPServiceAccount{
		ID:          gouuid.New().String(),
		Scope:       store.ScopeHub,
		ScopeID:     broker.ID,
		Email:       email,
		ProjectID:   projectID,
		DisplayName: fmt.Sprintf("Broker host SA (%s)", broker.Name),
		DefaultScopes: []string{
			"https://www.googleapis.com/auth/cloud-platform",
		},
		// Verified by the impersonation probe above.
		Verified:           true,
		VerifiedAt:         now,
		VerificationStatus: store.GCPVerificationVerified,
		CreatedBy:          hostSATranslationCreator,
		CreatedAt:          now,
		Managed:            false, // not created by Hub SA provisioning
	}

	if err := s.store.CreateGCPServiceAccount(ctx, sa); err != nil {
		// Race condition: another request may have created the record
		// between our lookup and create. Try the broker-bound lookup again.
		again, lookupErr := s.store.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
			EmailFold: email,
			Scope:     store.ScopeHub,
			ScopeID:   broker.ID,
		})
		if lookupErr != nil {
			return nil, fmt.Errorf("create SA %s: %w (retry lookup: %v)", email, err, lookupErr)
		}
		if existing := brokerHostSARecord(again, email, broker.ID); existing != nil {
			return existing, nil
		}
		return nil, fmt.Errorf("create SA %s: %w", email, err)
	}

	slog.InfoContext(ctx, "created hub-scoped GCPServiceAccount for broker host SA",
		"sa_id", sa.ID, "sa_email", sa.Email, "broker", broker.Name)
	return sa, nil
}

// brokerHostSARecord returns the record in rows for email (ignoring letter
// case) that translation created for brokerID, or nil.
func brokerHostSARecord(rows []store.GCPServiceAccount, email, brokerID string) *store.GCPServiceAccount {
	for i := range rows {
		if strings.EqualFold(rows[i].Email, email) && store.IsHostSATranslationRecord(&rows[i]) &&
			rows[i].ScopeID == brokerID && !rows[i].Managed {
			return &rows[i]
		}
	}
	return nil
}

// agentInterruptDeps builds the dependency bundle for pkg/hub/agentinterrupt
// without adding new (*Server) methods to top-level pkg/hub.
func agentInterruptDeps(s *Server) agentinterrupt.Deps {
	return agentinterrupt.Deps{
		Store:                   s.store,
		IsManagedRuntime:        isManagedAgentRuntime,
		IsShellAgent:            isShellAgent,
		IsReincarnationInFlight: reincarnationInFlight,
		IsAgentHeld:             s.agentHeld,
		ResolveHarness: func(ctx context.Context, agent *store.Agent) string {
			return s.effectiveAgentHarnessTypeMemo(ctx, agent, newHarnessTypeMemo())
		},
		DispatchInterrupt: func(ctx context.Context, agent *store.Agent, cancelStatusRelay bool) error {
			disp := s.GetDispatcher()
			if disp == nil {
				return agentinterrupt.ErrBrokerUnavailable
			}
			idisp, ok := disp.(AgentInterruptDispatcher)
			if !ok {
				return agentinterrupt.ErrBrokerUnavailable
			}
			return idisp.DispatchAgentInterrupt(ctx, agent, cancelStatusRelay)
		},
		PublishStatus: func(ctx context.Context, priorActivity string, updated *store.Agent) {
			if updated == nil || !updated.DeletedAt.IsZero() {
				return
			}
			if s.events != nil {
				publishCtx := withPriorAgentActivity(ctx, priorActivity)
				s.events.PublishAgentStatus(publishCtx, updated)
			}
			s.clearNotReadyBackoff(updated.ID)
			s.scheduleHeldMessageRedrive(updated.ID)
		},
		RecordAudit: func(ctx context.Context, evt agentinterrupt.AuditEvent) {
			afterJSON, _ := json.Marshal(map[string]any{
				"project_id":       evt.ProjectID,
				"outcome":          evt.Outcome,
				"force_idle":       evt.ForceIdle,
				"activity_updated": evt.ActivityUpdated,
			})
			rec := &store.MutationAuditRecord{
				MutationType: "agent_interrupted",
				TargetType:   "agent",
				TargetID:     evt.AgentID,
				AfterSummary: string(afterJSON),
				Timestamp:    time.Now().UTC(),
			}
			auditActorFromContext(ctx).ApplyActor(rec)
			if err := s.store.CreateMutationAudit(ctx, rec); err != nil {
				slog.Warn("failed to record mutation audit for agent interrupt",
					"agent_id", evt.AgentID, "project_id", evt.ProjectID, "error", err)
			}
		},
	}
}
