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

// Package hostguard implements the role-agnostic host-role guard for non-IAP
// Hub hostnames served on the shared HTTP listener. Each configured hostname
// maps to at most one Role (such as "content" or "public_ingress"), confined
// by r.Host to a closed route table with credentials stripped before
// authentication.
package hostguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

var (
	// ErrInvalidHost is returned by NewTable when a role has an unset Host.
	ErrInvalidHost = errors.New("hostguard: role has unset host")
	// ErrHubHostConflict is returned by NewTable when a role claims the hub's own host name.
	ErrHubHostConflict = errors.New("hostguard: role host conflicts with hub host")
	// ErrAgentHostConflict is returned by NewTable when a role claims the agent endpoint's host name.
	ErrAgentHostConflict = errors.New("hostguard: role host conflicts with agent endpoint host")
	// ErrDuplicateHost is returned by NewTable when two roles claim the same host name.
	ErrDuplicateHost = errors.New("hostguard: duplicate role host")
)

// Host is a parsed origin host+port used for strict r.Host matching.
// The zero value matches no request.
type Host struct {
	Host        string // lower-cased host name, no trailing dot
	Port        string // explicit or scheme's default port
	DefaultPort string // scheme's default port
}

// ParseOrigin parses an origin URL using config.ParseContentURL (https://host[:port],
// or http for loopback only; no path, query, fragment, or userinfo).
func ParseOrigin(raw string) (Host, bool) {
	p, ok := config.ParseContentURL(raw)
	if !ok {
		return Host{}, false
	}
	return Host{
		Host:        p.Host,
		Port:        p.Port,
		DefaultPort: p.DefaultPort,
	}, true
}

// IsSet reports whether h is a valid non-zero Host.
func (h Host) IsSet() bool { return h.Host != "" }

// MatchesRequestHost reports whether a request Host (r.Host) names this origin:
// host compared case-insensitively (a single trailing dot ignored), port matched
// exactly with DefaultPort implied when reqHost carries no explicit port.
func (h Host) MatchesRequestHost(reqHost string) bool {
	if !h.IsSet() {
		return false
	}
	host, port := reqHost, ""
	if splitHost, splitPort, err := net.SplitHostPort(reqHost); err == nil {
		host, port = splitHost, splitPort
	}
	if port == "" {
		port = h.DefaultPort
	}
	return strings.TrimSuffix(strings.ToLower(host), ".") == h.Host && port == h.Port
}

// HostNameOf returns the lower-cased host name of an absolute URL with any
// trailing dot dropped, or "" when it has none.
func HostNameOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return normalizeHostName(u.Hostname())
}

// RequestHostName returns the host name of a request Host (host[:port], as the
// hub receives it), lower-cased with any trailing dot dropped.
func RequestHostName(reqHost string) string {
	host := reqHost
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		host = h
	}
	return normalizeHostName(host)
}

