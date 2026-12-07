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
	"net/http"
	"strings"
)

// Content response-header policy for user- and agent-written responses.
//
// This file is the single home in pkg/hub for the policy headers sent on
// responses whose bytes are written by users or agents, and for the override
// lists that keep proxied agent apps from replacing hub-owned page headers.
//
// # Response kinds and header ownership
//
// Every HTTP response the hub serves falls into one of the response kinds
// below. Each entry names the headers the hub owns and (where applicable)
// which headers agent apps may set.
//
//  1. Hub SPA shell and web UI document navigation (web.go, web_csp.go):
//     - Hub-owned on every web response (WebServer.securityHeadersMiddleware):
//       Content-Security-Policy (per-response nonce via webContentSecurityPolicy),
//       X-Frame-Options: DENY, X-Content-Type-Options: nosniff,
//       X-XSS-Protection: 1; mode=block,
//       Referrer-Policy: strict-origin-when-cross-origin,
//       Permissions-Policy (webPermissionsPolicy).
//     - Shell-only reporting headers (web_csp.go setShellReportHeaders, set
//       ONLY on SPA shell HTML documents and never on API, asset, or content
//       responses):
//       Content-Security-Policy-Report-Only (webTrustedTypesReportOnlyPolicy),
//       Reporting-Endpoints (webReportingEndpoints).
//
//  2. Stored user/agent content document navigation and downloads
//     (workspace and shared-directory files in project_workspace_handlers.go,
//     legacy chat attachments in handlers_chat_v2.go, GCS storage streaming
//     via deps_gcp.go / pkg/hub/gcp/gcs_link.go):
//     - Hub-owned: Content-Security-Policy (untrustedContentSandboxCSP),
//       Permissions-Policy (untrustedContentPermissionsPolicy),
//       Referrer-Policy: no-referrer (set via setUntrustedContentHeaders),
//       X-Content-Type-Options: nosniff, Content-Type, Content-Disposition,
//       and route-specific Cache-Control.
//     - Sandboxed to an opaque origin (never allow-same-origin, no
//       allow-forms) with frame-ancestors 'none'.
//
//  3. Agent-served live apps over the port-forward and conduit proxies
//     (port_forward_handlers.go, conduit_proxy.go, port_view.go):
//     - Hub-generated responses on proxy routes (auth, error, redirect):
//       - Standard proxy routes (setAgentPortPagePolicy, applied by
//         agentPortPolicyMiddleware and conduit ErrorHandler):
//         Content-Security-Policy (untrustedContentSandboxCSP),
//         Permissions-Policy (untrustedContentPermissionsPolicy),
//         Referrer-Policy: no-referrer, X-Content-Type-Options: nosniff.
//       - Page view route (/api/v1/portview/<capability>/...,
//         setPortViewResponseHeaders):
//         Content-Security-Policy (untrustedContentSandboxCSP),
//         X-Content-Type-Options: nosniff, Referrer-Policy: no-referrer,
//         Access-Control-Allow-Origin: * (and Access-Control-Allow-Credentials
//         removed).
//     - Proxied app responses (both tunnel and conduit transports):
//       - Stripped from the app before merging (stripFromProxyResponse) so
//         agent apps can never override hub-owned headers or alter hub-origin
//         state:
//         - Origin/storage/sandbox: Set-Cookie, Set-Cookie2,
//           Content-Security-Policy, X-Content-Type-Options, Clear-Site-Data.
//         - Hub page security headers (matching securityHeadersMiddleware):
//           X-Frame-Options, X-XSS-Protection, Referrer-Policy,
//           Permissions-Policy.
//         - CORS headers (owned by corsMiddleware / setPortViewResponseHeaders):
//           Access-Control-Allow-Origin, Access-Control-Allow-Credentials,
//           Access-Control-Allow-Methods, Access-Control-Allow-Headers,
//           Access-Control-Allow-Private-Network,
//           Access-Control-Expose-Headers, Access-Control-Max-Age.
//         - Hop-by-hop headers (hopByHopHeader) are also removed by the
//           transport.
//       - Unconditionally set by the hub after stripping
//         (applyPortProxyResponsePolicy; cleared from the response writer first
//         via portProxyPolicyHeaders so each header is sent once):
//         Content-Security-Policy (agentServedPageSandboxCSP),
//         Permissions-Policy (untrustedContentPermissionsPolicy),
//         Referrer-Policy: no-referrer, X-Content-Type-Options: nosniff.
//       - Page view route additions (portViewModifyResponse): drops any app
//         Referrer-Policy and defaults Cache-Control to "private" only when the
//         app did not set Cache-Control.
//       - Headers agent apps MAY set: all other response headers, including
//         Content-Type, Content-Disposition, Cache-Control, ETag,
//         Last-Modified, Vary, Content-Encoding, Location, and custom
//         application headers.
//
//  4. Artifact viewer and streamed artifact files (implemented in
//     pkg/artifacts/view.go, pkg/artifacts/read.go, pkg/artifacts/archive.go;
//     documented here for completeness across content response kinds):
//     - Artifact viewer (/api/v1/artifacts/view/<capability>/...):
//       Content-Security-Policy (viewCSP: sandbox allow-scripts without
//       allow-same-origin, sources restricted to the capability's own path on
//       the configured content/public host, frame-ancestors 'self'),
//       X-Content-Type-Options: nosniff, Referrer-Policy: no-referrer,
//       Cache-Control: private, no-store, Content-Disposition: inline.
//     - Streamed artifact files and archives:
//       Content-Security-Policy (fileCSP: default-src 'none'; img-src 'self'
//       data:; style-src 'unsafe-inline'; sandbox),
//       X-Content-Type-Options: nosniff, Referrer-Policy: no-referrer,
//       Content-Disposition, Cache-Control.
//
//  5. Executable subresources (scripts, stylesheets, workers, SVG, fetch
//     responses):
//     - Hub-owned UI assets (/assets/*): receive securityHeadersMiddleware
//       headers (including X-Content-Type-Options: nosniff and the web CSP),
//       and do NOT receive the shell-only reporting headers
//       (Content-Security-Policy-Report-Only, Reporting-Endpoints).
//     - User/agent executable subresources served through stored-content,
//       agent-port proxy, or artifact-viewer routes: carry the same route's
//       sandbox CSP, X-Content-Type-Options: nosniff, and
//       Referrer-Policy: no-referrer (plus Permissions-Policy on hub routes).
//       Although CSP sandbox does not block subresource loads such as <img> or
//       <script>, sending it on every response guarantees that navigating
//       directly to the subresource URL renders in an opaque origin while
//       nosniff prevents MIME-confusion execution. Unauthenticated subresource
//       requests to agent-port proxy routes receive a plain-text 401 with
//       nosniff, Cache-Control: no-store, and Access-Control-Allow-Origin: *
//       (writePortProxyNoCredentialsWithBranding).

