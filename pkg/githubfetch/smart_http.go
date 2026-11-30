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

package githubfetch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
)

const (
	// SmartHTTPInfoRefsMaxBytes caps the git smart-HTTP info/refs response
	// body at 4 MiB. Larger responses fall back to the GitHub REST API.
	SmartHTTPInfoRefsMaxBytes int64 = 4 << 20

	smartHTTPExpectedContentType = "application/x-git-upload-pack-advertisement"
	smartHTTPServiceHeader       = "# service=git-upload-pack"

	// smartHTTPMaxPktLineLen is git's LARGE_PACKET_MAX (65520 bytes, 0xfff0).
	smartHTTPMaxPktLineLen   = 0xfff0
	smartHTTPMaxPktLines     = 100000
	smartHTTPMaxRefs         = 50000
	smartHTTPMaxRefNameBytes = 4096

	smartHTTPZeroSHA = "0000000000000000000000000000000000000000"
)

var (
	errSmartHTTPMalformed   = errors.New("malformed smart-HTTP info/refs response")
	errSmartHTTPOversize    = errors.New("smart-HTTP info/refs response exceeds size limit")
	errSmartHTTPTooManyRefs = errors.New("smart-HTTP info/refs response exceeds ref limit")
)

type smartHTTPAdvertisement struct {
	headSHA    string
	headSymref string
	heads      map[string]string
	tags       map[string]string
	peeledTags map[string]string
}

// maxByteReader bounds total bytes read from r to limit, returning
// errSmartHTTPOversize as soon as more than limit bytes are observed.
type maxByteReader struct {
	r     io.Reader
	limit int64
	read  int64
}

func (m *maxByteReader) Read(p []byte) (int, error) {
	if m.read > m.limit {
		return 0, errSmartHTTPOversize
	}
	rem := m.limit - m.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := m.r.Read(p)
	m.read += int64(n)
	if m.read > m.limit {
		return 0, errSmartHTTPOversize
	}
	return n, err
}

func parseHex4(b [4]byte) (int, bool) {
	var v int
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= int(c - '0')
		case c >= 'a' && c <= 'f':
			v |= int(c-'a') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

func isValidSmartHTTPRefName(name string) bool {
	if name == "" || len(name) > smartHTTPMaxRefNameBytes {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func readPktLine(r io.Reader, buf *[]byte) (line []byte, flush bool, eof bool, err error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, false, true, nil
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, false, false, errSmartHTTPMalformed
		}
		return nil, false, false, err
	}
	pktLen, ok := parseHex4(lenBuf)
	if !ok {
		return nil, false, false, errSmartHTTPMalformed
	}
	if pktLen == 0 {
		return nil, true, false, nil
	}
	// Minimum valid non-empty data pkt-line is 5 bytes (4-byte header + >=1 byte).
	if pktLen <= 4 || pktLen > smartHTTPMaxPktLineLen {
		return nil, false, false, errSmartHTTPMalformed
	}
	payloadLen := pktLen - 4
	if cap(*buf) < payloadLen {
		*buf = make([]byte, payloadLen)
	}
	payload := (*buf)[:payloadLen]
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, false, false, errSmartHTTPMalformed
		}
		return nil, false, false, err
	}
	return payload, false, false, nil
}

