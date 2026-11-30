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

package scmfetch

import (
	"errors"
	"net/url"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

var (
	// ErrUnknownHost is wrapped in a KindInvalidSource *Error when Registry.ForURL
	// encounters a URL whose host is not in the Registry's HostTable.
	ErrUnknownHost = errors.New("scmfetch: unknown SCM host")

	// ErrProviderNotRegistered is wrapped in a KindInvalidSource *Error when
	// Registry.ForURL resolves a host to a known provider with no registered Fetcher.
	ErrProviderNotRegistered = errors.New("scmfetch: provider not registered")
)

// Registry dispatches SCM web URLs to the registered Fetcher for the URL's
// provider via an scm.HostTable. It is safe for concurrent use.
type Registry struct {
	mu       sync.RWMutex
	hosts    *scm.HostTable
	fetchers map[scm.Provider]Fetcher
}

// NewRegistry returns a Registry using hosts (or scm.DefaultHostTable() if nil).
func NewRegistry(hosts *scm.HostTable) *Registry {
	if hosts == nil {
		hosts = scm.DefaultHostTable()
	}
	return &Registry{
		hosts:    hosts,
		fetchers: make(map[scm.Provider]Fetcher),
	}
}

// HostTable returns the Registry's HostTable (defaulting to scm.DefaultHostTable()).
func (r *Registry) HostTable() *scm.HostTable {
	if r == nil || r.hosts == nil {
		return scm.DefaultHostTable()
	}
	return r.hosts
}

// Register binds f to f.Provider(). A nil fetcher or one with an empty
// Provider() is ignored.
func (r *Registry) Register(f Fetcher) {
	if r == nil || f == nil || f.Provider() == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fetchers == nil {
		r.fetchers = make(map[scm.Provider]Fetcher)
	}
	r.fetchers[f.Provider()] = f
}

// Fetcher returns the Fetcher registered for provider p, if any.
func (r *Registry) Fetcher(p scm.Provider) (Fetcher, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.fetchers[p]
	return f, ok
}

// ForURL validates raw's scheme/host/port/userinfo, dispatches by the
// Registry's scm.HostTable web host to the registered Fetcher, and parses raw
// via Fetcher.ParseWebURL.
//
// Unknown hosts return a KindInvalidSource *Error wrapping ErrUnknownHost;
// known hosts whose provider has no registered Fetcher return a
// KindInvalidSource *Error wrapping ErrProviderNotRegistered. Errors never
// echo raw URLs or credentials.
func (r *Registry) ForURL(raw string) (Fetcher, Source, error) {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" || u.Hostname() == "" {
		return nil, Source{}, &Error{Kind: KindInvalidSource, Hint: "unsupported SCM source URL"}
	}
	if u.User != nil {
		return nil, Source{}, &Error{Kind: KindInvalidSource, Hint: "source URL must not include a username or password"}
	}
	if u.Port() != "" && u.Port() != "443" {
		return nil, Source{}, &Error{Kind: KindInvalidSource, Hint: "unsupported SCM source URL"}
	}

	entry, ok := r.HostTable().LookupWebHost(u.Hostname())
	if !ok {
		return nil, Source{}, &Error{
			Kind: KindInvalidSource,
			Hint: "unsupported SCM host",
			Err:  ErrUnknownHost,
		}
	}

	f, ok := r.Fetcher(entry.Provider)
	if !ok {
		return nil, Source{}, &Error{
			Kind:     KindInvalidSource,
			Provider: entry.Provider,
			Hint:     "SCM provider is not registered",
			Err:      ErrProviderNotRegistered,
		}
	}

	src, err := f.ParseWebURL(raw)
	if err != nil {
		return nil, Source{}, err
	}
	return f, src, nil
}