// untrustedContentSandboxCSP is sent on hub responses whose bytes are written
// by users or agents rather than by the hub: workspace and shared-dir files
// (above all ?view=true HTML and SVG, which would otherwise render on the
// hub's origin with the viewer's session), legacy chat attachments, and
// streamed storage objects. Anything that can write into a project, including
// its agents, could otherwise act as whoever opens the file. A sandboxed
// document gets an opaque origin: its scripts still run, so generated reports
// and visualisations keep working, but it cannot use the viewer's cookies
// against the hub or read the responses. allow-same-origin must never be
// added: it would undo exactly that isolation. The header has no effect when
// the response is loaded as a subresource such as an <img>, so inline image
// previews are unaffected.
//
// frame-ancestors 'none': these pages are never embedded in other pages,
// with or without the web frontend in front of the hub.
//
// allow-modals lets a document call print() (a report's Print button) and
// show alert/confirm/prompt dialogs. A dialog gives the document no reach
// beyond its own opaque origin: it is UI the document could draw itself.
//
// Never add allow-top-navigation-to-custom-protocols either: it would let the
// content launch desktop protocol handlers (mailto:, ms-word:, vscode:)
// without a click.
const untrustedContentSandboxCSP = "sandbox " + untrustedContentSandboxTokens + sandboxCSPSuffix

// agentServedPageSandboxCSP is the same policy with the tokens interactive
// apps need added to its sandbox directive. It is sent on pages an agent
// serves live through the port-forward and conduit proxies, which are apps
// (dashboards with search boxes and filters, 3D and map viewers) rather than
// stored files.
const agentServedPageSandboxCSP = "sandbox " + untrustedContentSandboxTokens + " " + agentServedPageSandboxTokens + sandboxCSPSuffix

// untrustedContentSandboxTokens are the sandbox tokens for every response
// whose bytes are written by users or agents. allow-same-origin must never
// be added.
const untrustedContentSandboxTokens = "allow-scripts allow-popups allow-popups-to-escape-sandbox allow-downloads allow-modals"

// agentServedPageSandboxTokens are added on agent-served pages only. None of
// them reaches past the page's opaque origin:
//   - allow-forms: a POST form the page submits is a cross-site request and
//     carries no SameSite=Lax session cookie; a GET form is a top-level
//     navigation a script can already make.
//   - allow-pointer-lock: needs a user gesture and is always released by Esc.
//   - allow-orientation-lock: locks screen rotation, normally only in
//     fullscreen.
//   - allow-presentation: the browser always asks which screen to use.
const agentServedPageSandboxTokens = "allow-forms allow-pointer-lock allow-orientation-lock allow-presentation"

// sandboxCSPSuffix follows the sandbox directive in every sandbox policy, so
// tokens are added to the token lists above, never appended to a finished
// policy string.
const sandboxCSPSuffix = "; frame-ancestors 'none'"