// parseSmartHTTPInfoRefs parses a git smart-HTTP v1 git-upload-pack ref
// advertisement with strict byte, pkt-line, and ref-count bounds. Error
// messages never echo response body bytes.
func parseSmartHTTPInfoRefs(r io.Reader, maxBytes int64) (*smartHTTPAdvertisement, error) {
	if maxBytes <= 0 {
		maxBytes = SmartHTTPInfoRefsMaxBytes
	}
	lr := &maxByteReader{r: r, limit: maxBytes}
	var buf []byte
	pktLines := 0

	// 1. Service header pkt-line ("# service=git-upload-pack\n") followed by
	//    optional '#' comments and the first flush-pkt ("0000").
	line, flush, eof, err := readPktLine(lr, &buf)
	if err != nil {
		return nil, err
	}
	if eof || flush {
		return nil, errSmartHTTPMalformed
	}
	pktLines++
	if strings.TrimSuffix(string(line), "\n") != smartHTTPServiceHeader {
		return nil, errSmartHTTPMalformed
	}
	for {
		if pktLines >= smartHTTPMaxPktLines {
			return nil, errSmartHTTPTooManyRefs
		}
		line, flush, eof, err = readPktLine(lr, &buf)
		if err != nil {
			return nil, err
		}
		if eof {
			return nil, errSmartHTTPMalformed
		}
		if flush {
			break
		}
		pktLines++
		if len(line) == 0 || line[0] != '#' {
			return nil, errSmartHTTPMalformed
		}
	}

	// 2. Ref advertisement lines terminated by a flush-pkt ("0000").
	adv := &smartHTTPAdvertisement{
		heads:      make(map[string]string),
		tags:       make(map[string]string),
		peeledTags: make(map[string]string),
	}
	firstRefLine := true
	for {
		if pktLines >= smartHTTPMaxPktLines {
			return nil, errSmartHTTPTooManyRefs
		}
		line, flush, eof, err = readPktLine(lr, &buf)
		if err != nil {
			return nil, err
		}
		if flush {
			break
		}
		if eof {
			// Truncated stream without terminating flush-pkt; reject so we
			// never disambiguate against an incomplete ref set.
			return nil, errSmartHTTPMalformed
		}
		pktLines++

		raw := strings.TrimSuffix(string(line), "\n")
		var refPart string
		if firstRefLine {
			firstRefLine = false
			var capsPart string
			var hasNul bool
			refPart, capsPart, hasNul = strings.Cut(raw, "\x00")
			if hasNul {
				for _, tok := range strings.Fields(capsPart) {
					if target, ok := strings.CutPrefix(tok, "symref=HEAD:refs/heads/"); ok && isValidSmartHTTPRefName(target) {
						if adv.headSymref == "" {
							adv.headSymref = target
						}
					}
				}
			}
		} else {
			if strings.ContainsRune(raw, '\x00') {
				return nil, errSmartHTTPMalformed
			}
			refPart = raw
		}

		sha, refName, ok := strings.Cut(refPart, " ")
		if !ok || !IsFullCommitSHA(sha) || !isValidSmartHTTPRefName(refName) {
			return nil, errSmartHTTPMalformed
		}
		// Empty repository sentinel ("0000...0000 capabilities^{}").
		if sha == smartHTTPZeroSHA && refName == "capabilities^{}" {
			continue
		}

		switch {
		case refName == "HEAD":
			adv.headSHA = sha
		case strings.HasPrefix(refName, "refs/heads/"):
			name := strings.TrimPrefix(refName, "refs/heads/")
			if name == "" {
				return nil, errSmartHTTPMalformed
			}
			if _, exists := adv.heads[name]; !exists && len(adv.heads)+len(adv.tags) >= smartHTTPMaxRefs {
				return nil, errSmartHTTPTooManyRefs
			}
			adv.heads[name] = sha
		case strings.HasPrefix(refName, "refs/tags/"):
			rawTag := strings.TrimPrefix(refName, "refs/tags/")
			if base, peeled := strings.CutSuffix(rawTag, "^{}"); peeled {
				if base != "" {
					if _, exists := adv.tags[base]; exists {
						adv.peeledTags[base] = sha
					}
				}
			} else {
				if rawTag == "" {
					return nil, errSmartHTTPMalformed
				}
				if _, exists := adv.tags[rawTag]; !exists && len(adv.heads)+len(adv.tags) >= smartHTTPMaxRefs {
					return nil, errSmartHTTPTooManyRefs
				}
				adv.tags[rawTag] = sha
			}
		}
	}

	return adv, nil
}

func (a *smartHTTPAdvertisement) tagCommitSHA(name string) (string, bool) {
	sha, ok := a.tags[name]
	if !ok {
		return "", false
	}
	if peeled, ok := a.peeledTags[name]; ok && IsFullCommitSHA(peeled) {
		return peeled, true
	}
	return sha, true
}

