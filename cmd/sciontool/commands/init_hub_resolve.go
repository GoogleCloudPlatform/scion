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

package commands

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// hubResolveTimeout bounds the startup DNS lookup for the configured Hub host.
const hubResolveTimeout = 5 * time.Second

// lookupHubHost resolves a Hub hostname. Replaced in unit tests for
// deterministic DNS checks without network access.
var lookupHubHost = func(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}

// checkHubHostResolvable verifies that hubURL names a valid host and, when
// that host is not an IP literal, that it resolves through the container's
// resolver. Returns a concise, secret-free error suitable for agent-info.json
// and container logs when resolution fails.
func checkHubHostResolvable(ctx context.Context, hubURL string) error {
	u, err := url.Parse(strings.TrimSpace(hubURL))
	if err != nil || u.Hostname() == "" {
		return errors.New("agent cannot resolve hub address: invalid hub endpoint URL")
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil {
		return nil
	}
	addrs, err := lookupHubHost(ctx, host)
	if err != nil {
		reason := err.Error()
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.Err != "" {
			reason = dnsErr.Err
		}
		return fmt.Errorf("agent cannot resolve hub address %q: %s", host, reason)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("agent cannot resolve hub address %q: no addresses returned", host)
	}
	return nil
}
