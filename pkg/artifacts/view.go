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

package artifacts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// HTML bundles (design D8). The web page shows an HTML entry in an iframe
// with sandbox="allow-scripts" and no allow-same-origin, so its scripts run
// in an opaque origin. Requests from such a frame carry no session, so the
// frame loads the bundle through a view URL:
//
//	/api/v1/artifacts/view/<capability>/<path>
//
// The capability is minted for a caller who may read the version (POST
// /api/v1/artifacts/{id}/versions/{seq}/view), names exactly one version of
// one artifact and expires after ViewTTL. It is a path segment, so the
// bundle's relative links (img/a.png, css/site.css) resolve under it. The
// view route accepts the capability alone and serves only files of that
// version; it never uses or grants anything based on a session.
//
// Every view response carries the policy viewCSP builds, whose sandbox
// directive puts the document in an opaque origin even when the URL is
// opened directly, and whose source lists let it load only files under its
// own view path.

const (
	// ViewTTL is how long a view capability is valid.
	ViewTTL = 30 * time.Minute

	// viewMaxSkew bounds how far beyond ViewTTL an expiry may lie. The
	// service never mints one; anything further out is refused.
	viewMaxSkew = time.Minute

	// viewSigDomain separates view capability signatures from any other
	// use of the key.
	viewSigDomain = "artifact-view"

	// viewLinkSigDomain separates the signatures of capabilities bound to
	// a share link from those of capabilities minted for a session, so
	// neither form can be turned into the other.
	viewLinkSigDomain = "artifact-view-link"

	// viewSigDomainV2 separates versioned capability signatures (session
	// and link-bound alike: the signed linkID field tells them apart) from
	// the legacy ones and from any other use of the key.
	viewSigDomainV2 = "artifact-view-v2"

	// viewCapabilityV2Prefix starts every versioned capability. A legacy
	// capability starts with a canonical artifact ID, never "v2".
	viewCapabilityV2Prefix = "v2."
)

// viewCSP returns the Content-Security-Policy of a view response under
// capability, whose sources are on sourceHost. Scripts and styles of the
// bundle run, in an opaque origin (sandbox without allow-same-origin);
// scripts, styles, images, fonts and media load only from this view's own
// path (inline scripts and styles and data: images and fonts are allowed);
// the document cannot connect, frame, embed, submit forms, open popups or
// navigate the page that frames it, and only the hub may frame it.
//
// sourceHost comes from configuration only, never from the request (security
// review condition 1): viewSourceHost picks the configured content host on a
// content-host request and the hub's configured public origin otherwise.
//
// The source is a host-source with a path: no scheme, so it takes the
// response's own, and a trailing '/', so it matches every file under the
// view. A sourceHost that is not a plain host[:port] (or is empty) yields
// no source at all, which blocks every load.
func viewCSP(sourceHost, capability string) string {
	src := "'none'"
	if validCSPHost(sourceHost) {
		src = sourceHost + RouteView + capability + "/"
	}
	return "sandbox allow-scripts; default-src 'none'; script-src " + src + " 'unsafe-inline'; " +
		"style-src " + src + " 'unsafe-inline'; img-src " + src + " data:; font-src " + src + " data:; media-src " + src + "; " +
		"connect-src 'none'; frame-src 'none'; worker-src 'none'; object-src 'none'; form-action 'none'; " +
		"base-uri 'none'; frame-ancestors 'self'"
}

// viewSourceHost returns the host the view CSP names, from configuration
// only: the content host when ContentHostGuard marked the request as a
// content-host request, otherwise the hub's configured public
// origin (Limits.PublicOrigin), or "" when neither can be named.
func (b backend) viewSourceHost(ctx context.Context) string {
	if h, ok := contentHostCSPHost(ctx); ok {
		return h
	}
	return hubCSPHost(b.currentLimits(ctx).PublicOrigin)
}

// validCSPHost accepts host[:port] made of letters, digits, '.' and '-',
// with a numeric port.
func validCSPHost(h string) bool {
	host, port, hasPort := strings.Cut(h, ":")
	if host == "" || len(h) > 260 {
		return false
	}
	for i := 0; i < len(host); i++ {
		if c := host[i]; !isASCIIAlnum(c) && c != '.' && c != '-' {
			return false
		}
	}
	if hasPort {
		if port == "" || len(port) > 5 {
			return false
		}
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return false
			}
		}
	}
	return true
}