// untrustedContentPermissionsPolicy turns off the powerful browser features
// for user- and agent-written content. Browsers already deny most of them to
// an opaque origin; the header makes that hold independently of browser
// behaviour. It replaces webPermissionsPolicy on these responses, so it
// denies everything that one does. clipboard-read is off so a page cannot
// read what the viewer copied elsewhere; writing to the clipboard stays
// allowed.
const untrustedContentPermissionsPolicy = "accelerometer=(), gyroscope=(), magnetometer=(), " +
	"camera=(), microphone=(), geolocation=(), display-capture=(), " +
	"usb=(), serial=(), hid=(), bluetooth=(), payment=(), " +
	"publickey-credentials-get=(), publickey-credentials-create=(), clipboard-read=()"

// setUntrustedContentHeaders sets the sandbox csp, Permissions-Policy and
// Referrer-Policy on a hub response whose bytes are written by users or agents.
func setUntrustedContentHeaders(h http.Header, csp string) {
	h.Set("Content-Security-Policy", csp)
	h.Set("Permissions-Policy", untrustedContentPermissionsPolicy)
	h.Set("Referrer-Policy", "no-referrer")
}

// stripFromProxyResponse reports whether a header from the proxied agent
// response must not be relayed onto the hub origin: these are set by the
// hub itself (or intentionally omitted) so the response is sandboxed and
// cannot set or clear cookies, storage, or cache on the hub origin. CORS
// response headers are owned by the hub's corsMiddleware; relaying the
// agent's copies would duplicate them, which browsers reject. The page
// headers the web server sets on every response (X-Frame-Options,
// X-XSS-Protection, Referrer-Policy, Permissions-Policy; see
// securityHeadersMiddleware) are the hub's too, so the hub's own page
// headers are not combined with the proxied app's.
func stripFromProxyResponse(k string) bool {
	switch strings.ToLower(k) {
	case "set-cookie", "set-cookie2", "content-security-policy", "x-content-type-options", "clear-site-data":
		return true
	case "x-frame-options", "x-xss-protection", "referrer-policy", "permissions-policy":
		return true
	case "access-control-allow-origin", "access-control-allow-credentials", "access-control-allow-methods",
		"access-control-allow-headers", "access-control-allow-private-network", "access-control-expose-headers",
		"access-control-max-age":
		return true
	default:
		return false
	}
}

// portProxyPolicyHeaders are the response headers applyPortProxyResponsePolicy
// always sets. A transport that merges the app's headers into a response
// writer removes them from the writer first, so each is sent once.
// TestPortProxyPolicyHeadersMatchPolicy keeps the list equal to what the
// policy sets.
var portProxyPolicyHeaders = [...]string{"Content-Security-Policy", "Permissions-Policy", "Referrer-Policy", "X-Content-Type-Options"}

// setAgentPortPagePolicy sets the hub's sandbox page policy on a hub-generated
// response for an agent-port proxy route. Proxied app responses replace these
// headers (portProxyPolicyHeaders) via applyPortProxyResponsePolicy.
func setAgentPortPagePolicy(h http.Header) {
	setUntrustedContentHeaders(h, untrustedContentSandboxCSP)
	h.Set("X-Content-Type-Options", "nosniff")
}

// applyPortProxyResponsePolicy sets the hub's response policy on h, the
// headers of a proxied app response after stripFromProxyResponse, for both
// port proxy transports: the page view rules (portViewModifyResponse) when
// policy.portView, then the sandbox policy with its Permissions-Policy and
// Referrer-Policy, and nosniff. The sandbox headers and nosniff are set
// unconditionally and last: nothing sets them on a proxied answer after this,
// so the app cannot replace them.
func applyPortProxyResponsePolicy(h http.Header, policy portProxyPolicy) {
	if policy.portView {
		portViewModifyResponse(h)
	}
	setUntrustedContentHeaders(h, agentServedPageSandboxCSP)
	h.Set("X-Content-Type-Options", "nosniff")
}

// setPortViewResponseHeaders sets the hub's headers of every answer on the
// page view route: Content-Security-Policy, X-Content-Type-Options,
// Referrer-Policy and Access-Control-Allow-Origin, and removes
// Access-Control-Allow-Credentials. A proxied app's values for these
// headers are dropped (portViewModifyResponse), so each is sent once.
func setPortViewResponseHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", untrustedContentSandboxCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Del("Access-Control-Allow-Credentials")
}

// portViewModifyResponse applies the page view rules to the headers of a
// proxied app response, after the shared ones (stripFromProxyResponse):
// the app's Referrer-Policy is dropped, because the hub sets its own on
// every page view answer (setPortViewResponseHeaders), and a response
// without Cache-Control gets "private".
func portViewModifyResponse(h http.Header) {
	h.Del("Referrer-Policy")
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "private")
	}
}
