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

package scm

import (
	"slices"
	"strings"
)

// HostEntry maps a provider's web, git, and API hosts.
type HostEntry struct {
	Provider       Provider
	WebHost        string   // canonical web host, e.g. "gitlab.com"
	WebHostAliases []string // additional web hostnames or single-label wildcards, e.g. "*.visualstudio.com"
	GitHosts       []string // https clone hosts and ssh hosts (e.g. "ssh.dev.azure.com", "altssh.gitlab.com")
	APIHosts       []string // fixed endpoint set the fetcher may contact, incl. redirect targets
}

type wildcardHost struct {
	suffix string // e.g. ".visualstudio.com"
	entry  HostEntry
}

// HostTable maps hostnames to SCM providers. Built-in SaaS entries are fixed;
// operator-configured entries can be added in a new HostTable via NewHostTable.
type HostTable struct {
	entries   []HostEntry
	exact     map[string]HostEntry
	webExact  map[string]HostEntry
	wildcards []wildcardHost
	webWild   []wildcardHost
}

// NewHostTable builds a HostTable from the provided entries.
func NewHostTable(entries ...HostEntry) *HostTable {
	t := &HostTable{
		entries:  make([]HostEntry, 0, len(entries)),
		exact:    make(map[string]HostEntry, len(entries)*3),
		webExact: make(map[string]HostEntry, len(entries)),
	}
	for _, raw := range entries {
		e := HostEntry{
			Provider:       raw.Provider,
			WebHost:        strings.ToLower(strings.TrimSpace(raw.WebHost)),
			WebHostAliases: normalizeHostList(raw.WebHostAliases),
			GitHosts:       normalizeHostList(raw.GitHosts),
			APIHosts:       normalizeHostList(raw.APIHosts),
		}
		t.entries = append(t.entries, e)
		if e.WebHost != "" {
			t.addHost(e.WebHost, e, true)
		}
		for _, h := range e.WebHostAliases {
			t.addHost(h, e, true)
		}
		for _, h := range e.GitHosts {
			t.addHost(h, e, false)
		}
		for _, h := range e.APIHosts {
			t.addHost(h, e, false)
		}
	}
	return t
}

func normalizeHostList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, h := range in {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}

func (t *HostTable) addHost(pattern string, e HostEntry, isWeb bool) {
	if strings.HasPrefix(pattern, "*.") && len(pattern) > 2 {
		w := wildcardHost{suffix: pattern[1:], entry: e}
		if !slices.ContainsFunc(t.wildcards, func(x wildcardHost) bool { return x.suffix == w.suffix }) {
			t.wildcards = append(t.wildcards, w)
		}
		if isWeb && !slices.ContainsFunc(t.webWild, func(x wildcardHost) bool { return x.suffix == w.suffix }) {
			t.webWild = append(t.webWild, w)
		}
		return
	}
	if _, exists := t.exact[pattern]; !exists {
		t.exact[pattern] = e
	}
	if isWeb {
		if _, exists := t.webExact[pattern]; !exists {
			t.webExact[pattern] = e
		}
	}
}

var defaultHostTable = NewHostTable(
	HostEntry{
		Provider: GitHub,
		WebHost:  "github.com",
		GitHosts: []string{"github.com", "ssh.github.com"},
		APIHosts: []string{"api.github.com", "github.com", "codeload.github.com", "raw.githubusercontent.com"},
	},
	HostEntry{
		Provider: GitLab,
		WebHost:  "gitlab.com",
		GitHosts: []string{"gitlab.com", "altssh.gitlab.com"},
		APIHosts: []string{"gitlab.com"},
	},
	HostEntry{
		Provider:       AzureDevOps,
		WebHost:        "dev.azure.com",
		WebHostAliases: []string{"*.visualstudio.com"},
		GitHosts:       []string{"dev.azure.com", "ssh.dev.azure.com", "*.visualstudio.com", "vs-ssh.visualstudio.com"},
		APIHosts:       []string{"dev.azure.com", "*.visualstudio.com"},
	},
	HostEntry{
		Provider: Bitbucket,
		WebHost:  "bitbucket.org",
		GitHosts: []string{"bitbucket.org", "altssh.bitbucket.org"},
		APIHosts: []string{"api.bitbucket.org", "bitbucket.org"},
	},
)

// DefaultHostTable returns the built-in SaaS HostTable (github.com, gitlab.com,
// dev.azure.com / *.visualstudio.com, bitbucket.org).
func DefaultHostTable() *HostTable {
	return defaultHostTable
}

// Entries returns a copy of all HostEntries in t. If t is nil, it uses
// DefaultHostTable().
func (t *HostTable) Entries() []HostEntry {
	if t == nil {
		t = defaultHostTable
	}
	out := make([]HostEntry, len(t.entries))
	for i, e := range t.entries {
		out[i] = cloneHostEntry(e)
	}
	return out
}

// Lookup resolves any known web, git, or API host to its HostEntry.
// If t is nil, DefaultHostTable() is used.
func (t *HostTable) Lookup(host string) (HostEntry, bool) {
	if t == nil {
		t = defaultHostTable
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return HostEntry{}, false
	}
	if e, ok := t.exact[h]; ok {
		return cloneHostEntry(e), true
	}
	for _, w := range t.wildcards {
		if matchSingleLabelWildcard(h, w.suffix) {
			return cloneHostEntry(w.entry), true
		}
	}
	return HostEntry{}, false
}

// LookupWebHost resolves a web hostname (matching entry.WebHost) to its
// HostEntry. If t is nil, DefaultHostTable() is used.
func (t *HostTable) LookupWebHost(host string) (HostEntry, bool) {
	if t == nil {
		t = defaultHostTable
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return HostEntry{}, false
	}
	if e, ok := t.webExact[h]; ok {
		return cloneHostEntry(e), true
	}
	// Do not let a wildcard web alias (such as *.visualstudio.com) match an
	// exact non-web host (such as vs-ssh.visualstudio.com).
	if _, isExactNonWeb := t.exact[h]; isExactNonWeb {
		return HostEntry{}, false
	}
	for _, w := range t.webWild {
		if matchSingleLabelWildcard(h, w.suffix) {
			return cloneHostEntry(w.entry), true
		}
	}
	return HostEntry{}, false
}

func cloneHostEntry(e HostEntry) HostEntry {
	e.WebHostAliases = slices.Clone(e.WebHostAliases)
	e.GitHosts = slices.Clone(e.GitHosts)
	e.APIHosts = slices.Clone(e.APIHosts)
	return e
}

// matchSingleLabelWildcard checks that host ends with suffix (e.g. ".visualstudio.com")
// and has a single non-empty DNS label before the suffix.
func matchSingleLabelWildcard(host, suffix string) bool {
	if !strings.HasSuffix(host, suffix) || len(host) <= len(suffix) {
		return false
	}
	label := host[:len(host)-len(suffix)]
	if label == "" || strings.ContainsAny(label, "./:@ \t\r\n") {
		return false
	}
	return true
}