func (a *smartHTTPAdvertisement) resolve(s Source) (ResolvedRef, Source, bool) {
	// Multi-segment /tree/<rest>: longest matching prefix in heads, then tags
	// (matches Client.disambiguateRef / git ls-remote --heads precedence).
	if len(s.RefAmbiguous) > 0 {
		for k := len(s.RefAmbiguous); k >= 1; k-- {
			candidate := strings.Join(s.RefAmbiguous[:k], "/")
			if sha, ok := a.heads[candidate]; ok {
				resolved := s
				resolved.Ref = candidate
				resolved.Path = strings.Join(s.RefAmbiguous[k:], "/")
				resolved.RefAmbiguous = nil
				return ResolvedRef{CommitSHA: sha, Ref: candidate, Kind: RefBranch}, resolved, true
			}
		}
		for k := len(s.RefAmbiguous); k >= 1; k-- {
			candidate := strings.Join(s.RefAmbiguous[:k], "/")
			if sha, ok := a.tagCommitSHA(candidate); ok {
				resolved := s
				resolved.Ref = candidate
				resolved.Path = strings.Join(s.RefAmbiguous[k:], "/")
				resolved.RefAmbiguous = nil
				return ResolvedRef{CommitSHA: sha, Ref: candidate, Kind: RefTag}, resolved, true
			}
		}
		return ResolvedRef{}, s, false
	}

	// Empty ref: resolve default branch from HEAD symref.
	if s.Ref == "" {
		if a.headSymref != "" {
			if sha, ok := a.heads[a.headSymref]; ok {
				resolved := s
				resolved.Ref = a.headSymref
				return ResolvedRef{CommitSHA: sha, Ref: a.headSymref, Kind: RefDefault}, resolved, true
			}
		}
		return ResolvedRef{}, s, false
	}

	// Unambiguous non-empty ref.
	if s.Ref == "HEAD" {
		if IsFullCommitSHA(a.headSHA) {
			return ResolvedRef{CommitSHA: a.headSHA, Ref: "HEAD", Kind: RefBranch}, s, true
		}
		return ResolvedRef{}, s, false
	}
	if name, ok := strings.CutPrefix(s.Ref, "refs/heads/"); ok {
		if sha, found := a.heads[name]; found {
			return ResolvedRef{CommitSHA: sha, Ref: s.Ref, Kind: RefBranch}, s, true
		}
		return ResolvedRef{}, s, false
	}
	if name, ok := strings.CutPrefix(s.Ref, "refs/tags/"); ok {
		if sha, found := a.tagCommitSHA(name); found {
			return ResolvedRef{CommitSHA: sha, Ref: s.Ref, Kind: RefTag}, s, true
		}
		return ResolvedRef{}, s, false
	}
	// Heads precede tags to match GitHub's REST GET /repos/{o}/{r}/commits/{ref}
	// resolution order (and Client.disambiguateRef).
	if sha, ok := a.heads[s.Ref]; ok {
		return ResolvedRef{CommitSHA: sha, Ref: s.Ref, Kind: RefBranch}, s, true
	}
	if sha, ok := a.tagCommitSHA(s.Ref); ok {
		return ResolvedRef{CommitSHA: sha, Ref: s.Ref, Kind: RefTag}, s, true
	}
	return ResolvedRef{}, s, false
}

// tryResolveRefSmartHTTP attempts anonymous ref resolution via git smart-HTTP
// info/refs over the client's Doer without sending any Authorization header or
// spending GitHub REST API quota. Any error, oversize response, malformed
// payload, or unadvertised ref returns ok=false so the caller falls back to
// the REST API path. Response bodies are never logged.
func (c *Client) tryResolveRefSmartHTTP(ctx context.Context, s Source) (ResolvedRef, Source, bool) {
	if c.doer == nil {
		return ResolvedRef{}, s, false
	}
	u := c.endpoint.InfoRefsURL(s)
	if u == "" {
		return ResolvedRef{}, s, false
	}
	// Never attach Authorization: this path is strictly anonymous.
	req := Request{
		URL:      u,
		Header:   http.Header{"Accept": {smartHTTPExpectedContentType}},
		MaxBytes: SmartHTTPInfoRefsMaxBytes,
	}
	resp, err := c.doer.Open(ctx, req)
	if err != nil {
		slog.DebugContext(ctx, "githubfetch: smart-HTTP info/refs failed; falling back to REST",
			"repo", s.RepoSlug(),
			"reason", "transport_error")
		return ResolvedRef{}, s, false
	}
	if resp == nil || resp.Body == nil {
		return ResolvedRef{}, s, false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.Status != http.StatusOK {
		slog.DebugContext(ctx, "githubfetch: smart-HTTP info/refs non-200; falling back to REST",
			"repo", s.RepoSlug(),
			"status", resp.Status)
		return ResolvedRef{}, s, false
	}

	ct := ""
	if resp.Header != nil {
		ct = resp.Header.Get("Content-Type")
	}
	mediaType, _, mimeErr := mime.ParseMediaType(ct)
	if mimeErr != nil || mediaType != smartHTTPExpectedContentType {
		slog.DebugContext(ctx, "githubfetch: smart-HTTP info/refs unexpected content-type; falling back to REST",
			"repo", s.RepoSlug())
		return ResolvedRef{}, s, false
	}

	adv, err := parseSmartHTTPInfoRefs(resp.Body, SmartHTTPInfoRefsMaxBytes)
	if err != nil {
		reason := "read_error"
		switch {
		case errors.Is(err, errSmartHTTPOversize):
			reason = "oversize"
		case errors.Is(err, errSmartHTTPTooManyRefs):
			reason = "too_many_refs"
		case errors.Is(err, errSmartHTTPMalformed):
			reason = "malformed"
		}
		slog.DebugContext(ctx, "githubfetch: smart-HTTP info/refs parse failed; falling back to REST",
			"repo", s.RepoSlug(),
			"reason", reason)
		return ResolvedRef{}, s, false
	}

	return adv.resolve(s)
}
