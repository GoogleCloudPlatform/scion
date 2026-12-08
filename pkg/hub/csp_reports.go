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
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/GoogleCloudPlatform/scion/pkg/cspreport"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// ---------------------------------------------------------------------------
// Browser policy reports: POST /api/v1/csp-reports.
//
// The route needs no sign-in: browsers send reports on their own. The
// handler (pkg/cspreport) only logs: each report becomes one csp_violation
// record on the hub.csp-reports logger, and nothing is persisted in
// application storage. The report's sample is logged only with
// server.hub.csp_report_raw_samples (off by default). Repeats of one
// violation are collapsed into one record per cspReportDedupeInterval and
// answered with 204; a csp_violation_repeats record then counts them and
// shows the latest (cspreport.Dedupe).
//
// A per-client read ceiling, checked before a request is read, bounds the
// work one client can cause; a request past it is answered 204 unread.
// Token buckets built on ipRateLimiter (ip_ratelimit.go) and trustedClientIP
// (client_ip.go) bound the log volume: one per client charged once per request
// that holds a report to log (a request of repeats only is not charged) or that
// cannot be read, and a fair-share hub-wide record budget charged per record
// written (a per-client share before a shared remainder, capped by a hub-wide
// total ceiling so one or two heavy clients cannot starve light clients). A
// refused report is answered 204 like any other, since a browser cannot act on
// a refusal; refusals are counted (cspreport.Handler.Counts) and summarized in
// at most one csp_violation_refused record a minute.
// ---------------------------------------------------------------------------

const (
	// cspReportRatePerSecond and cspReportBurst are the per-client-IP
	// budget, in requests that hold a report to log. Some browsers send
	// each report as its own request, so one page load can send dozens at
	// once; the burst lets one page load's reports fit.
	cspReportRatePerSecond = 0.5
	cspReportBurst         = 60

	// cspReportReadRatePerSecond and cspReportReadBurst are the per-client
	// read ceiling, in requests: a request past it is answered 204 without
	// being read. It is far above what a page sends (the burst covers
	// several page loads at once, and the rate covers one page that sends
	// a report on every render), so it bounds the work one client can
	// cause without losing the repeat counts of a busy page.
	cspReportReadRatePerSecond = 20.0
	cspReportReadBurst         = 200

	// cspReportGlobalRatePerSecond and cspReportGlobalBurst cap the
	// records the hub as a whole writes (every record, the dropped-count
	// record included, takes one token).
	cspReportGlobalRatePerSecond = 10.0
	cspReportGlobalBurst         = 100

	// cspReportRecordShareRatePerSecond and cspReportRecordShareBurst are
	// each client's reserved share of the hub-wide record budget before it
	// draws from the shared remainder. Two heavy clients exhausting their
	// shares and the shared remainder still leave headroom in the hub-wide
	// budget for light clients' shares.
	cspReportRecordShareRatePerSecond = 1.0
	cspReportRecordShareBurst         = 10

	// cspReportSharedRecordRatePerSecond and cspReportSharedRecordBurst are
	// the shared remainder of the hub-wide record budget, drawn after a
	// client uses its per-client share. Kept below the hub-wide cap so a
	// small number of heavy clients cannot exhaust the hub-wide budget.
	cspReportSharedRecordRatePerSecond = 6.0
	cspReportSharedRecordBurst         = 60

	// cspReportRecordShareMaxAge is how long an idle per-client record
	// share entry is kept before cleanup evicts it. It exceeds the share
	// bucket's full refill time (10s) so active limits are never reset early.
	cspReportRecordShareMaxAge = time.Minute

	// cspReportGlobalKey is the single bucket key of the hub-wide limiters.
	cspReportGlobalKey = "*"

	// cspReportDedupeInterval and cspReportDedupeMaxKeys are the
	// cspreport.Dedupe settings: each distinct violation is logged at most
	// once per interval, and at most this many are tracked.
	cspReportDedupeInterval = 10 * time.Minute
	cspReportDedupeMaxKeys  = 512
)

// cspReportLimiter is the per-client-IP and fair-share hub-wide limit of the
// report endpoint.
type cspReportLimiter struct {
	read         *ipRateLimiter
	perIP        *ipRateLimiter
	recordMu     sync.Mutex
	recordShare  *ipRateLimiter
	recordShared *ipRateLimiter
	global       *ipRateLimiter
	trustedNets  []*net.IPNet
}

// newCSPReportLimiter builds the limiter. trustedProxies is parsed once,
// as newRequestIPRateLimiter does.
func newCSPReportLimiter(trustedProxies []string) *cspReportLimiter {
	recordShare := newIPRateLimiter(cspReportRecordShareRatePerSecond, cspReportRecordShareBurst)
	recordShare.overflowRate = cspReportRecordShareRatePerSecond
	recordShare.overflowBurst = cspReportRecordShareBurst
	recordShare.maxAge = cspReportRecordShareMaxAge
	return &cspReportLimiter{
		read:         newIPRateLimiter(cspReportReadRatePerSecond, cspReportReadBurst),
		perIP:        newIPRateLimiter(cspReportRatePerSecond, cspReportBurst),
		recordShare:  recordShare,
		recordShared: newIPRateLimiter(cspReportSharedRecordRatePerSecond, cspReportSharedRecordBurst),
		global:       newIPRateLimiter(cspReportGlobalRatePerSecond, cspReportGlobalBurst),
		trustedNets:  parseTrustedProxies(trustedProxies),
	}
}