func normalizeHostName(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// Role describes one confined host role in a Table.
type Role struct {
	// Name identifies the role (e.g. "content", "public_ingress").
	Name string
	// Host is the normalized origin host+port that activates this role.
	Host Host
	// Match evaluates whether r is admitted by this role's closed route table.
	// Returning (matched, true) admits the request and passes matched to StripHeaders.
	// A nil Match admits nothing.
	Match func(*http.Request) (any, bool)
	// StripHeaders removes role- and route-specific credential/identity headers
	// from the cloned request's headers, after Cookie and Authorization have
	// already been removed.
	StripHeaders func(h http.Header, matched any)
	// WrapWriter wraps the ResponseWriter to enforce fixed response headers on
	// both admitted and refused responses. If nil, the original writer is used.
	WrapWriter func(http.ResponseWriter) http.ResponseWriter
	// MarkContext returns the context attached to the cloned request passed to
	// inner handlers. If nil, r.Context() is used unchanged.
	MarkContext func(context.Context) context.Context
	// Refuse handles a request that matched Host but was rejected by Match.
	// It receives the wrapped writer (if WrapWriter != nil) and the request.
	// If nil, http.NotFound is written.
	Refuse func(http.ResponseWriter, *http.Request)
}

// Table maps non-IAP hostnames to at most one Role, with a fast path for the
// hub's own host name. A nil or empty Table matches no request.
type Table struct {
	hubHost   string
	agentHost string
	roles     []Role
}

// NewTable builds a validated Table for hubHost and agentHost (host names,
// case-insensitive). It rejects any role with an unset host, any role claiming
// hubHost or agentHost, and any two roles claiming the same host name.
func NewTable(hubHost, agentHost string, roles ...Role) (*Table, error) {
	normHub := normalizeHostName(hubHost)
	normAgent := normalizeHostName(agentHost)

	seen := make(map[string]string, len(roles))
	copied := make([]Role, 0, len(roles))
	for _, role := range roles {
		if !role.Host.IsSet() {
			return nil, fmt.Errorf("%w: role %q", ErrInvalidHost, role.Name)
		}
		h := normalizeHostName(role.Host.Host)
		if normHub != "" && h == normHub {
			return nil, fmt.Errorf("%w: role %q host %q", ErrHubHostConflict, role.Name, h)
		}
		if normAgent != "" && h == normAgent {
			return nil, fmt.Errorf("%w: role %q host %q", ErrAgentHostConflict, role.Name, h)
		}
		if prev, dup := seen[h]; dup {
			return nil, fmt.Errorf("%w: host %q claimed by %q and %q", ErrDuplicateHost, h, prev, role.Name)
		}
		seen[h] = role.Name
		copied = append(copied, role)
	}
	return &Table{
		hubHost:   normHub,
		agentHost: normAgent,
		roles:     copied,
	}, nil
}

// HubHost returns the normalized hub host name used for the fast path.
func (t *Table) HubHost() string {
	if t == nil {
		return ""
	}
	return t.hubHost
}

// Lookup returns the Role matching reqHost (r.Host), or (Role{}, false) when
// reqHost is the hub's own host or does not match any configured role.
func (t *Table) Lookup(reqHost string) (Role, bool) {
	if t == nil || len(t.roles) == 0 {
		return Role{}, false
	}
	if t.hubHost != "" && RequestHostName(reqHost) == t.hubHost {
		return Role{}, false
	}
	for _, role := range t.roles {
		if role.Host.MatchesRequestHost(reqHost) {
			return role, true
		}
	}
	return Role{}, false
}

// Guard returns the outermost HTTP middleware enforcing the host-role table
// returned by tableFor for each request. Requests whose r.Host matches no role
// pass through untouched. Requests matching a role are confined to role.Match,
// have Cookie and Authorization plus role.StripHeaders removed on a cloned
// request, carry role.MarkContext, and write through role.WrapWriter.
func Guard(tableFor func(*http.Request) *Table) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var t *Table
			if tableFor != nil {
				t = tableFor(r)
			}
			role, ok := t.Lookup(r.Host)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			rw := w
			if role.WrapWriter != nil {
				rw = role.WrapWriter(w)
			}
			var matched any
			var admitted bool
			if role.Match != nil {
				matched, admitted = role.Match(r)
			}
			if !admitted {
				if role.Refuse != nil {
					role.Refuse(rw, r)
				} else {
					http.NotFound(rw, r)
				}
				return
			}
			ctx := r.Context()
			if role.MarkContext != nil {
				ctx = role.MarkContext(ctx)
			}
			r2 := r.Clone(ctx)
			for k := range r2.Header {
				if strings.EqualFold(k, "Cookie") || strings.EqualFold(k, "Authorization") {
					delete(r2.Header, k)
				}
			}
			if role.StripHeaders != nil {
				role.StripHeaders(r2.Header, matched)
			}
			next.ServeHTTP(rw, r2)
		})
	}
}