// WarnHTMLRemoteImages is the publish warning, and the viewer notice, for
// an HTML entry that references absolute http(s) images.
const WarnHTMLRemoteImages = "Remote images are not loaded in HTML artifacts; include them in the bundle."

// ViewResponse answers a view capability request.
type ViewResponse struct {
	// URL is the hub-relative path of the entry under the view capability.
	URL string `json:"url"`
	// ViewURL is the absolute view URL on the hub's content host, present
	// only when server.hub.content_url is set and in effect. Built from
	// configuration alone, never from the request.
	ViewURL   string    `json:"viewUrl,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
	// RemoteImages is true when the entry references absolute http(s)
	// images, which the frame does not load.
	RemoteImages bool `json:"remoteImages,omitempty"`
}

// viewMAC signs a legacy (ID-less) capability. linkID is "" for a
// capability minted for a session and the link grant's id for one bound to
// a share link.
func viewMAC(key []byte, id string, seq int, exp int64, linkID string) []byte {
	mac := hmac.New(sha256.New, key)
	if linkID == "" {
		mac.Write([]byte(viewSigDomain + "\n" + id + "\n" + strconv.Itoa(seq) + "\n" + strconv.FormatInt(exp, 10)))
	} else {
		mac.Write([]byte(viewLinkSigDomain + "\n" + id + "\n" + strconv.Itoa(seq) + "\n" + strconv.FormatInt(exp, 10) + "\n" + linkID))
	}
	return mac.Sum(nil)
}

// viewMACv2 signs a versioned capability: the message is
// "artifact-view-v2\n" + kid + "\n" + id, seq, exp and linkID, newline
// separated, with linkID present (empty) for a session capability, so a
// session capability can never be read as a link-bound one or the reverse.
func viewMACv2(key []byte, kid, id string, seq int, exp int64, linkID string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(viewSigDomainV2 + "\n" + kid + "\n" + id + "\n" + strconv.Itoa(seq) + "\n" +
		strconv.FormatInt(exp, 10) + "\n" + linkID))
	return mac.Sum(nil)
}

// mintViewCapability returns the legacy capability for version seq of
// artifact id until exp: "<id>.<seq>.<exp>.<signature>".
func mintViewCapability(key []byte, id string, seq int, exp time.Time) string {
	e := exp.Unix()
	return id + "." + strconv.Itoa(seq) + "." + strconv.FormatInt(e, 10) + "." +
		base64.RawURLEncoding.EncodeToString(viewMAC(key, id, seq, e, ""))
}

// mintLinkViewCapability returns the legacy capability for version seq of
// artifact id until exp, bound to the share link linkID:
// "<id>.<seq>.<exp>.<linkID>.<signature>". The view route serves it only
// while that link is unexpired and unrevoked.
func mintLinkViewCapability(key []byte, id string, seq int, exp time.Time, linkID string) string {
	e := exp.Unix()
	return id + "." + strconv.Itoa(seq) + "." + strconv.FormatInt(e, 10) + "." + linkID + "." +
		base64.RawURLEncoding.EncodeToString(viewMAC(key, id, seq, e, linkID))
}

// mintViewCapabilityV2 returns the versioned capability signed by key
// generation kid: "v2.<kid>.<id>.<seq>.<exp>.<signature>", or, bound to the
// share link linkID, "v2.<kid>.<id>.<seq>.<exp>.<linkID>.<signature>".
func mintViewCapabilityV2(key []byte, kid, id string, seq int, exp time.Time, linkID string) string {
	e := exp.Unix()
	c := viewCapabilityV2Prefix + kid + "." + id + "." + strconv.Itoa(seq) + "." + strconv.FormatInt(e, 10) + "."
	if linkID != "" {
		c += linkID + "."
	}
	return c + base64.RawURLEncoding.EncodeToString(viewMACv2(key, kid, id, seq, e, linkID))
}

// mintView signs a capability with the keys' active generation, in the
// form the ring's emit setting selects: versioned (key ID carried) or the
// legacy form. linkID is "" for a session capability. It fails when no key
// may sign now (errViewIssuanceClosed): nothing is signed after the active
// generation's sign_until.
func mintView(keys ViewKeys, id string, seq int, exp time.Time, linkID string) (string, error) {
	key, versioned, err := keys.issue()
	if err != nil {
		return "", err
	}
	if versioned {
		return mintViewCapabilityV2(key.Bytes(), key.ID, id, seq, exp, linkID), nil
	}
	if linkID == "" {
		return mintViewCapability(key.Bytes(), id, seq, exp), nil
	}
	return mintLinkViewCapability(key.Bytes(), id, seq, exp, linkID), nil
}

var errBadCapability = errors.New("invalid view capability")

// viewGrant is what a valid view capability names.
type viewGrant struct {
	id  string
	seq int
	// linkID is the share link the capability is bound to, or "".
	linkID string
}

// parseViewCapability checks a capability and returns what it names. A
// capability starting "v2." is versioned: its key ID selects the one
// generation that may have signed it (an unknown or retired ID refuses,
// never trying another key). Any other capability is the legacy four- or
// five-part form, checked against the ring's legacy readers. Every failure
// is the same errBadCapability.
func parseViewCapability(keys ViewKeys, capability string, now time.Time) (viewGrant, error) {
	if !keys.configured() {
		return viewGrant{}, errBadCapability
	}
	kid := ""
	body := capability
	if rest, ok := strings.CutPrefix(capability, viewCapabilityV2Prefix); ok {
		var found bool
		kid, body, found = strings.Cut(rest, ".")
		if !found || !viewKeyIDPattern.MatchString(kid) {
			return viewGrant{}, errBadCapability
		}
	}
	parts := strings.Split(body, ".")
	if (len(parts) != 4 && len(parts) != 5) || !canonicalID(parts[0]) {
		return viewGrant{}, errBadCapability
	}
	linkID := ""
	if len(parts) == 5 {
		linkID = parts[3]
		if !canonicalID(linkID) {
			return viewGrant{}, errBadCapability
		}
	}
	seq, ok := parseSeq(parts[1])
	if !ok {
		return viewGrant{}, errBadCapability
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || strconv.FormatInt(exp, 10) != parts[2] {
		return viewGrant{}, errBadCapability
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[len(parts)-1])
	if err != nil {
		return viewGrant{}, errBadCapability
	}
	matched := false
	for _, k := range keys.candidates(kid) {
		var want []byte
		if kid == "" {
			want = viewMAC(k.Bytes(), parts[0], seq, exp, linkID)
		} else {
			want = viewMACv2(k.Bytes(), kid, parts[0], seq, exp, linkID)
		}
		if hmac.Equal(sig, want) {
			matched = true
			break
		}
	}
	if !matched {
		return viewGrant{}, errBadCapability
	}
	t := time.Unix(exp, 0)
	if !now.Before(t) || t.After(now.Add(ViewTTL+viewMaxSkew)) {
		return viewGrant{}, errBadCapability
	}
	return viewGrant{id: parts[0], seq: seq, linkID: linkID}, nil
}

// handleMintView implements POST /{id}/versions/{seq}/view: a view
// capability for a ready version whose entry is HTML, for a caller who may
// read it.
func (s *Service) handleMintView(w http.ResponseWriter, r *http.Request, id string, seq int) {
	b, a, ok := s.readableArtifact(w, r, id)
	if !ok {
		return
	}
	v, ok := readyVersion(w, r, b, a, seq)
	if !ok {
		return
	}
	if !b.viewKeys.configured() {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "artifact views are not configured")
		return
	}
	entry, err := b.store.GetFile(r.Context(), v.ID, v.EntryPath)
	if err != nil {
		slog.ErrorContext(r.Context(), "artifacts: get entry failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read the version")
		return
	}
	if entry.MediaType != mediaTypeHTML {
		writeError(w, http.StatusBadRequest, "bad_request", "only HTML entries are shown through a view")
		return
	}
	exp := time.Now().Add(ViewTTL).Truncate(time.Second)
	capability, err := mintView(b.viewKeys, a.ID, v.Seq, exp, "")
	if err != nil {
		// The active signing generation may not issue any more (its
		// sign_until passed): no capability is signed, as when views are
		// not configured.
		s.warnViewIssuanceClosed(r)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "artifact views are not configured")
		return
	}
	rel := RouteView + capability + "/" + escapePath(v.EntryPath)
	resp := ViewResponse{
		URL:          rel,
		ViewURL:      contentHostURL(b.currentLimits(r.Context()), rel),
		ExpiresAt:    exp.UTC(),
		RemoteImages: s.entryHasRemoteImages(r, b, entry),
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, http.StatusOK, resp)
}

// handleView implements GET /api/v1/artifacts/view/<capability>/<path>.
// Every failure answers the same 404.
func (s *Service) handleView(w http.ResponseWriter, r *http.Request, segs []string) {
	if len(segs) < 2 {
		writeNotFound(w)
		return
	}
	b, ok := s.backend()
	if !ok {
		writeBackendUnavailable(w, b, "artifact storage is not configured")
		return
	}
	now := s.now()
	vg, err := parseViewCapability(b.viewKeys, segs[0], now)
	if err != nil {
		writeNotFound(w)
		return
	}
	filePath := strings.Join(segs[1:], "/")
	if _, err := cleanFilePath(filePath); err != nil {
		writeNotFound(w)
		return
	}
	ctx := r.Context()
	a, err := b.store.GetArtifact(ctx, vg.id)
	if err != nil || (a.ExpiresAt != nil && !now.Before(*a.ExpiresAt)) {
		writeNotFound(w)
		return
	}
	if vg.linkID != "" {
		// A capability from a share link lasts only as long as the link.
		active, err := b.store.LinkActive(ctx, a.ID, vg.linkID, now)
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: check link failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not read the file")
			return
		}
		if !active {
			writeNotFound(w)
			return
		}
	}
	v, err := b.store.GetVersion(ctx, a.ID, vg.seq)
	if err != nil || v.State != VersionStateReady {
		writeNotFound(w)
		return
	}
	f, err := b.store.GetFile(ctx, v.ID, filePath)
	if err != nil || f.SHA256 == "" || f.Pending || (f.Origin == FileOriginRemote && f.FetchStatus != FetchStatusOK) {
		writeNotFound(w)
		return
	}
	if f.MediaType == mediaTypeMarkdown && r.URL.Query().Get("raw") != "1" && !wantsDownload(r) && f.Size <= maxMarkdownRenderBytes {
		s.serveMarkdownView(w, r, b, segs[0], v, f)
		return
	}
	s.serveRawView(w, r, b, segs[0], f)
}

// artifactPermissionsPolicy denies all sensitive browser capabilities on
// artifact view, read, and archive responses so they never rely on
// inheriting Hub security headers (e.g. on a standalone content host).
const artifactPermissionsPolicy = "accelerometer=(), gyroscope=(), magnetometer=(), " +
	"camera=(), microphone=(), geolocation=(), display-capture=(), " +
	"usb=(), serial=(), hid=(), bluetooth=(), payment=(), " +
	"publickey-credentials-get=(), publickey-credentials-create=(), clipboard-read=()"

// htmlAttachmentLinkShim is a static, constant ES5 click handler appended at
// EOF of text/html view responses (excluding ?download=1 and ?raw=1). It
// intercepts clicks on <a href="scion://attachment/<uuid>"> and posts a
// unidirectional scion.links.v1 message to window.parent without relaxing
// sandbox="allow-scripts" or viewCSP. Execution relies on 'unsafe-inline' in
// viewCSP's script-src; if viewCSP ever drops 'unsafe-inline', update this
// shim with a matching CSP hash or nonce.
const htmlAttachmentLinkShim = `<script>(function(){var P=/^scion:\/\/attachment\//i,E=/^scion:\/\/attachment\/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/i;document.addEventListener('click',function(e){var el=e.target&&e.target.closest?e.target.closest('a[href]'):null;if(!el)return;var r=(el.getAttribute('href')||'').trim();if(!P.test(r))return;e.preventDefault();var m=E.exec(r);if(!m||!window.parent||window.parent===window)return;window.parent.postMessage({protocol:'scion.links.v1',type:'open-attachment',attachmentId:m[1].toLowerCase()},'*');},true);})();</script>`

func wantsRaw(r *http.Request) bool {
	q := r.URL.Query().Get("raw")
	return q == "1" || q == "true"
}

// serveRawView streams the stored file bytes under viewCSP.
func (s *Service) serveRawView(w http.ResponseWriter, r *http.Request, b backend, capability string, f *File) {
	ctx := r.Context()
	injectShim := f.MediaType == mediaTypeHTML && !wantsDownload(r) && !wantsRaw(r)
	contentLen := f.Size
	if injectShim {
		contentLen += int64(len(htmlAttachmentLinkShim))
	}
	h := w.Header()
	h.Set("Content-Type", responseContentType(f.MediaType))
	h.Set("Content-Length", strconv.FormatInt(contentLen, 10))
	h.Set("Content-Security-Policy", viewCSP(b.viewSourceHost(ctx), capability))
	h.Set("Permissions-Policy", artifactPermissionsPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "private, no-store")
	if wantsDownload(r) {
		h.Set("Content-Disposition", contentDispositionFor(f.MediaType, f.Path, true))
	} else {
		h.Set("Content-Disposition", "inline")
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	rc, _, err := b.blobs.Download(ctx, BlobPath(b.hubID, f.SHA256))
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: blob read failed", "error", err)
		h.Del("Content-Length")
		writeError(w, http.StatusInternalServerError, "internal", "could not read the file")
		return
	}
	defer func() { _ = rc.Close() }()
	w.WriteHeader(http.StatusOK)
	var body io.Reader = rc
	if injectShim {
		body = io.MultiReader(rc, strings.NewReader(htmlAttachmentLinkShim))
	}
	if _, err := io.Copy(w, body); err != nil {
		slog.WarnContext(ctx, "artifacts: blob stream interrupted", "error", err)
	}
}

// htmlNoticeCacheSize caps the remembered remote-image answers for HTML
// entries; the cache starts over when it is full.
const htmlNoticeCacheSize = 4096

// entryHasRemoteImages reports whether an HTML entry references remote
// images. The answer depends only on the entry's bytes, so it is
// remembered by digest, and opening the same version again does not read
// the entry from storage again.
func (s *Service) entryHasRemoteImages(r *http.Request, b backend, entry *File) bool {
	s.noticeMu.Lock()
	v, ok := s.htmlNotice[entry.SHA256]
	s.noticeMu.Unlock()
	if ok {
		return v
	}
	window, _, err := s.entryWindow(r, b, entry)
	if err != nil {
		return false
	}
	v = htmlHasRemoteImages(window)
	s.noticeMu.Lock()
	if s.htmlNotice == nil || len(s.htmlNotice) >= htmlNoticeCacheSize {
		s.htmlNotice = make(map[string]bool)
	}
	s.htmlNotice[entry.SHA256] = v
	s.noticeMu.Unlock()
	return v
}

// entryWindow reads the first imageScanWindow bytes of a version's entry.
func (s *Service) entryWindow(r *http.Request, b backend, entry *File) (string, bool, error) {
	rc, _, err := b.blobs.Download(r.Context(), BlobPath(b.hubID, entry.SHA256))
	if err != nil {
		return "", false, err
	}
	defer func() { _ = rc.Close() }()
	window, err := readWindow(rc, entry.Size)
	return window, entry.Size > imageScanWindow, err
}

// htmlHasRemoteImages reports whether an HTML document (cut to the scan
// window) has an <img> tag whose src is an absolute http(s) URL. It reads
// only <img> tags, each up to its first '>' and never past the next '<', so
// it is linear in the window.
func htmlHasRemoteImages(doc string) bool {
	// limit 1: the scan stops at the first remote image.
	s := &imageScan{doc: doc, limit: 1, seen: map[string]struct{}{}}
	for i := 0; i < len(doc) && !s.full; {
		k := strings.IndexByte(doc[i:], '<')
		if k < 0 {
			break
		}
		i += k
		if end, ok := s.imgTag(i); ok {
			i = end
		}
		i++
	}
	return s.full
}

// escapePath escapes each segment of a slash-separated path.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}
