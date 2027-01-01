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

package jira

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

// DefaultSampleSiteHost is the site host used in embedded golden Jira webhook
// samples when source.Instance.Config does not specify a custom SiteHost.
const DefaultSampleSiteHost = "acme.atlassian.net"

const (
	syntheticDeliveryID = "dry-run"
	payloadFileSuffix   = ".payload.json"
)

// Content-free sentinel errors returned by JiraTester.Samples and
// JiraTester.Synthesize. Kept local to pkg/hub/trigger/jira so pkg/hub/trigger
// and pkg/hub/trigger/jira remain mutually unimported.
var (
	// ErrInvalidTesterConfig is returned when source.Instance.Config is non-nil
	// and does not hold a TesterConfig or *TesterConfig.
	ErrInvalidTesterConfig = errors.New("jira trigger: invalid tester instance config")
	// ErrUnknownSample is returned when Synthesize is called with a sample name
	// that does not match any supported Jira sample.
	ErrUnknownSample = errors.New("jira trigger: unknown sample")
	// ErrPayloadTooLarge is returned when a synthetic sample payload exceeds the
	// maximum allowed raw byte length before JSON decoding.
	ErrPayloadTooLarge = errors.New("jira trigger: sample payload exceeds maximum size")
)

//go:embed testdata/*.payload.json
var goldenPayloadsFS embed.FS

// TesterConfig carries optional Jira site metadata supplied via
// source.Instance.Config when invoking JiraTester.Samples or
// JiraTester.Synthesize.
type TesterConfig struct {
	// SiteHost is the configured Jira Cloud site host or https URL
	// (e.g. "acme.atlassian.net" or "https://acme.atlassian.net").
	// When empty, JiraTester defaults to DefaultSampleSiteHost.
	SiteHost string
	// CloudID is the configured Jira Cloud site UUID. When empty, JiraTester
	// falls back to source.Instance.ID.
	CloudID string
}

// JiraTester implements source.Tester for Jira Cloud webhook triggers using the
// embedded golden fixtures under testdata/*.payload.json for dry-run sample
// generation and synthesis. Live test delivery is never supported (Live always
// returns false) because Jira Cloud admin webhooks are outbound from Atlassian.
//
// JiraTester is side-effect-free: it never touches storage or the network.
type JiraTester struct {
	// Now optionally overrides the reference clock used for sample timestamps
	// and freshness validation. When nil, time.Now is used.
	Now func() time.Time
}

var (
	_ source.Tester = JiraTester{}
	_ source.Tester = (*JiraTester)(nil)
)

type jiraSampleDef struct {
	name    string
	title   string
	payload []byte
}

var jiraSampleDefs = loadEmbeddedSampleDefs()

func loadEmbeddedSampleDefs() []jiraSampleDef {
	matches, err := fs.Glob(goldenPayloadsFS, "testdata/*"+payloadFileSuffix)
	if err != nil {
		panic(fmt.Sprintf("jira trigger: glob embedded golden payloads: %v", err))
	}
	sort.Strings(matches)

	defs := make([]jiraSampleDef, 0, len(matches))
	for _, p := range matches {
		raw, rErr := goldenPayloadsFS.ReadFile(p)
		if rErr != nil {
			panic(fmt.Sprintf("jira trigger: read embedded golden payload %q: %v", p, rErr))
		}
		stem := strings.TrimSuffix(path.Base(p), payloadFileSuffix)
		defs = append(defs, jiraSampleDef{
			name:    stem,
			title:   formatSampleTitle(stem),
			payload: raw,
		})
	}
	return defs
}

func formatSampleTitle(stem string) string {
	eventPart, variantPart, hasVariant := strings.Cut(stem, "__")
	title := titleWords(eventPart)
	if hasVariant && variantPart != "" {
		title += " (" + titleWords(variantPart) + ")"
	}
	return title
}

func titleWords(snake string) string {
	parts := strings.Split(snake, "_")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		switch strings.ToLower(p) {
		case "adf":
			out = append(out, "ADF")
		case "and":
			out = append(out, "and")
		default:
			out = append(out, strings.ToUpper(p[:1])+p[1:])
		}
	}
	return strings.Join(out, " ")
}