// AllowRead reports whether r's client is within its read ceiling.
func (l *cspReportLimiter) AllowRead(r *http.Request) bool {
	ok, _ := l.read.Allow(trustedClientIP(r, l.trustedNets))
	return ok
}

// Allow reports whether r's client is within its per-request budget.
func (l *cspReportLimiter) Allow(r *http.Request) bool {
	ok, _ := l.perIP.Allow(trustedClientIP(r, l.trustedNets))
	return ok
}

// AllowRecord takes one token of the hub-wide record budget without client
// attribution.
func (l *cspReportLimiter) AllowRecord() bool {
	l.recordMu.Lock()
	defer l.recordMu.Unlock()
	ok, _ := l.global.Allow(cspReportGlobalKey)
	return ok
}

// AllowRecordFor takes one token of the fair-share hub-wide record budget for
// r's trusted client identity. Each client draws from its per-client share
// first and then from the shared remainder, while total records across all
// clients never exceed the hub-wide budget.
func (l *cspReportLimiter) AllowRecordFor(r *http.Request) bool {
	clientIP := trustedClientIP(r, l.trustedNets)
	l.recordMu.Lock()
	defer l.recordMu.Unlock()

	// Check the hub-wide ceiling first so requests rejected by a full hub-wide
	// budget neither consume per-client/shared tokens nor insert new entries
	// into the bounded per-client table.
	if blocked, _ := l.global.CheckBlocked(cspReportGlobalKey); blocked {
		return false
	}
	if ok, _ := l.recordShare.Allow(clientIP); !ok {
		if ok, _ := l.recordShared.Allow(cspReportGlobalKey); !ok {
			return false
		}
	}
	ok, _ := l.global.Allow(cspReportGlobalKey)
	return ok
}

// StartCleanup evicts stale per-IP buckets until ctx is cancelled so idle
// entries do not linger in the bounded bucket maps.
func (l *cspReportLimiter) StartCleanup(ctx context.Context) {
	l.read.StartCleanup(ctx)
	l.perIP.StartCleanup(ctx)
	l.recordShare.StartCleanup(ctx)
}

// newCSPReportHandler returns the report endpoint with its limiter.
// rawSamples (server.hub.csp_report_raw_samples, off by default) adds each
// report's sample to its record.
func newCSPReportHandler(limiter *cspReportLimiter, rawSamples bool) *cspreport.Handler {
	return &cspreport.Handler{
		AllowRead:      limiter.AllowRead,
		Allow:          limiter.Allow,
		AllowRecordFor: limiter.AllowRecordFor,
		Dedupe:         cspreport.NewDedupe(cspReportDedupeInterval, cspReportDedupeMaxKeys),
		Log:            logging.Subsystem("hub.csp-reports"),
		RawSamples:     rawSamples,
	}
}

// RegisterCSPReportMetrics exports the report endpoint's running totals
// (cspreport.Handler.Counts) as three OTel counters, read at each
// collection: scion.hub.csp_reports.refused_requests,
// scion.hub.csp_reports.refused_reports and scion.hub.csp_reports.collapsed.
// They carry no attributes. A Server built without New has no report
// endpoint and registers nothing.
func (s *Server) RegisterCSPReportMetrics(mp metric.MeterProvider) error {
	if mp == nil {
		return errors.New("otel csp report metrics: nil MeterProvider")
	}
	h := s.cspReports
	if h == nil {
		return nil
	}
	meter := mp.Meter(instrumentationScope)
	refusedRequests, err := meter.Int64ObservableCounter("scion.hub.csp_reports.refused_requests",
		metric.WithUnit("{request}"),
		metric.WithDescription("Browser policy report requests refused before their reports were read"))
	if err != nil {
		return err
	}
	refusedReports, err := meter.Int64ObservableCounter("scion.hub.csp_reports.refused_reports",
		metric.WithUnit("{report}"),
		metric.WithDescription("Browser policy reports refused by the per-client or the hub-wide budget"))
	if err != nil {
		return err
	}
	collapsed, err := meter.Int64ObservableCounter("scion.hub.csp_reports.collapsed",
		metric.WithUnit("{report}"),
		metric.WithDescription("Browser policy reports collapsed as repeats"))
	if err != nil {
		return err
	}
	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		c := h.Counts()
		o.ObserveInt64(refusedRequests, c.RefusedRequests)
		o.ObserveInt64(refusedReports, c.RefusedReports)
		o.ObserveInt64(collapsed, c.Collapsed)
		return nil
	}, refusedRequests, refusedReports, collapsed)
	return err
}

// handleCSPReport handles POST /api/v1/csp-reports. A Server built without
// New has no handler and answers 404.
func (s *Server) handleCSPReport(w http.ResponseWriter, r *http.Request) {
	if s.cspReports == nil {
		http.NotFound(w, r)
		return
	}
	s.cspReports.ServeHTTP(w, r)
}