func (t JiraTester) now() time.Time {
	if t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

func resolveTesterConfig(inst source.Instance) (siteHost, cloudID string, maxBytes int, err error) {
	var cfg TesterConfig
	switch c := inst.Config.(type) {
	case nil:
	case TesterConfig:
		cfg = c
	case *TesterConfig:
		if c != nil {
			cfg = *c
		}
	default:
		return "", "", 0, ErrInvalidTesterConfig
	}

	rawHost := strings.TrimSpace(cfg.SiteHost)
	if rawHost == "" {
		siteHost = DefaultSampleSiteHost
	} else {
		siteHost = normalizeHost(rawHost)
		if siteHost == "" {
			return "", "", 0, ErrMissingExpectedSiteHost
		}
	}

	cloudID = strings.TrimSpace(cfg.CloudID)
	if cloudID == "" {
		cloudID = strings.TrimSpace(inst.ID)
	}

	maxBytes = DefaultMaxPayloadBytes
	if inst.MaxBodyBytes > 0 && inst.MaxBodyBytes < maxBytes {
		maxBytes = inst.MaxBodyBytes
	}

	return siteHost, cloudID, maxBytes, nil
}

func prepareSamplePayload(raw []byte, now time.Time, siteHost string) (json.RawMessage, error) {
	root, err := decodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	root["timestamp"] = now.UTC().UnixMilli()

	if siteHost != "" && !strings.EqualFold(siteHost, DefaultSampleSiteHost) {
		if issueMap, ok := root["issue"].(map[string]any); ok && issueMap != nil {
			if selfRaw, ok := issueMap["self"].(string); ok && selfRaw != "" {
				if u, uErr := url.Parse(selfRaw); uErr == nil && u.Scheme == "https" && u.Host != "" {
					u.Host = siteHost
					issueMap["self"] = u.String()
				}
			}
		}
	}

	encoded, err := marshalCompactJSON(root)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(encoded), nil
}

func syntheticNormalizeOptions(now time.Time, siteHost, cloudID string, maxBytes int) Options {
	return Options{
		Now:              now,
		ExpectedSiteHost: siteHost,
		CloudID:          cloudID,
		DeliveryID:       syntheticDeliveryID,
		Headers: map[string]string{
			HeaderWebhookIdentifier: syntheticDeliveryID,
		},
		MaxPayloadBytes: maxBytes,
	}
}

// Samples returns the editable golden Jira sample events for inst, built from
// testdata/*.payload.json and normalized through Normalize so Type and Subject
// reflect what live ingress derives.
func (t JiraTester) Samples(ctx context.Context, inst source.Instance) ([]source.Sample, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	siteHost, cloudID, maxBytes, err := resolveTesterConfig(inst)
	if err != nil {
		return nil, err
	}
	now := t.now()
	opts := syntheticNormalizeOptions(now, siteHost, cloudID, maxBytes)

	out := make([]source.Sample, 0, len(jiraSampleDefs))
	for _, def := range jiraSampleDefs {
		payload, err := prepareSamplePayload(def.payload, now, siteHost)
		if err != nil {
			return nil, fmt.Errorf("jira trigger: prepare sample %q: %w", def.name, err)
		}
		res, err := Normalize(payload, opts)
		if err != nil {
			return nil, fmt.Errorf("jira trigger: normalize sample %q: %w", def.name, err)
		}
		if !res.Handled {
			return nil, fmt.Errorf("jira trigger: sample %q ignored (%s)", def.name, res.IgnoredReason)
		}
		out = append(out, source.Sample{
			Name:    def.name,
			Title:   def.title,
			Type:    res.Event.Type,
			Subject: res.Event.Subject,
			Payload: payload,
		})
	}
	return out, nil
}

// Synthesize builds a normalized dry-run FireEvent from a (possibly edited)
// Jira sample using Normalize without persisting or enqueuing anything.
func (t JiraTester) Synthesize(ctx context.Context, inst source.Instance, s source.Sample) (*hubfire.FireEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	siteHost, cloudID, maxBytes, err := resolveTesterConfig(inst)
	if err != nil {
		return nil, err
	}
	now := t.now()

	var matchedDef *jiraSampleDef
	if name := strings.TrimSpace(s.Name); name != "" {
		for i := range jiraSampleDefs {
			if jiraSampleDefs[i].name == name {
				matchedDef = &jiraSampleDefs[i]
				break
			}
		}
		if matchedDef == nil {
			return nil, fmt.Errorf("%w: %q", ErrUnknownSample, name)
		}
	} else if len(bytes.TrimSpace(s.Payload)) == 0 && len(jiraSampleDefs) > 0 {
		matchedDef = &jiraSampleDefs[0]
	}

	body := bytes.TrimSpace(s.Payload)
	if len(body) == 0 && matchedDef != nil {
		prepared, err := prepareSamplePayload(matchedDef.payload, now, siteHost)
		if err != nil {
			return nil, err
		}
		body = prepared
	}

	// Enforce raw body ceiling BEFORE any JSON parse.
	if len(body) > maxBytes {
		return nil, ErrPayloadTooLarge
	}

	res, err := Normalize(body, syntheticNormalizeOptions(now, siteHost, cloudID, maxBytes))
	if err != nil {
		return nil, err
	}
	if !res.Handled {
		switch res.IgnoredReason {
		case IgnoreReasonSiteMismatch:
			return nil, ErrSiteMismatch
		case IgnoreReasonUnsupportedEvent:
			return nil, ErrUnsupportedEvent
		default:
			return nil, source.ErrSkip{Reason: res.IgnoredReason}
		}
	}

	// Synthetic events carry no persisted ID or receivedAt timestamp.
	return &hubfire.FireEvent{
		ID:           "",
		ProjectID:    inst.ProjectID,
		SourceKind:   res.Event.SourceKind,
		SourceID:     res.Event.SourceID,
		Type:         res.Event.Type,
		Subject:      res.Event.Subject,
		OccurredAt:   res.Event.OccurredAt,
		ReceivedAt:   time.Time{},
		Attributes:   res.Event.Attributes,
		Lists:        res.Event.Lists,
		Payload:      res.Event.Payload,
		PayloadBytes: res.Event.PayloadBytes,
	}, nil
}

// Live reports whether live test delivery is supported for inst.
// Jira Cloud admin webhooks are outbound from Atlassian, so live test delivery
// is not supported and Live always returns false.
func (JiraTester) Live(_ source.Instance) bool {
	return false
}
