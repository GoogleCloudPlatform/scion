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

/*
 * MCP Apps inline shell adapter for ui://scion/app-shell (ptone/scion#12369, #12776, #12908, #12965).
 *
 * Uses the official @modelcontextprotocol/ext-apps App client and PostMessageTransport
 * for host initialization, request/response correlation, notifications, and teardown,
 * while preserving #12829 preview-only fallback, #12754 single-source sizing behavior,
 * #12968 side panel, #12969 ui/open-link, #12971 fullscreen/picker, the internal
 * single-action <scion-status-check-card> diagnostic contract, and the generic
 * <scion-typed-app-card> component.
 */
import { App, PostMessageTransport } from '@modelcontextprotocol/ext-apps';

(function () {
  'use strict';

  var globalRoot = typeof globalThis !== 'undefined' ? globalThis : window;
  var kit = globalRoot.__scionStatusCheckCardKit;
  var typedKit = globalRoot.__scionTypedAppCardKit;

  // All private state is kept strictly in memory (never localStorage/sessionStorage/URLs).
  var initialized = false;
  var hostSupportsOpenLinks = false;
  var lastWidth = 0;
  var lastHeight = 0;
  var resizeObserver = null;

  var app = new App(
    { name: 'scion-app-shell', version: '1.0.0' },
    { availableDisplayModes: ['inline', 'fullscreen'] },
    { autoResize: false }
  );

  var OPEN_LINK_TIMEOUT_MS = 5000;
  var DISPLAY_MODE_TIMEOUT_MS = 5000;

  var generation = 0;
  var loadSeq = 0;
  var listSeq = 0;
  var selectSeq = 0;
  var openLinkSeq = 0;
  var pickerSeq = 0;
  var displayModeSeq = 0;
  var waitTimer = null;
  var expiryTimer = null;
  var openLinkTimer = null;
  var openLinkInFlight = false;
  var displayModeTimer = null;
  var displayModeInFlight = false;
  var hostDisplayMode = '';
  var hostAvailableDisplayModes = [];
  var returnToPickerAvailable = false;
  var pendingToolInput = null;

  var state = createEmptyState();
  var cardEl = null;
  var typedCardEl = null;
  var authoredIframeEl = null;
  var authoredPort = null;
  var authoredReadyTimer = null;
  var authoredFrameGenCounter = 0;
  var activeProposal = null;
  var currentHostTheme = 'light';
  var appliedAuthoredThemeOverrides = Object.create(null);

  var AUTHORED_READY_TIMEOUT_MS = 5000;
  var PROMPT_FREE_BURST_LIMIT = 10;
  var PROMPT_FREE_BURST_WINDOW_MS = 60000;
  var ACTION_CONFIRMATION_CAPABILITY = 'action_confirmation_v1';
  // Keep wire advertisement gated until Hub POST /api/v1/artifacts/{id}/app/load
  // accepts the optional "capabilities" field (GoogleCloudPlatform/scion#8182).
  var ADVERTISE_ACTION_CONFIRMATION_CAPABILITY = false;
  var ALLOWED_SCION_THEME_TOKENS = [
    '--scion-surface',
    '--scion-surface-subtle',
    '--scion-text',
    '--scion-text-secondary',
    '--scion-divider',
    '--scion-accent',
    '--scion-selection-fill',
  ];

  function createEmptyState() {
    return {
      artifactId: '',
      projectId: '',
      seq: 0,
      title: 'Scion App Preview',
      visiblePinnedTitle: '',
      visiblePinnedSeq: 0,
      boundArtifactId: '',
      boundSeq: 0,
      webUrl: '',
      interactiveEligible: false,
      requestedPlacement: '',
      fullscreenAttempted: false,
      pickerMode: false,
      pickerLoading: false,
      pickerSelecting: false,
      pickerMatches: [],
      cardMode: '', // 'status-check' | 'typed-app' | 'authored-app'
      authoredEntry: '',
      authoredSrcdocHtml: '',
      authoredReady: false,
      authoredBridgeMountId: '',
      authoredFrameGen: 0,
      authoredLastPushedRev: 0,
      mountId: '',
      digest: '',
      signedToken: '',
      expiresAtMs: 0,
      ownerDisplayName: '',
      ownerAvailability: '',
      matchedAction: null,
      typedActions: [],
      typedActionsByName: Object.create(null),
      pendingReview: null,
      skipConfirmationByAction: Object.create(null),
      promptFreeDispatchTimestamps: [],
      stateStatus: 'unknown', // 'unknown' | 'empty_declared' | 'ready'
      stateScope: '',
      stateSnapshot: null,
      stateRevision: 0,
      syncState: 'idle', // 'idle' | 'reloading' | 'synced' | 'pending_sync' | 'error'
      syncMessage: '',
      phase: 'idle',
      reviewOpen: false,
      skipConfirmationActive: false,
      submitting: false,
      recentChecks: [],
      recentByKey: Object.create(null),
      recentChecksLoaded: false,
      recentChecksLoading: false,
      recentChecksError: '',
      selectedCheckKey: '',
      selectedResult: null,
      statusMessage: '',
      liveAnnouncement: '',
      accessDenied: false,
      reauthMessage: '',
    };
  }

  function isPlainObject(v) {
    if (!v || typeof v !== 'object' || Array.isArray(v)) return false;
    var proto = Object.getPrototypeOf(v);
    return proto === null || Object.getPrototypeOf(proto) === null;
  }

  function resolveActionConfirmationPolicy(action) {
    var raw = action && action.confirmation;
    if (typedKit && typeof typedKit.resolveActionConfirmation === 'function') {
      return typedKit.resolveActionConfirmation(raw);
    }
    if (raw === undefined || raw === '' || raw === 'default') return 'default';
    if (raw === 'none') return 'none';
    return 'always';
  }

  function buildAppLoadArgs(baseArgs) {
    var args = Object.assign({}, baseArgs);
    if (ADVERTISE_ACTION_CONFIRMATION_CAPABILITY) {
      args.capabilities = [ACTION_CONFIRMATION_CAPABILITY];
    }
    return args;
  }

  function prunePromptFreeDispatches(nowMs) {
    var now = typeof nowMs === 'number' ? nowMs : Date.now();
    var cutoff = now - PROMPT_FREE_BURST_WINDOW_MS;
    var kept = [];
    for (var i = 0; i < state.promptFreeDispatchTimestamps.length; i++) {
      if (state.promptFreeDispatchTimestamps[i] > cutoff) {
        kept.push(state.promptFreeDispatchTimestamps[i]);
      }
    }
    state.promptFreeDispatchTimestamps = kept;
    return kept;
  }

  function isPromptFreeBurstLimited(nowMs) {
    return prunePromptFreeDispatches(nowMs).length >= PROMPT_FREE_BURST_LIMIT;
  }

  function recordPromptFreeDispatch(nowMs) {
    var now = typeof nowMs === 'number' ? nowMs : Date.now();
    prunePromptFreeDispatches(now);
    state.promptFreeDispatchTimestamps.push(now);
  }

  function rateLimitPromptFreeNoneDispatch(actionLabel) {
    var label = typeof actionLabel === 'string' && actionLabel ? actionLabel : 'This action';
    state.statusMessage =
      label +
      ' is temporarily rate-limited after ' +
      PROMPT_FREE_BURST_LIMIT +
      ' rapid actions in 60 seconds. Wait for the cooldown window to clear and try again.';
    state.liveAnnouncement = state.statusMessage;
    renderCard();
  }

  function tripPromptFreeBurstCircuitBreaker() {
    state.skipConfirmationByAction = Object.create(null);
    state.skipConfirmationActive = false;
    state.statusMessage =
      'Paused automatic dispatch after ' +
      PROMPT_FREE_BURST_LIMIT +
      ' rapid actions in 60 seconds. Confirm this action to continue.';
    state.liveAnnouncement = state.statusMessage;
  }

  function generateUUID() {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
      return crypto.randomUUID().toLowerCase();
    }
    if (typeof crypto === 'undefined' || typeof crypto.getRandomValues !== 'function') {
      return '';
    }
    var bytes = new Uint8Array(16);
    crypto.getRandomValues(bytes);
    bytes[6] = (bytes[6] & 0x0f) | 0x40;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    var hex = '';
    for (var j = 0; j < 16; j++) {
      var h = bytes[j].toString(16);
      hex += h.length === 1 ? '0' + h : h;
    }
    return (
      hex.slice(0, 8) +
      '-' +
      hex.slice(8, 12) +
      '-' +
      hex.slice(12, 16) +
      '-' +
      hex.slice(16, 20) +
      '-' +
      hex.slice(20)
    );
  }

  function clearTimers() {
    if (waitTimer !== null) {
      clearTimeout(waitTimer);
      waitTimer = null;
    }
    if (expiryTimer !== null) {
      clearTimeout(expiryTimer);
      expiryTimer = null;
    }
    if (openLinkTimer !== null) {
      clearTimeout(openLinkTimer);
      openLinkTimer = null;
    }
    if (displayModeTimer !== null) {
      clearTimeout(displayModeTimer);
      displayModeTimer = null;
    }
    if (authoredReadyTimer !== null) {
      clearTimeout(authoredReadyTimer);
      authoredReadyTimer = null;
    }
    displayModeInFlight = false;
  }

  function validateAuthority(authority) {
    if (!authority || authority.indexOf('@') !== -1) return false;
    var host = authority;
    var portStr = '';
    if (authority.charAt(0) === '[') {
      var closeBracket = authority.indexOf(']');
      if (closeBracket <= 1) return false;
      host = authority.slice(1, closeBracket);
      if (!/^[0-9a-fA-F:.]+$/.test(host)) return false;
      var rest = authority.slice(closeBracket + 1);
      if (rest.length > 0) {
        if (rest.charAt(0) !== ':') return false;
        portStr = rest.slice(1);
        if (!portStr) return false;
      }
    } else {
      var colonIdx = authority.lastIndexOf(':');
      if (colonIdx !== -1) {
        if (authority.indexOf(':') !== colonIdx) return false;
        host = authority.slice(0, colonIdx);
        portStr = authority.slice(colonIdx + 1);
        if (!portStr) return false;
      }
      if (!host || host.charAt(0) === '.' || host.indexOf('..') !== -1) return false;
      if (!/^[A-Za-z0-9.-]+$/.test(host)) return false;
    }
    if (portStr) {
      if (!/^[0-9]{1,5}$/.test(portStr)) return false;
      var portNum = Number(portStr);
      if (!Number.isSafeInteger(portNum) || portNum < 1 || portNum > 65535) return false;
    }
    return true;
  }

  function validateCanonicalWebUrl(rawUrl, artifactId, seq, projectId) {
    if (typeof rawUrl !== 'string' || !rawUrl) return '';
    if (typeof artifactId !== 'string' || !artifactId) return '';
    if (!Number.isSafeInteger(seq) || seq < 0) return '';
    if (/[\x00-\x1f\x7f\s\\?#]/.test(rawUrl)) return '';

    var m = /^(https?):\/\/([^/?#\\]+)(\/[^?#\\]*)$/i.exec(rawUrl);
    if (!m) return '';
    var scheme = m[1].toLowerCase();
    var authority = m[2];
    var path = m[3];
    if (!validateAuthority(authority)) return '';

    if (path.indexOf('//') !== -1) return '';
    var segments = path.slice(1).split('/');
    for (var i = 0; i < segments.length; i++) {
      var seg = segments[i];
      if (!seg || seg === '.' || seg === '..') return '';
      if (/%2f|%5c/i.test(seg)) return '';
    }

    var encodedArtId = encodeURIComponent(artifactId);
    var suffix = seq > 0 ? '/v/' + String(seq) : '';
    var pathValid = false;

    if (typeof projectId === 'string' && projectId) {
      var expectedProjectPath =
        '/projects/' + encodeURIComponent(projectId) + '/artifacts/' + encodedArtId + suffix;
      pathValid = path === expectedProjectPath;
    } else {
      var expectedDirectPath = '/artifacts/' + encodedArtId + suffix;
      if (path === expectedDirectPath) {
        pathValid = true;
      } else if (
        segments[0] === 'projects' &&
        segments.length >= 4 &&
        segments[2] === 'artifacts' &&
        segments[3] === encodedArtId
      ) {
        if (seq > 0) {
          pathValid =
            segments.length === 6 && segments[4] === 'v' && segments[5] === String(seq);
        } else {
          pathValid = segments.length === 4;
        }
      }
    }
    if (!pathValid) return '';

    var normalized = scheme + '://' + authority + path;
    if (typeof URL === 'function') {
      try {
        var parsed = new URL(normalized);
        if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return '';
        if (parsed.username || parsed.password || !parsed.hostname) return '';
        if (parsed.search || parsed.hash) return '';
        if (parsed.pathname !== path) return '';
      } catch (_) {
        return '';
      }
    }
    return normalized;
  }

  function clearWebLinkFallback() {
    var fallback = document.getElementById('web-link-fallback');
    if (fallback) {
      fallback.hidden = true;
      if (fallback.dataset) delete fallback.dataset.state;
    }
    var statusEl = document.getElementById('web-link-status');
    if (statusEl) statusEl.textContent = '';
    var urlEl = document.getElementById('web-link-url');
    if (urlEl) urlEl.textContent = '';
  }

  function clearWebLink() {
    openLinkSeq++;
    openLinkInFlight = false;
    if (openLinkTimer !== null) {
      clearTimeout(openLinkTimer);
      openLinkTimer = null;
    }
    var link = document.getElementById('web-fallback-link');
    if (link) {
      link.removeAttribute('href');
      link.hidden = true;
    }
    clearWebLinkFallback();
  }

  function showWebLinkFallback(statusText, url, stateTag) {
    var fallback = document.getElementById('web-link-fallback');
    var statusEl = document.getElementById('web-link-status');
    var urlEl = document.getElementById('web-link-url');
    if (statusEl) statusEl.textContent = statusText;
    if (urlEl) urlEl.textContent = url;
    if (fallback) {
      if (fallback.dataset) fallback.dataset.state = stateTag || 'fallback';
      fallback.hidden = false;
    }
    notifySizeChanged();
  }

  function requestOpenWebLink() {
    var url = validateCanonicalWebUrl(
      state.webUrl,
      state.artifactId,
      state.seq,
      state.projectId
    );
    if (!url) {
      state.webUrl = '';
      clearWebLink();
      return;
    }
    if (openLinkInFlight) return;

    if (!initialized || !hostSupportsOpenLinks) {
      showWebLinkFallback(
        'This host does not support opening external links directly. Copy the Scion Web URL below to open it in your browser:',
        url,
        'unsupported'
      );
      return;
    }

    var gen = generation;
    var mySeq = ++openLinkSeq;
    openLinkInFlight = true;

    var rpcPromise = app.openLink({ url: url }, { timeout: OPEN_LINK_TIMEOUT_MS });

    if (openLinkTimer !== null) {
      clearTimeout(openLinkTimer);
      openLinkTimer = null;
    }
    if (typeof setTimeout === 'function') {
      openLinkTimer = setTimeout(function () {
        openLinkTimer = null;
        if (gen !== generation || mySeq !== openLinkSeq) return;
        openLinkInFlight = false;
        showWebLinkFallback(
          'Opening Scion Web timed out waiting for the host. Copy the URL below to open it in your browser:',
          url,
          'timeout'
        );
      }, OPEN_LINK_TIMEOUT_MS);
    }

    rpcPromise.then(
      function (res) {
        if (openLinkTimer !== null) {
          clearTimeout(openLinkTimer);
          openLinkTimer = null;
        }
        if (gen !== generation || mySeq !== openLinkSeq) return;
        openLinkInFlight = false;

        if (res && res.isError === true) {
          showWebLinkFallback(
            'The host declined or could not open Scion Web. Copy the URL below to open it in your browser:',
            url,
            'denied'
          );
          return;
        }

        showWebLinkFallback(
          'Requested the host to open Scion Web. If a browser tab did not open, copy the URL below:',
          url,
          'accepted'
        );
      },
      function (err) {
        if (openLinkTimer !== null) {
          clearTimeout(openLinkTimer);
          openLinkTimer = null;
        }
        if (gen !== generation || mySeq !== openLinkSeq) return;
        openLinkInFlight = false;

        var isTimeout =
          err &&
          (err.code === -32001 ||
            (typeof err.message === 'string' && /timed out|timeout/i.test(err.message)));
        if (isTimeout) {
          showWebLinkFallback(
            'Opening Scion Web timed out waiting for the host. Copy the URL below to open it in your browser:',
            url,
            'timeout'
          );
          return;
        }
        var isMethodUnsupported =
          err &&
          (err.code === -32601 ||
            (typeof err.message === 'string' &&
              /not found|unsupported|not supported/i.test(err.message)));
        showWebLinkFallback(
          isMethodUnsupported
            ? 'This host does not support opening external links directly. Copy the Scion Web URL below to open it in your browser:'
            : 'The host declined or could not open Scion Web. Copy the URL below to open it in your browser:',
          url,
          isMethodUnsupported ? 'unsupported' : 'error'
        );
      }
    );
  }

  function bindWebLinkHandlers() {
    var link = document.getElementById('web-fallback-link');
    if (!link || typeof link.addEventListener !== 'function') return;
    link.addEventListener('click', function (ev) {
      if (ev && typeof ev.preventDefault === 'function') ev.preventDefault();
      requestOpenWebLink();
    });
    link.addEventListener('keydown', function (ev) {
      if (!ev || ev.repeat) return;
      if (ev.key === 'Enter' || ev.key === ' ') {
        if (typeof ev.preventDefault === 'function') ev.preventDefault();
        requestOpenWebLink();
      }
    });
  }

  function clearDisplayModeNotice() {
    var bar = document.getElementById('display-mode-bar');
    if (bar) bar.hidden = true;
    var banner = document.getElementById('display-mode-banner');
    if (banner) banner.textContent = '';
    var btn = document.getElementById('expand-fullscreen-btn');
    if (btn) {
      btn.hidden = true;
      btn.disabled = false;
    }
  }

  function showDisplayModeNotice(message, showExpandBtn) {
    var bar = document.getElementById('display-mode-bar');
    var banner = document.getElementById('display-mode-banner');
    var btn = document.getElementById('expand-fullscreen-btn');
    if (banner) banner.textContent = message || '';
    if (btn) {
      btn.hidden = !showExpandBtn;
      btn.disabled = Boolean(displayModeInFlight);
    }
    if (bar) bar.hidden = !(message || showExpandBtn);
    notifySizeChanged();
  }

  function clearPickerUI() {
    var pickerEl = document.getElementById('app-picker');
    if (pickerEl) pickerEl.hidden = true;
    var statusEl = document.getElementById('picker-status');
    if (statusEl) statusEl.textContent = '';
    var listEl = document.getElementById('picker-list');
    if (listEl) {
      while (listEl.firstChild) listEl.removeChild(listEl.firstChild);
    }
    var backBar = document.getElementById('picker-back-bar');
    if (backBar) backBar.hidden = true;
  }

  function resetMountState() {
    generation++;
    loadSeq++;
    listSeq++;
    selectSeq++;
    pickerSeq++;
    displayModeSeq++;
    retireActiveProposal();
    clearTimers();
    unmountCards();
    state = createEmptyState();
    clearWebLink();
    clearDisplayModeNotice();
    clearPickerUI();
    var mount = document.getElementById('interactive-mount');
    if (mount) mount.hidden = true;
    var note = document.getElementById('preview-only-note');
    if (note) note.hidden = true;
  }

  function showUnboundPanelState(message) {
    var titleEl = document.getElementById('app-title');
    if (titleEl) titleEl.textContent = 'Scion Apps';
    clearWebLink();
    var statusEl = document.getElementById('app-status');
    if (statusEl) {
      statusEl.textContent = message || 'Ask your agent to open an app in this panel';
    }
    var mount = document.getElementById('interactive-mount');
    if (mount) mount.hidden = true;
    var note = document.getElementById('preview-only-note');
    if (note) note.hidden = true;
    notifySizeChanged();
  }

  function isSafeThemeTokenValue(val) {
    if (typeof val !== 'string') return false;
    var trimmed = val.trim();
    if (!trimmed || trimmed.length > 128) return false;
    if (/[\x00-\x1f\x7f;{}<>"'\\]/.test(trimmed)) return false;
    var lower = trimmed.toLowerCase();
    if (
      lower.indexOf('url(') !== -1 ||
      lower.indexOf('expression(') !== -1 ||
      lower.indexOf('@import') !== -1 ||
      lower.indexOf('javascript:') !== -1
    ) {
      return false;
    }
    return true;
  }

  function mapHostStyleVariablesToScionTokens(variables) {
    var mapped = Object.create(null);
    if (!isPlainObject(variables)) return mapped;

    function pick(keys) {
      for (var i = 0; i < keys.length; i++) {
        var raw = variables[keys[i]];
        if (isSafeThemeTokenValue(raw)) return raw.trim();
      }
      return '';
    }

    var surface = pick(['--color-background-primary', '--scion-surface']);
    if (surface) mapped['--scion-surface'] = surface;

    var surfaceSubtle = pick(['--color-background-secondary', '--scion-surface-subtle']);
    if (surfaceSubtle) mapped['--scion-surface-subtle'] = surfaceSubtle;

    var text = pick(['--color-text-primary', '--scion-text']);
    if (text) mapped['--scion-text'] = text;

    var textSecondary = pick(['--color-text-secondary', '--scion-text-secondary']);
    if (textSecondary) mapped['--scion-text-secondary'] = textSecondary;

    var divider = pick(['--color-border-secondary', '--color-border-primary', '--scion-divider']);
    if (divider) mapped['--scion-divider'] = divider;

    var accent = pick(['--color-ring-primary', '--color-ring-info', '--scion-accent']);
    if (accent) mapped['--scion-accent'] = accent;

    var selFill = pick(['--color-background-info', '--scion-selection-fill']);
    if (selFill) mapped['--scion-selection-fill'] = selFill;

    return mapped;
  }

  function buildCurrentAuthoredThemeTokens() {
    var out = {};
    for (var i = 0; i < ALLOWED_SCION_THEME_TOKENS.length; i++) {
      var k = ALLOWED_SCION_THEME_TOKENS[i];
      if (typeof appliedAuthoredThemeOverrides[k] === 'string' && appliedAuthoredThemeOverrides[k]) {
        out[k] = appliedAuthoredThemeOverrides[k];
      }
    }
    return out;
  }

  function postAuthoredPortMessage(type, correlationId, payload) {
    if (!authoredPort || !state.authoredBridgeMountId || !state.authoredFrameGen) return;
    try {
      authoredPort.postMessage({
        protocol: 'scion.app.v1',
        mountId: state.authoredBridgeMountId,
        generation: state.authoredFrameGen,
        type: type,
        correlationId: correlationId,
        payload: payload || {},
      });
    } catch (_) {
      // ignore closed port
    }
  }

  function retireActiveProposal() {
    if (activeProposal) {
      activeProposal.retired = true;
      activeProposal = null;
    }
  }

  function isProposalLive(proposal, expectedRequestId) {
    if (!proposal || proposal.retired || proposal.terminalSent) return false;
    if (activeProposal !== proposal) return false;
    if (state.cardMode !== 'authored-app' || !state.authoredReady) return false;
    if (!authoredPort || authoredPort !== proposal.port) return false;
    if (state.authoredBridgeMountId !== proposal.bridgeMountId) return false;
    if (state.authoredFrameGen !== proposal.frameGen) return false;
    if (state.mountId !== proposal.mountId) return false;
    if (state.artifactId !== proposal.artifactId) return false;
    if (state.seq !== proposal.seq) return false;
    if (state.digest !== proposal.digest) return false;
    if (expectedRequestId !== undefined && proposal.requestId !== expectedRequestId) return false;
    return true;
  }

  function emitProposalAccepted(proposal) {
    if (!isProposalLive(proposal) || proposal.acceptedSent) return false;
    proposal.acceptedSent = true;
    postAuthoredPortMessage('accepted', proposal.correlationId, {});
    return true;
  }

  function emitProposalTerminal(proposal, type, payload, expectedRequestId) {
    if (!isProposalLive(proposal, expectedRequestId)) return false;
    proposal.terminalSent = true;
    proposal.retired = true;
    if (activeProposal === proposal) {
      activeProposal = null;
    }
    postAuthoredPortMessage(type, proposal.correlationId, payload || {});
    return true;
  }

  function emitProposalUncertain(proposal, reason, expectedRequestId) {
    var safeReason =
      reason === 'timeout' || reason === 'transport_error' || reason === 'unknown_outcome'
        ? reason
        : 'unknown_outcome';
    return emitProposalTerminal(proposal, 'uncertain', { reason: safeReason }, expectedRequestId);
  }

  function boundedTerminalFailureReason(reqState) {
    if (reqState === 'canceled') return 'canceled';
    if (reqState === 'expired') return 'expired';
    return 'failed';
  }

  function pushThemeToAuthoredFrame(theme, tokens) {
    if (state.cardMode !== 'authored-app' || !authoredPort || !state.authoredReady) return;
    postAuthoredPortMessage('setTheme', 'shell:theme', {
      theme: theme,
      tokens: tokens || {},
    });
  }

  function applyHostTheme(hostContext) {
    if (!hostContext) return;
    var themeUpdated = false;
    if (hostContext.theme === 'light' || hostContext.theme === 'dark') {
      currentHostTheme = hostContext.theme;
      themeUpdated = true;
      if (document.documentElement) {
        if (document.documentElement.style) {
          document.documentElement.style.colorScheme = hostContext.theme;
        }
        if (document.documentElement.dataset) {
          document.documentElement.dataset.theme = hostContext.theme;
        }
      }
    }

    var hasStyleSnapshot =
      isPlainObject(hostContext.styles) && isPlainObject(hostContext.styles.variables);
    if (hasStyleSnapshot) {
      var mapped = mapHostStyleVariablesToScionTokens(hostContext.styles.variables);
      var delta = {};
      for (var i = 0; i < ALLOWED_SCION_THEME_TOKENS.length; i++) {
        var key = ALLOWED_SCION_THEME_TOKENS[i];
        if (mapped[key]) {
          appliedAuthoredThemeOverrides[key] = mapped[key];
          delta[key] = mapped[key];
        } else if (appliedAuthoredThemeOverrides[key]) {
          delete appliedAuthoredThemeOverrides[key];
          delta[key] = '';
        }
      }
      pushThemeToAuthoredFrame(currentHostTheme, delta);
    } else if (themeUpdated) {
      // Partial notification updating theme only: do not wipe previously applied overrides.
      pushThemeToAuthoredFrame(currentHostTheme, {});
    }
  }

  function hostOffersFullscreen() {
    return hostAvailableDisplayModes.indexOf('fullscreen') !== -1;
  }

  function applyHostContext(hostContext) {
    if (!isPlainObject(hostContext)) return;
    applyHostTheme(hostContext);
    if (Array.isArray(hostContext.availableDisplayModes)) {
      var modes = [];
      for (var i = 0; i < hostContext.availableDisplayModes.length; i++) {
        var m = hostContext.availableDisplayModes[i];
        if (typeof m === 'string' && m) modes.push(m);
      }
      hostAvailableDisplayModes = modes;
    }
    if (typeof hostContext.displayMode === 'string' && hostContext.displayMode) {
      var prevMode = hostDisplayMode;
      hostDisplayMode = hostContext.displayMode;
      if (document.documentElement && document.documentElement.dataset) {
        document.documentElement.dataset.displayMode = hostDisplayMode;
      }
      if (hostDisplayMode === 'fullscreen') {
        clearDisplayModeNotice();
      } else if (prevMode === 'fullscreen') {
        // Retain inline size reporting after exiting fullscreen without re-requesting.
        lastWidth = 0;
        lastHeight = 0;
        if (state.requestedPlacement === 'fullscreen' && hostOffersFullscreen()) {
          showDisplayModeNotice('Exited fullscreen to ' + hostDisplayMode + ' view.', true);
        }
      }
    }
  }

  function negotiateFullscreenForCurrentLaunch(gen, isDeliberateExpand) {
    if (gen !== generation) return;
    if (!isDeliberateExpand) {
      if (state.requestedPlacement !== 'fullscreen' || state.fullscreenAttempted) return;
      state.fullscreenAttempted = true;
    }
    if (hostDisplayMode === 'fullscreen') {
      clearDisplayModeNotice();
      return;
    }
    if (!hostOffersFullscreen()) {
      showDisplayModeNotice(
        'Fullscreen mode is not available in this host. Showing app in the current view.',
        false
      );
      return;
    }
    if (displayModeInFlight) return;
    var myDisplayModeSeq = ++displayModeSeq;
    displayModeInFlight = true;
    var expandBtn = document.getElementById('expand-fullscreen-btn');
    if (expandBtn) expandBtn.disabled = true;

    if (displayModeTimer !== null) {
      clearTimeout(displayModeTimer);
      displayModeTimer = null;
    }
    displayModeTimer = setTimeout(function () {
      if (gen !== generation || myDisplayModeSeq !== displayModeSeq || !displayModeInFlight) return;
      displayModeTimer = null;
      displayModeSeq++;
      displayModeInFlight = false;
      showDisplayModeNotice(
        'Fullscreen request timed out in this host. Showing app in the current view.',
        hostOffersFullscreen()
      );
    }, DISPLAY_MODE_TIMEOUT_MS);

    app.requestDisplayMode({ mode: 'fullscreen' }).then(
      function (res) {
        if (gen !== generation || myDisplayModeSeq !== displayModeSeq) return;
        if (displayModeTimer !== null) {
          clearTimeout(displayModeTimer);
          displayModeTimer = null;
        }
        displayModeInFlight = false;
        var returnedMode = res && typeof res.mode === 'string' ? res.mode : '';
        if (returnedMode === 'fullscreen') {
          applyHostContext({ displayMode: 'fullscreen' });
          clearDisplayModeNotice();
          notifySizeChanged();
          return;
        }
        if (returnedMode) {
          applyHostContext({ displayMode: returnedMode });
        }
        var modeSuffix = returnedMode ? ' (active mode: ' + returnedMode + ')' : '';
        showDisplayModeNotice(
          'Fullscreen mode was declined by this host' + modeSuffix + '. Showing app in the current view.',
          hostOffersFullscreen()
        );
      },
      function () {
        if (gen !== generation || myDisplayModeSeq !== displayModeSeq) return;
        if (displayModeTimer !== null) {
          clearTimeout(displayModeTimer);
          displayModeTimer = null;
        }
        displayModeInFlight = false;
        showDisplayModeNotice(
          'Fullscreen mode could not be enabled in this host. Showing app in the current view.',
          hostOffersFullscreen()
        );
      }
    );
  }

  function parseFindAppResult(res) {
    if (!res) return null;
    if (isPlainObject(res.structuredContent)) return res.structuredContent;
    var text = extractToolText(res);
    if (!text) return null;
    try {
      var parsed = JSON.parse(text);
      return isPlainObject(parsed) ? parsed : null;
    } catch (_) {
      return null;
    }
  }

  function formatPickerMatchMeta(match) {
    var parts = ['v' + match.seq];
    if (typeof match.publisher === 'string' && match.publisher) {
      parts.push('by ' + match.publisher);
    }
    if (typeof match.project === 'string' && match.project) {
      parts.push('project ' + match.project);
    }
    if (typeof match.published_at === 'string' && match.published_at) {
      parts.push(match.published_at);
    }
    return parts.join(' · ');
  }

  function setPickerButtonsDisabled(disabled) {
    var listEl = document.getElementById('picker-list');
    if (listEl && listEl.children) {
      for (var i = 0; i < listEl.children.length; i++) {
        listEl.children[i].disabled = disabled;
      }
    }
    var searchBtn = document.getElementById('picker-search-btn');
    if (searchBtn) searchBtn.disabled = disabled;
    var browseBtn = document.getElementById('picker-browse-btn');
    if (browseBtn) browseBtn.disabled = disabled;
  }

  function renderPickerMatches(matches, statusText) {
    var statusEl = document.getElementById('picker-status');
    if (statusEl) statusEl.textContent = statusText || '';
    var listEl = document.getElementById('picker-list');
    if (!listEl) return;
    while (listEl.firstChild) listEl.removeChild(listEl.firstChild);

    for (var i = 0; i < matches.length; i++) {
      (function (match) {
        var btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'picker-item';
        btn.setAttribute('role', 'listitem');
        btn.setAttribute('data-artifact-id', match.artifact_id);
        btn.setAttribute('data-seq', String(match.seq));

        var titleSpan = document.createElement('span');
        titleSpan.className = 'picker-item-title';
        titleSpan.textContent =
          typeof match.title === 'string' && match.title ? match.title : match.artifact_id;

        var metaSpan = document.createElement('span');
        metaSpan.className = 'picker-item-meta';
        metaSpan.textContent = formatPickerMatchMeta(match);

        btn.appendChild(titleSpan);
        btn.appendChild(metaSpan);
        btn.addEventListener('click', function () {
          selectPickerMatch(match);
        });
        listEl.appendChild(btn);
      })(matches[i]);
    }
    notifySizeChanged();
  }

  function runPickerFind(args, mode) {
    if (!state.pickerMode) return;
    var gen = generation;
    var myPickerSeq = ++pickerSeq;
    state.pickerLoading = true;
    state.pickerSelecting = false;
    state.pickerMatches = [];
    renderPickerMatches([], mode === 'search' ? 'Searching readable apps…' : 'Loading readable apps…');
    setPickerButtonsDisabled(true);

    callTool('find_app', args).then(
      function (res) {
        if (gen !== generation || myPickerSeq !== pickerSeq) return;
        state.pickerLoading = false;
        setPickerButtonsDisabled(false);

        if (!res || res.isError) {
          var errText = extractToolText(res);
          var msg = isAccessLossMessage(errText)
            ? 'Access is currently unavailable. Reauthorize to browse Scion Apps.'
            : errText || 'Could not load readable apps.';
          renderPickerMatches([], msg);
          return;
        }

        var found = parseFindAppResult(res);
        if (!found || !Array.isArray(found.matches)) {
          renderPickerMatches([], 'Received an invalid app discovery response.');
          return;
        }

        var validMatches = [];
        for (var i = 0; i < found.matches.length; i++) {
          var m = found.matches[i];
          if (
            isPlainObject(m) &&
            typeof m.artifact_id === 'string' &&
            m.artifact_id.trim() &&
            Number.isSafeInteger(m.seq) &&
            m.seq > 0
          ) {
            validMatches.push(m);
          }
        }
        state.pickerMatches = validMatches;

        // Never auto-open even when a single match is returned.
        var statusText = '';
        if (found.status === 'incomplete') {
          statusText = 'Search did not finish. Try a narrower search or retry.';
        } else if (validMatches.length === 0) {
          statusText =
            mode === 'search' ? 'No apps matched your search.' : 'No readable apps found.';
        } else if (found.truncated === true) {
          statusText =
            'Showing the first ' + validMatches.length + ' apps. Use search to narrow the list.';
        } else if (validMatches.length === 1) {
          statusText = '1 readable app available. Select it to open its pinned version.';
        } else {
          statusText =
            validMatches.length + ' readable apps available. Select an app to open its pinned version.';
        }
        renderPickerMatches(validMatches, statusText);
      },
      function () {
        if (gen !== generation || myPickerSeq !== pickerSeq) return;
        state.pickerLoading = false;
        setPickerButtonsDisabled(false);
        renderPickerMatches([], 'Connection interrupted while loading apps. Try again.');
      }
    );
  }

  function selectPickerMatch(match) {
    if (
      !state.pickerMode ||
      state.pickerSelecting ||
      !match ||
      typeof match.artifact_id !== 'string' ||
      !match.artifact_id.trim() ||
      !Number.isSafeInteger(match.seq) ||
      match.seq <= 0
    ) {
      return;
    }
    var gen = generation;
    var myPickerSeq = ++pickerSeq;
    state.pickerSelecting = true;
    setPickerButtonsDisabled(true);
    var statusEl = document.getElementById('picker-status');
    if (statusEl) {
      var label = typeof match.title === 'string' && match.title ? match.title : match.artifact_id;
      statusEl.textContent = 'Opening ' + label + ' (v' + match.seq + ')…';
    }

    callTool('app_select', {
      artifact_id: match.artifact_id.trim(),
      seq: match.seq,
    }).then(
      function (res) {
        if (gen !== generation || myPickerSeq !== pickerSeq) return;
        state.pickerSelecting = false;
        if (!res || res.isError) {
          setPickerButtonsDisabled(false);
          var errText = extractToolText(res);
          if (statusEl) {
            statusEl.textContent = errText || 'Could not open selected app.';
          }
          return;
        }
        // Reset cleanly so no state is inherited from any prior selection,
        // then feed the response into the common pinned binding lifecycle in place.
        resetMountState();
        returnToPickerAvailable = true;
        var backBar = document.getElementById('picker-back-bar');
        if (backBar) backBar.hidden = false;
        applyPinnedLaunchResult(res, null);
      },
      function () {
        if (gen !== generation || myPickerSeq !== pickerSeq) return;
        state.pickerSelecting = false;
        setPickerButtonsDisabled(false);
        if (statusEl) {
          statusEl.textContent = 'Connection interrupted while opening selected app.';
        }
      }
    );
  }

  function showGlobalPicker() {
    state.pickerMode = true;
    state.requestedPlacement = 'global_picker';
    var titleEl = document.getElementById('app-title');
    if (titleEl) titleEl.textContent = 'Scion Apps';
    var statusEl = document.getElementById('app-status');
    if (statusEl) {
      statusEl.textContent = 'Browse readable Scion interactive apps or search by title or key.';
    }
    var mount = document.getElementById('interactive-mount');
    if (mount) mount.hidden = true;
    var note = document.getElementById('preview-only-note');
    if (note) note.hidden = true;
    var backBar = document.getElementById('picker-back-bar');
    if (backBar) backBar.hidden = true;
    var searchInput = document.getElementById('picker-search-input');
    if (searchInput) searchInput.value = '';
    var pickerEl = document.getElementById('app-picker');
    if (pickerEl) pickerEl.hidden = false;
    runPickerFind({ browse: true }, 'browse');
  }

  function bindShellControls() {
    var expandBtn = document.getElementById('expand-fullscreen-btn');
    if (expandBtn) {
      expandBtn.addEventListener('click', function () {
        negotiateFullscreenForCurrentLaunch(generation, true);
      });
    }
    var backBtn = document.getElementById('picker-back-btn');
    if (backBtn) {
      backBtn.addEventListener('click', function () {
        returnToPickerAvailable = false;
        resetMountState();
        showGlobalPicker();
      });
    }
    var searchForm = document.getElementById('picker-search-form');
    if (searchForm) {
      searchForm.addEventListener('submit', function (ev) {
        if (ev && typeof ev.preventDefault === 'function') ev.preventDefault();
        var input = document.getElementById('picker-search-input');
        var q = input && typeof input.value === 'string' ? input.value.trim() : '';
        if (!q) {
          runPickerFind({ browse: true }, 'browse');
        } else {
          runPickerFind({ query: q }, 'search');
        }
      });
    }
    var browseBtn = document.getElementById('picker-browse-btn');
    if (browseBtn) {
      browseBtn.addEventListener('click', function () {
        var input = document.getElementById('picker-search-input');
        if (input) input.value = '';
        runPickerFind({ browse: true }, 'browse');
      });
    }
    var authoredReloadBtn = document.getElementById('authored-reload-btn');
    if (authoredReloadBtn) {
      authoredReloadBtn.addEventListener('click', function () {
        onTypedReloadIntent();
      });
    }
    var authoredFallbackBtn = document.getElementById('authored-fallback-btn');
    if (authoredFallbackBtn) {
      authoredFallbackBtn.addEventListener('click', function () {
        fallbackAuthoredToTypedCard('Switched to generic controls.');
      });
    }
    var authoredCancelBtn = document.getElementById('authored-review-cancel-btn');
    if (authoredCancelBtn) {
      authoredCancelBtn.addEventListener('click', function () {
        onAuthoredCancelIntent();
      });
    }
    var authoredConfirmBtn = document.getElementById('authored-review-confirm-btn');
    if (authoredConfirmBtn) {
      authoredConfirmBtn.addEventListener('click', function () {
        onAuthoredConfirmIntent();
      });
    }
    var authoredRestoreConfirmBtn = document.getElementById('authored-restore-confirm-btn');
    if (authoredRestoreConfirmBtn) {
      authoredRestoreConfirmBtn.addEventListener('click', function () {
        state.skipConfirmationByAction = Object.create(null);
        state.statusMessage = 'Confirmation restored for all actions.';
        state.liveAnnouncement = state.statusMessage;
        renderCard();
      });
    }
  }

  function measureSize() {
    var target =
      document.body || document.getElementById('scion-app-shell') || document.documentElement;
    if (!target) return null;
    var rect =
      typeof target.getBoundingClientRect === 'function' ? target.getBoundingClientRect() : null;
    var rectW = rect && typeof rect.width === 'number' && isFinite(rect.width) ? rect.width : 0;
    var rectH = rect && typeof rect.height === 'number' && isFinite(rect.height) ? rect.height : 0;
    var scrollW =
      typeof target.scrollWidth === 'number' && isFinite(target.scrollWidth)
        ? target.scrollWidth
        : 0;
    var scrollH =
      typeof target.scrollHeight === 'number' && isFinite(target.scrollHeight)
        ? target.scrollHeight
        : 0;
    var width = Math.ceil(Math.max(rectW, scrollW));
    var height = Math.ceil(Math.max(rectH, scrollH));
    if (width <= 0 || height <= 0) return null;
    return { width: width, height: height };
  }

  function notifySizeChanged() {
    if (!initialized) return;
    var size = measureSize();
    if (!size) return;
    if (size.width === lastWidth && size.height === lastHeight) return;
    lastWidth = size.width;
    lastHeight = size.height;
    app.sendSizeChanged({ width: size.width, height: size.height }).catch(function () {});
  }

  function observeSizeChanges() {
    var target =
      document.body || document.getElementById('scion-app-shell') || document.documentElement;
    var RO =
      typeof ResizeObserver === 'function'
        ? ResizeObserver
        : window && typeof window.ResizeObserver === 'function'
          ? window.ResizeObserver
          : null;
    if (RO && target) {
      try {
        resizeObserver = new RO(function () {
          notifySizeChanged();
        });
        resizeObserver.observe(target);
      } catch (_) {
        resizeObserver = null;
      }
    }
    window.addEventListener("resize", notifySizeChanged);
    if (document.fonts) {
      if (document.fonts.ready && typeof document.fonts.ready.then === 'function') {
        document.fonts.ready.then(notifySizeChanged, function () {});
      }
      if (typeof document.fonts.addEventListener === 'function') {
        document.fonts.addEventListener('loadingdone', notifySizeChanged);
      }
    }
  }

  function callTool(name, args) {
    return app.callServerTool({ name: name, arguments: args || {} });
  }

  function extractToolText(res) {
    if (!res || !Array.isArray(res.content)) return '';
    var parts = [];
    for (var i = 0; i < res.content.length; i++) {
      var item = res.content[i];
      if (item && item.type === 'text' && typeof item.text === 'string') {
        parts.push(item.text);
      }
    }
    return parts.join(' ').trim();
  }

  function isAccessLossMessage(msg) {
    var lower = String(msg || '').toLowerCase();
    return (
      lower.indexOf('401') !== -1 ||
      lower.indexOf('403') !== -1 ||
      lower.indexOf('404') !== -1 ||
      lower.indexOf('unauthorized') !== -1 ||
      lower.indexOf('forbidden') !== -1 ||
      lower.indexOf('not authorized') !== -1 ||
      lower.indexOf('not eligible') !== -1 ||
      lower.indexOf('revoked') !== -1 ||
      lower.indexOf('not found') !== -1 ||
      lower.indexOf('host trust') !== -1 ||
      lower.indexOf('not enabled') !== -1
    );
  }

  function isBindingInvalidationMessage(msg) {
    var lower = String(msg || '').toLowerCase();
    return (
      lower.indexOf('409') !== -1 ||
      lower.indexOf('digest') !== -1 ||
      lower.indexOf('disabled') !== -1 ||
      lower.indexOf('expired') !== -1 ||
      lower.indexOf('binding') !== -1 ||
      lower.indexOf('conflict') !== -1
    );
  }

  function clearPrivateStateForAccessLoss(message) {
    retireActiveProposal();
    clearTimers();
    loadSeq++;
    listSeq++;
    selectSeq++;
    state.signedToken = '';
    state.expiresAtMs = 0;
    state.boundArtifactId = '';
    state.boundSeq = 0;
    state.skipConfirmationActive = false;
    state.skipConfirmationByAction = Object.create(null);
    state.promptFreeDispatchTimestamps = [];
    state.pendingReview = null;
    state.reviewOpen = false;
    state.submitting = false;
    state.stateStatus = 'unknown';
    state.stateScope = '';
    state.stateSnapshot = null;
    state.stateRevision = 0;
    state.syncState = 'idle';
    state.syncMessage = '';
    state.recentChecks = [];
    state.recentByKey = Object.create(null);
    state.recentChecksLoaded = false;
    state.recentChecksLoading = false;
    state.recentChecksError = '';
    state.selectedCheckKey = '';
    state.selectedResult = null;
    state.accessDenied = true;
    state.phase = 'denied';
    state.reauthMessage =
      message ||
      'Access or resource is currently unavailable. Reauthorize or reopen this app to continue.';
    state.liveAnnouncement = state.reauthMessage;
    renderCard();
  }

  function setInteractiveVisible(visible) {
    var mount = document.getElementById('interactive-mount');
    var note = document.getElementById('preview-only-note');
    if (mount) mount.hidden = !visible;
    if (note) note.hidden = visible;
    notifySizeChanged();
  }

  function teardownAuthoredFrame() {
    retireActiveProposal();
    if (authoredReadyTimer !== null) {
      clearTimeout(authoredReadyTimer);
      authoredReadyTimer = null;
    }
    if (authoredPort) {
      try {
        authoredPort.onmessage = null;
        authoredPort.close();
      } catch (_) {
        // ignore
      }
      authoredPort = null;
    }
    if (authoredIframeEl && authoredIframeEl.parentNode) {
      authoredIframeEl.parentNode.removeChild(authoredIframeEl);
    }
    authoredIframeEl = null;
    var slot = document.getElementById('authored-frame-slot');
    if (slot) {
      while (slot.firstChild) slot.removeChild(slot.firstChild);
    }
    var authoredMount = document.getElementById('authored-app-mount');
    if (authoredMount) authoredMount.hidden = true;
    var reviewBar = document.getElementById('authored-review-bar');
    if (reviewBar) reviewBar.hidden = true;
    var skipBanner = document.getElementById('authored-skip-banner');
    if (skipBanner) skipBanner.hidden = true;
  }

  function unmountCards() {
    teardownAuthoredFrame();
    var mount = document.getElementById('interactive-mount');
    if (mount) {
      while (mount.firstChild) {
        mount.removeChild(mount.firstChild);
      }
    }
    cardEl = null;
    typedCardEl = null;
  }

  function pushStateToAuthoredFrame() {
    if (
      state.cardMode !== 'authored-app' ||
      !authoredPort ||
      !state.authoredReady ||
      state.stateStatus !== 'ready' ||
      !state.stateSnapshot ||
      state.stateRevision <= 0
    ) {
      return;
    }
    if (state.stateRevision < state.authoredLastPushedRev) {
      return;
    }
    state.authoredLastPushedRev = state.stateRevision;
    postAuthoredPortMessage('state', 'shell:state-' + state.stateRevision, {
      state: state.stateSnapshot,
      revision: state.stateRevision,
    });
  }

  function fallbackAuthoredToTypedCard(reasonMessage) {
    if (state.cardMode !== 'authored-app') return;
    retireActiveProposal();
    if (state.pendingReview && state.pendingReview.correlationId) {
      postAuthoredPortMessage('declined', state.pendingReview.correlationId, {
        reason: 'fallback',
      });
    }
    teardownAuthoredFrame();
    state.cardMode = 'typed-app';
    state.authoredReady = false;
    state.authoredBridgeMountId = '';
    state.authoredFrameGen = 0;
    state.authoredLastPushedRev = 0;
    state.pendingReview = null;
    state.reviewOpen = false;
    state.phase = 'idle';
    // Always clear per-action skip opt-outs on every exit from the authored mount.
    state.skipConfirmationByAction = Object.create(null);
    if (reasonMessage) {
      state.statusMessage = reasonMessage;
      state.liveAnnouncement = reasonMessage;
    }
    ensureTypedCardElement();
    setInteractiveVisible(true);
    renderCard();
  }

  function handleAuthoredPortMessage(expectedGen, expectedMountId, expectedFrameGen, ev) {
    if (expectedGen !== generation || !authoredPort) return;
    var msg = ev && ev.data;
    if (!isPlainObject(msg)) return;
    if (msg.mountId !== expectedMountId || msg.generation !== expectedFrameGen) return;
    // App-only host: ignore review protocol or unknown protocols.
    if (msg.protocol !== 'scion.app.v1') return;

    if (msg.type === 'ready') {
      if (authoredReadyTimer !== null) {
        clearTimeout(authoredReadyTimer);
        authoredReadyTimer = null;
      }
      var payload = isPlainObject(msg.payload) ? msg.payload : {};
      var readyFile = typeof payload.file === 'string' ? payload.file : '';
      var allowedFile =
        readyFile === '' ||
        readyFile === 'srcdoc' ||
        readyFile === 'index.html' ||
        (state.authoredEntry && readyFile === state.authoredEntry);
      if (!allowedFile) {
        fallbackAuthoredToTypedCard('Unexpected authored frame entry; showing generic controls.');
        return;
      }
      state.authoredReady = true;
      pushStateToAuthoredFrame();
      renderCard();
      notifySizeChanged();
      return;
    }

    if (msg.type === 'propose') {
      var corrId = typeof msg.correlationId === 'string' ? msg.correlationId : '';
      if (!corrId) return;
      if (!state.authoredReady) {
        postAuthoredPortMessage('failed', corrId, { reason: 'not_ready' });
        return;
      }
      var prop = isPlainObject(msg.payload) ? msg.payload : {};
      var actionName = typeof prop.action === 'string' ? prop.action.trim() : '';
      var rawInput = isPlainObject(prop.input) ? prop.input : {};

      if (state.submitting || state.reviewOpen || state.pendingReview) {
        postAuthoredPortMessage('declined', corrId, { reason: 'busy' });
        return;
      }
      var action = state.typedActionsByName[actionName];
      if (!action || !typedKit) {
        postAuthoredPortMessage('failed', corrId, { reason: 'unknown_action' });
        return;
      }
      var checked = typedKit.validateTypedInput(rawInput, action.input);
      if (!checked.ok) {
        postAuthoredPortMessage('failed', corrId, { reason: 'invalid_input' });
        return;
      }
      if (!canRunNow()) {
        postAuthoredPortMessage('failed', corrId, { reason: 'unavailable' });
        return;
      }

      // Policy is pinned strictly from server-loaded manifest actions; never read from iframe propose.
      var policy = resolveActionConfirmationPolicy(action);
      if (policy === 'none') {
        if (isPromptFreeBurstLimited()) {
          // Decline with rate_limited, preserve skipConfirmationByAction, no prompt/dispatch/replay.
          postAuthoredPortMessage('declined', corrId, { reason: 'rate_limited' });
          rateLimitPromptFreeNoneDispatch(action.label);
          return;
        }
        recordPromptFreeDispatch();
        submitActionInternal(action.name, checked.value, false, true, corrId);
        return;
      }
      if (policy === 'default' && state.skipConfirmationByAction[action.name] === true) {
        if (!isPromptFreeBurstLimited()) {
          recordPromptFreeDispatch();
          submitActionInternal(action.name, checked.value, true, true, corrId);
          return;
        }
        tripPromptFreeBurstCircuitBreaker();
      }

      state.pendingReview = {
        actionName: action.name,
        actionLabel: action.label,
        input: checked.value,
        inputFields: formatInputFieldsForReview(checked.value),
        bindingSnapshot: state.signedToken,
        digestSnapshot: state.digest,
        stateRevisionSnapshot: state.stateRevision,
        correlationId: corrId,
      };
      state.reviewOpen = true;
      state.phase = 'review';
      renderCard();
      var confirmBtn = document.getElementById('authored-review-confirm-btn');
      if (confirmBtn && typeof confirmBtn.focus === 'function') {
        confirmBtn.focus();
      }
    }
  }

  function onAuthoredCancelIntent() {
    var pr = state.pendingReview;
    state.pendingReview = null;
    state.reviewOpen = false;
    state.phase = 'idle';
    if (pr && pr.correlationId) {
      postAuthoredPortMessage('declined', pr.correlationId, { reason: 'cancelled' });
    }
    state.statusMessage = 'Action cancelled.';
    state.liveAnnouncement = state.statusMessage;
    renderCard();
  }

  function onAuthoredConfirmIntent() {
    if (state.submitting || !typedKit) return;
    var pr = state.pendingReview;
    var skipEl = document.getElementById('authored-review-skip-input');
    var wantSkip = Boolean(skipEl && skipEl.checked);
    state.pendingReview = null;
    state.reviewOpen = false;

    if (!pr || !canRunNow()) {
      if (pr && pr.correlationId) {
        postAuthoredPortMessage('declined', pr.correlationId, { reason: 'unavailable' });
      }
      state.phase = 'idle';
      state.statusMessage = 'Review is no longer valid. Please review and try again.';
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }

    if (
      state.signedToken !== pr.bindingSnapshot ||
      state.digest !== pr.digestSnapshot ||
      state.stateRevision !== pr.stateRevisionSnapshot
    ) {
      if (pr.correlationId) {
        postAuthoredPortMessage('declined', pr.correlationId, { reason: 'stale_state' });
      }
      state.phase = 'idle';
      state.statusMessage =
        'App state or session binding changed while reviewing. Please review again before submitting.';
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }

    var action = state.typedActionsByName[pr.actionName];
    if (!action) {
      if (pr.correlationId) {
        postAuthoredPortMessage('failed', pr.correlationId, { reason: 'unknown_action' });
      }
      state.phase = 'idle';
      renderCard();
      return;
    }
    var checked = typedKit.validateTypedInput(pr.input, action.input);
    if (!checked.ok) {
      if (pr.correlationId) {
        postAuthoredPortMessage('failed', pr.correlationId, { reason: 'invalid_input' });
      }
      state.phase = 'idle';
      state.statusMessage = checked.error;
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }

    var policy = resolveActionConfirmationPolicy(action);
    var effectiveWantSkip =
      policy === 'default' && Boolean(skipEl && !skipEl.disabled && wantSkip);
    submitActionInternal(action.name, checked.value, effectiveWantSkip, true, pr.correlationId);
  }

  function mountAuthoredApp(gen) {
    teardownAuthoredFrame();
    var mount = document.getElementById('interactive-mount');
    if (mount) mount.hidden = true;
    var note = document.getElementById('preview-only-note');
    if (note) note.hidden = true;
    var authoredMount = document.getElementById('authored-app-mount');
    var slot = document.getElementById('authored-frame-slot');
    if (!authoredMount || !slot || typeof MessageChannel !== 'function') {
      fallbackAuthoredToTypedCard('Isolated frame bridge unavailable; showing generic controls.');
      return;
    }

    authoredMount.hidden = false;
    var iframe = document.createElement('iframe');
    iframe.className = 'authored-app-frame';
    iframe.setAttribute('sandbox', 'allow-scripts');
    iframe.setAttribute('referrerpolicy', 'no-referrer');
    iframe.title = state.title || 'Scion interactive app';

    var initialLoadHandled = false;
    iframe.addEventListener('load', function () {
      if (gen !== generation || authoredIframeEl !== iframe) return;
      if (initialLoadHandled) {
        // Retire the authored mount on any unexpected second load: clear pending
        // confirmation and per-action skip opt-outs and require a fresh trusted mount.
        fallbackAuthoredToTypedCard(
          'Authored frame reloaded unexpectedly; pending confirmation and opt-outs were cleared. Reopen this app for a fresh authored mount or use generic controls.'
        );
        return;
      }
      initialLoadHandled = true;
      if (!iframe.contentWindow) {
        fallbackAuthoredToTypedCard(
          'Authored frame window unavailable; showing generic controls.'
        );
        return;
      }
      if (authoredPort) {
        try {
          authoredPort.onmessage = null;
          authoredPort.close();
        } catch (_) {
          // ignore
        }
        authoredPort = null;
      }
      var channel = new MessageChannel();
      var bridgeMountId = generateUUID() || 'authored-' + gen + '-' + Date.now();
      var frameGen = ++authoredFrameGenCounter;
      authoredPort = channel.port1;
      state.authoredBridgeMountId = bridgeMountId;
      state.authoredFrameGen = frameGen;
      state.authoredReady = false;
      state.authoredLastPushedRev = 0;

      authoredPort.onmessage = function (ev) {
        handleAuthoredPortMessage(gen, bridgeMountId, frameGen, ev);
      };
      authoredPort.start();

      try {
        iframe.contentWindow.postMessage(
          {
            type: 'scion.app.v1:bootstrap',
            mountId: bridgeMountId,
            generation: frameGen,
            theme: currentHostTheme,
            tokens: buildCurrentAuthoredThemeTokens(),
            channels: ['app'],
          },
          '*',
          [channel.port2]
        );
      } catch (_) {
        fallbackAuthoredToTypedCard(
          'Could not bootstrap authored frame; showing generic controls.'
        );
      }
    });

    authoredReadyTimer = setTimeout(function () {
      authoredReadyTimer = null;
      if (gen !== generation || state.cardMode !== 'authored-app' || state.authoredReady) return;
      fallbackAuthoredToTypedCard('Authored view did not initialize in time; showing generic controls.');
    }, AUTHORED_READY_TIMEOUT_MS);

    authoredIframeEl = iframe;
    iframe.srcdoc = state.authoredSrcdocHtml;
    slot.appendChild(iframe);
    renderCard();
    notifySizeChanged();
  }

  function ensureCardElement() {
    var mount = document.getElementById('interactive-mount');
    if (!mount) return null;
    if (typedCardEl) unmountCards();
    if (!cardEl) {
      cardEl = document.createElement('scion-status-check-card');
      cardEl.addEventListener('scion-check-run', onRunIntent);
      cardEl.addEventListener('scion-check-cancel', onCancelIntent);
      cardEl.addEventListener('scion-check-confirm', onConfirmIntent);
      cardEl.addEventListener('scion-check-restore-review', onRestoreReviewIntent);
      cardEl.addEventListener('scion-check-refresh', onRefreshIntent);
      cardEl.addEventListener('scion-check-inspect', onInspectIntent);
      mount.appendChild(cardEl);
    }
    return cardEl;
  }

  function ensureTypedCardElement() {
    var mount = document.getElementById('interactive-mount');
    if (!mount) return null;
    if (cardEl) unmountCards();
    if (!typedCardEl) {
      typedCardEl = document.createElement('scion-typed-app-card');
      typedCardEl.addEventListener('scion-app-run', onTypedRunIntent);
      typedCardEl.addEventListener('scion-app-cancel', onTypedCancelIntent);
      typedCardEl.addEventListener('scion-app-confirm', onTypedConfirmIntent);
      typedCardEl.addEventListener('scion-app-restore-review', onTypedRestoreReviewIntent);
      typedCardEl.addEventListener('scion-app-reload', onTypedReloadIntent);
      typedCardEl.addEventListener('scion-app-refresh', onRefreshIntent);
      typedCardEl.addEventListener('scion-app-inspect', onInspectIntent);
      mount.appendChild(typedCardEl);
    }
    return typedCardEl;
  }

  function hasValidBindingNow() {
    var titleEl = document.getElementById('app-title');
    var titleMatches = !titleEl || titleEl.textContent === state.visiblePinnedTitle;
    return Boolean(
      !state.accessDenied &&
        state.artifactId &&
        state.seq > 0 &&
        state.boundArtifactId === state.artifactId &&
        state.boundSeq === state.seq &&
        state.visiblePinnedSeq === state.seq &&
        state.visiblePinnedTitle === state.title &&
        titleMatches &&
        state.signedToken &&
        state.digest &&
        state.expiresAtMs > Date.now() &&
        state.ownerAvailability === 'available'
    );
  }

  function canRunNow() {
    if (state.cardMode === 'typed-app' || state.cardMode === 'authored-app') {
      return hasValidBindingNow() && state.typedActions.length > 0;
    }
    return hasValidBindingNow() && Boolean(state.matchedAction);
  }

  function renderAuthoredShellChrome() {
    var statusEl = document.getElementById('authored-status');
    if (statusEl) {
      if (state.accessDenied) {
        statusEl.textContent = state.reauthMessage || 'Access unavailable.';
      } else if (state.statusMessage) {
        statusEl.textContent = state.statusMessage;
      } else if (state.syncMessage) {
        statusEl.textContent = state.syncMessage;
      } else if (!state.authoredReady) {
        statusEl.textContent = 'Connecting authored app view…';
      } else if (state.stateRevision > 0) {
        statusEl.textContent =
          'Connected · v' + state.seq + ' · state rev ' + state.stateRevision;
      } else {
        statusEl.textContent = 'Connected · v' + state.seq;
      }
    }

    var reloadBtn = document.getElementById('authored-reload-btn');
    if (reloadBtn) {
      reloadBtn.disabled = state.accessDenied || state.syncState === 'reloading';
    }

    var skipBanner = document.getElementById('authored-skip-banner');
    if (skipBanner) {
      var skippedLabels = [];
      for (var sIdx = 0; sIdx < state.typedActions.length; sIdx++) {
        var act = state.typedActions[sIdx];
        if (
          resolveActionConfirmationPolicy(act) === 'default' &&
          state.skipConfirmationByAction[act.name] === true
        ) {
          skippedLabels.push(act.label || act.name);
        }
      }
      if (skippedLabels.length > 0 && !state.accessDenied) {
        var skipTextEl = document.getElementById('authored-skip-text');
        if (skipTextEl) {
          skipTextEl.textContent =
            'Confirmation off for: ' +
            skippedLabels.join(', ') +
            ' (this mount only) — clicks dispatch immediately.';
        }
        skipBanner.hidden = false;
      } else {
        skipBanner.hidden = true;
      }
    }

    var reviewBar = document.getElementById('authored-review-bar');
    if (reviewBar) {
      if (state.reviewOpen && state.pendingReview && !state.accessDenied) {
        var titleEl = document.getElementById('authored-review-title');
        if (titleEl) {
          titleEl.textContent = 'Confirm action: ' + state.pendingReview.actionLabel;
        }
        var skipLabelEl = document.getElementById('authored-review-skip-label');
        if (skipLabelEl) {
          skipLabelEl.textContent =
            'Skip confirmation for ' +
            state.pendingReview.actionLabel +
            ' while this board is open';
        }
        var detailsEl = document.getElementById('authored-review-details');
        if (detailsEl) {
          var parts = [];
          var fields = state.pendingReview.inputFields || [];
          for (var i = 0; i < fields.length; i++) {
            parts.push(fields[i].key + '=' + fields[i].value);
          }
          var inputSummary = parts.length > 0 ? parts.join(', ') : '{}';
          var ownerPart = state.ownerDisplayName ? ' · owner ' + state.ownerDisplayName : '';
          detailsEl.textContent =
            state.pendingReview.actionName +
            ' (' +
            inputSummary +
            ') on v' +
            state.seq +
            ownerPart;
        }
        var prAction = state.typedActionsByName[state.pendingReview.actionName];
        var prPolicy = resolveActionConfirmationPolicy(prAction);
        var allowSkip = prPolicy === 'default';
        var skipEl = document.getElementById('authored-review-skip-input');
        if (skipEl) {
          skipEl.checked = false;
          skipEl.disabled = !allowSkip;
          skipEl.hidden = !allowSkip;
          if (skipEl.parentNode) {
            skipEl.parentNode.hidden = !allowSkip;
          }
        }
        var confirmBtn = document.getElementById('authored-review-confirm-btn');
        if (confirmBtn) confirmBtn.disabled = state.submitting || !canRunNow();
        reviewBar.hidden = false;
      } else {
        reviewBar.hidden = true;
      }
    }
    notifySizeChanged();
  }

  function renderCard() {
    if (state.cardMode === 'authored-app') {
      renderAuthoredShellChrome();
      return;
    }
    if (state.cardMode === 'typed-app') {
      if (!typedCardEl) return;
      typedCardEl.model = {
        title: state.title,
        version: state.seq,
        owner: state.ownerDisplayName,
        availability: state.ownerAvailability,
        phase: state.phase,
        canRun: canRunNow(),
        canReload: !state.accessDenied && state.typedActions.length > 0,
        canRecover: !state.accessDenied && state.typedActions.length > 0,
        actions: state.typedActions,
        stateStatus: state.stateStatus,
        stateScope: state.stateScope,
        stateRevision: state.stateRevision,
        stateSnapshot: state.stateSnapshot,
        syncState: state.syncState,
        syncMessage: state.syncMessage,
        reviewOpen: state.reviewOpen,
        pendingReview: state.pendingReview
          ? {
              actionName: state.pendingReview.actionName,
              actionLabel: state.pendingReview.actionLabel,
              inputFields: state.pendingReview.inputFields,
            }
          : null,
        skipConfirmationByAction: state.skipConfirmationByAction,
        recentChecks: state.recentChecks,
        recentChecksLoaded: state.recentChecksLoaded,
        recentChecksLoading: state.recentChecksLoading,
        recentChecksEmptyMessage:
          'No matching requests in the last five requests for this version.',
        recentChecksError: state.recentChecksError,
        recentChecksNotice: 'Showing up to 5 recent requests for this version.',
        selectedCheckKey: state.selectedCheckKey,
        selectedResult: state.selectedResult,
        statusMessage: state.statusMessage,
        liveAnnouncement: state.liveAnnouncement,
        accessDenied: state.accessDenied,
        reauthMessage: state.reauthMessage,
      };
      notifySizeChanged();
      return;
    }

    if (!cardEl) return;
    var matchedPolicy = resolveActionConfirmationPolicy(state.matchedAction);
    cardEl.model = {
      title: state.title,
      version: state.seq,
      owner: state.ownerDisplayName,
      actionLabel: state.matchedAction ? state.matchedAction.label : 'Check status',
      availability: state.ownerAvailability,
      phase: state.phase,
      canRun: canRunNow(),
      canRecover: !state.accessDenied && Boolean(state.matchedAction),
      allowSkipConfirmation: matchedPolicy !== 'always',
      skipConfirmationActive: matchedPolicy === 'default' && state.skipConfirmationActive,
      reviewOpen: state.reviewOpen,
      reviewInputSummary: '{}',
      recentChecks: state.recentChecks,
      recentChecksLoaded: state.recentChecksLoaded,
      recentChecksLoading: state.recentChecksLoading,
      recentChecksEmptyMessage: 'No matching check in the last five requests for this version',
      recentChecksError: state.recentChecksError,
      recentChecksNotice: 'Showing up to 5 recent checks for this version.',
      selectedCheckKey: state.selectedCheckKey,
      selectedResult: state.selectedResult,
      statusMessage: state.statusMessage,
      liveAnnouncement: state.liveAnnouncement,
      accessDenied: state.accessDenied,
      reauthMessage: state.reauthMessage,
    };
    notifySizeChanged();
  }

  function scheduleBindingExpiry(gen, expiresAtMs) {
    if (expiryTimer !== null) {
      clearTimeout(expiryTimer);
      expiryTimer = null;
    }
    var delay = Math.max(0, expiresAtMs - Date.now());
    expiryTimer = setTimeout(function () {
      if (gen !== generation) return;
      state.signedToken = '';
      state.expiresAtMs = 0;
      state.boundArtifactId = '';
      state.boundSeq = 0;
      state.skipConfirmationActive = false;
      state.skipConfirmationByAction = Object.create(null);
      state.promptFreeDispatchTimestamps = [];
      if (state.pendingReview && state.pendingReview.correlationId) {
        postAuthoredPortMessage('declined', state.pendingReview.correlationId, {
          reason: 'unavailable',
        });
      }
      state.pendingReview = null;
      state.reviewOpen = false;
      state.statusMessage =
        state.cardMode === 'typed-app'
          ? 'Session binding expired. Reload state or reopen this card to run another action.'
          : 'Session binding expired. Reopen this card to run a new check.';
      state.liveAnnouncement = state.statusMessage;
      renderCard();
    }, delay);
  }

  function applyBindingFromLoaded(gen, loaded) {
    var rawBinding = loaded.binding;
    var signedToken = typeof rawBinding === 'string' ? rawBinding : '';
    var expMs = typeof loaded.expiresAt === 'string' ? Date.parse(loaded.expiresAt) : NaN;
    var valid =
      loaded.enabled === true &&
      typeof loaded.digest === 'string' &&
      loaded.digest.length > 0 &&
      signedToken.length > 0 &&
      signedToken.split('.').length === 3 &&
      isFinite(expMs) &&
      expMs > Date.now();

    if (valid) {
      var bindingChanged = state.signedToken !== '' && state.signedToken !== signedToken;
      state.signedToken = signedToken;
      state.expiresAtMs = expMs;
      state.boundArtifactId = state.artifactId;
      state.boundSeq = loaded.seq;
      scheduleBindingExpiry(gen, expMs);
      if (bindingChanged && state.reviewOpen) {
        if (state.pendingReview && state.pendingReview.correlationId) {
          postAuthoredPortMessage('declined', state.pendingReview.correlationId, {
            reason: 'stale_state',
          });
        }
        state.pendingReview = null;
        state.reviewOpen = false;
        state.phase = 'idle';
      }
      return true;
    }
    state.signedToken = '';
    state.expiresAtMs = 0;
    state.boundArtifactId = '';
    state.boundSeq = 0;
    if (state.reviewOpen) {
      if (state.pendingReview && state.pendingReview.correlationId) {
        postAuthoredPortMessage('declined', state.pendingReview.correlationId, {
          reason: 'unavailable',
        });
      }
      state.pendingReview = null;
      state.reviewOpen = false;
      state.phase = 'idle';
    }
    return false;
  }

  function applyLoadedStateSnapshot(loaded, reason, expectedMinRev) {
    if (loaded.stateScope !== 'shared') {
      if (state.stateRevision === 0) {
        state.stateStatus = 'unknown';
        state.stateScope = '';
        state.stateSnapshot = null;
        state.syncState = 'synced';
        state.syncMessage = '';
      }
      return;
    }

    state.stateScope = 'shared';
    var hasStateObj = loaded.state !== undefined && loaded.state !== null;
    if (hasStateObj) {
      var validFlat = typedKit && typedKit.isFlatScalarState(loaded.state);
      var validRev = Number.isSafeInteger(loaded.stateRevision) && loaded.stateRevision > 0;
      if (!validFlat || !validRev) {
        if (state.stateRevision === 0) {
          state.stateStatus = 'unknown';
          state.stateSnapshot = null;
        }
        state.syncState = 'pending_sync';
        state.syncMessage = 'Shared state snapshot could not be verified. Use Reload state to check again.';
        return;
      }

      if (loaded.stateRevision < state.stateRevision) {
        // Never regress the snapshot revision within a mount.
        state.syncState = 'pending_sync';
        state.syncMessage =
          'Received an older state revision; keeping current snapshot. Use Reload state to check again.';
        return;
      }

      var dataChanged =
        loaded.stateRevision !== state.stateRevision ||
        JSON.stringify(loaded.state) !== JSON.stringify(state.stateSnapshot);
      if (dataChanged && state.reviewOpen) {
        if (state.pendingReview && state.pendingReview.correlationId) {
          postAuthoredPortMessage('declined', state.pendingReview.correlationId, {
            reason: 'stale_state',
          });
        }
        state.pendingReview = null;
        state.reviewOpen = false;
        state.phase = 'idle';
      }

      state.stateStatus = 'ready';
      state.stateSnapshot = loaded.state;
      state.stateRevision = loaded.stateRevision;

      if (reason === 'post-complete' && expectedMinRev > 0 && loaded.stateRevision <= expectedMinRev) {
        state.syncState = 'pending_sync';
        state.syncMessage =
          'Action completed, but shared state revision has not advanced yet. Use Reload state to recheck.';
      } else {
        state.syncState = 'synced';
        state.syncMessage = '';
      }
      pushStateToAuthoredFrame();
      return;
    }

    // State absent on a shared-state app: never regress from a known positive revision.
    if (state.stateRevision > 0) {
      state.syncState = 'pending_sync';
      state.syncMessage =
        'Shared state snapshot was not returned on reload; keeping current snapshot. Use Reload state to recheck.';
      return;
    }

    state.stateStatus = 'empty_declared';
    state.stateSnapshot = null;
    state.stateRevision = 0;
    if (reason === 'post-complete') {
      state.syncState = 'pending_sync';
      state.syncMessage =
        'Action completed; shared state snapshot is not yet visible. Use Reload state to recheck.';
    } else {
      state.syncState = 'synced';
      state.syncMessage = '';
    }
  }

  function reloadAppLoad(reason, expectedMinRev) {
    if (state.accessDenied || (state.cardMode !== 'typed-app' && state.cardMode !== 'authored-app')) {
      return;
    }
    var gen = generation;
    var myLoadSeq = ++loadSeq;
    var pinnedArtifactId = state.artifactId;
    var pinnedSeq = state.seq;
    var pinnedDigest = state.digest;
    var pinnedMountId = state.mountId;

    state.syncState = 'reloading';
    state.syncMessage = 'Refreshing shared state…';
    renderCard();

    callTool(
      'app_load',
      buildAppLoadArgs({
        artifact_id: pinnedArtifactId,
        seq: pinnedSeq,
        mount_id: pinnedMountId,
      })
    ).then(
      function (res) {
        if (gen !== generation || myLoadSeq !== loadSeq) return;

        if (!res || res.isError) {
          var errText = extractToolText(res);
          if (isAccessLossMessage(errText)) {
            clearPrivateStateForAccessLoss(
              'Access or resource is unavailable. Reauthorize to continue.'
            );
            return;
          }
          state.syncState = 'error';
          state.syncMessage = errText || 'Could not reload shared state. Use Reload state to try again.';
          renderCard();
          return;
        }

        var loaded = res._meta && res._meta['scion/app'];
        if (!loaded || typeof loaded !== 'object') {
          state.syncState = 'error';
          state.syncMessage = 'Received an invalid reload response. Use Reload state to try again.';
          renderCard();
          return;
        }

        // Within a mount, require matching pinned identity (seq) and manifest digest.
        if (loaded.seq !== pinnedSeq || loaded.digest !== pinnedDigest) {
          retireActiveProposal();
          if (state.pendingReview && state.pendingReview.correlationId) {
            postAuthoredPortMessage('declined', state.pendingReview.correlationId, {
              reason: 'stale_state',
            });
          }
          state.signedToken = '';
          state.expiresAtMs = 0;
          state.pendingReview = null;
          state.reviewOpen = false;
          state.skipConfirmationByAction = Object.create(null);
          state.promptFreeDispatchTimestamps = [];
          state.syncState = 'error';
          state.syncMessage =
            'App version or manifest digest changed. Reopen this app to continue.';
          state.liveAnnouncement = state.syncMessage;
          renderCard();
          return;
        }

        state.ownerDisplayName =
          typeof loaded.ownerDisplayName === 'string' ? loaded.ownerDisplayName : state.ownerDisplayName;
        state.ownerAvailability =
          typeof loaded.ownerAvailability === 'string' ? loaded.ownerAvailability : '';

        applyBindingFromLoaded(gen, loaded);
        applyLoadedStateSnapshot(loaded, reason, expectedMinRev);
        renderCard();
      },
      function () {
        if (gen !== generation || myLoadSeq !== loadSeq) return;
        state.syncState = 'error';
        state.syncMessage = 'Connection interrupted while reloading shared state. Use Reload state to try again.';
        renderCard();
      }
    );
  }

  // --- Status-check card handlers (preserved internal diagnostic path) ---

  function onRunIntent() {
    if (state.submitting || state.reviewOpen || !canRunNow()) return;
    var policy = resolveActionConfirmationPolicy(state.matchedAction);
    if (policy === 'none') {
      if (isPromptFreeBurstLimited()) {
        rateLimitPromptFreeNoneDispatch(
          state.matchedAction ? state.matchedAction.label : 'This action'
        );
        return;
      }
      recordPromptFreeDispatch();
      submitStatusCheckAction(false);
      return;
    }
    if (policy === 'default' && state.skipConfirmationActive) {
      if (!isPromptFreeBurstLimited()) {
        recordPromptFreeDispatch();
        submitStatusCheckAction(true);
        return;
      }
      tripPromptFreeBurstCircuitBreaker();
    }
    state.reviewOpen = true;
    state.phase = 'review';
    renderCard();
  }

  function onCancelIntent() {
    // Cancel sends zero calls and discards the draft skip choice.
    state.reviewOpen = false;
    state.phase = 'idle';
    renderCard();
  }

  function onConfirmIntent(ev) {
    if (state.submitting || !canRunNow()) return;
    var policy = resolveActionConfirmationPolicy(state.matchedAction);
    var wantSkip = policy === 'default' && Boolean(ev && ev.detail && ev.detail.skipConfirmation);
    state.reviewOpen = false;
    submitStatusCheckAction(wantSkip);
  }

  function onRestoreReviewIntent() {
    state.skipConfirmationActive = false;
    state.reviewOpen = false;
    state.statusMessage = 'Confirmation restored for this action.';
    state.liveAnnouncement = state.statusMessage;
    renderCard();
  }

  function submitStatusCheckAction(wantSkip) {
    if (!state.matchedAction) return;
    submitActionInternal(state.matchedAction.name, {}, wantSkip, false);
  }

  // --- Typed-app card handlers ---

  function formatInputFieldsForReview(inputObj) {
    var keys = Object.keys(inputObj).sort();
    var out = [];
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      out.push({ key: k, value: String(inputObj[k]) });
    }
    return out;
  }

  function onTypedRunIntent(ev) {
    if (state.submitting || state.reviewOpen || state.pendingReview || !canRunNow() || !typedKit) {
      return;
    }
    var detail = ev && ev.detail ? ev.detail : null;
    if (!detail || typeof detail.action !== 'string') return;
    var action = state.typedActionsByName[detail.action];
    if (!action) return;

    var checked = typedKit.validateTypedInput(detail.input, action.input);
    if (!checked.ok) {
      state.statusMessage = checked.error;
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }

    var policy = resolveActionConfirmationPolicy(action);
    if (policy === 'none') {
      if (isPromptFreeBurstLimited()) {
        rateLimitPromptFreeNoneDispatch(action.label);
        return;
      }
      recordPromptFreeDispatch();
      submitActionInternal(action.name, checked.value, false, true);
      return;
    }
    if (policy === 'default' && state.skipConfirmationByAction[action.name] === true) {
      if (!isPromptFreeBurstLimited()) {
        recordPromptFreeDispatch();
        submitActionInternal(action.name, checked.value, true, true);
        return;
      }
      tripPromptFreeBurstCircuitBreaker();
    }

    state.pendingReview = {
      actionName: action.name,
      actionLabel: action.label,
      input: checked.value,
      inputFields: formatInputFieldsForReview(checked.value),
      bindingSnapshot: state.signedToken,
      digestSnapshot: state.digest,
      stateRevisionSnapshot: state.stateRevision,
    };
    state.reviewOpen = true;
    state.phase = 'review';
    renderCard();
  }

  function onTypedCancelIntent() {
    // Cancel sends zero calls and discards the draft skip choice.
    state.pendingReview = null;
    state.reviewOpen = false;
    state.phase = 'idle';
    renderCard();
  }

  function onTypedConfirmIntent(ev) {
    if (state.submitting || !typedKit) return;
    var pr = state.pendingReview;
    state.pendingReview = null;
    state.reviewOpen = false;

    if (!pr || !canRunNow()) {
      state.phase = 'idle';
      state.statusMessage = 'Review is no longer valid. Please review and try again.';
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }

    // Revalidate captured action, input, binding, digest, and state revision at confirm.
    if (
      state.signedToken !== pr.bindingSnapshot ||
      state.digest !== pr.digestSnapshot ||
      state.stateRevision !== pr.stateRevisionSnapshot
    ) {
      state.phase = 'idle';
      state.statusMessage =
        'App state or session binding changed while reviewing. Please review again before submitting.';
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }

    var action = state.typedActionsByName[pr.actionName];
    if (!action) {
      state.phase = 'idle';
      renderCard();
      return;
    }
    var checked = typedKit.validateTypedInput(pr.input, action.input);
    if (!checked.ok) {
      state.phase = 'idle';
      state.statusMessage = checked.error;
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }

    var policy = resolveActionConfirmationPolicy(action);
    var wantSkip = policy === 'default' && Boolean(ev && ev.detail && ev.detail.skipConfirmation);
    submitActionInternal(action.name, checked.value, wantSkip, true);
  }

  function onTypedRestoreReviewIntent(ev) {
    var actionName = ev && ev.detail && typeof ev.detail.action === 'string' ? ev.detail.action : '';
    if (actionName) {
      delete state.skipConfirmationByAction[actionName];
    } else {
      state.skipConfirmationByAction = Object.create(null);
    }
    state.pendingReview = null;
    state.reviewOpen = false;
    state.statusMessage = 'Confirmation restored for this action.';
    state.liveAnnouncement = state.statusMessage;
    renderCard();
  }

  function onTypedReloadIntent() {
    reloadAppLoad('manual', state.stateRevision);
  }

  // --- Shared submission, recovery, and wait observation ---

  function submitActionInternal(actionName, inputObj, wantSkip, isTypedMode, proposalCorrelationId) {
    if (state.submitting || !canRunNow()) {
      if (proposalCorrelationId) {
        postAuthoredPortMessage('failed', proposalCorrelationId, { reason: 'unavailable' });
      }
      return;
    }
    var gen = generation;
    var opId = generateUUID();
    if (!opId) {
      if (proposalCorrelationId) {
        postAuthoredPortMessage('failed', proposalCorrelationId, { reason: 'internal' });
      }
      state.phase = 'failed';
      state.statusMessage = 'Cannot submit action without a secure random UUID generator.';
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }
    var submittedSeq = state.seq;
    var submittedCardMode = state.cardMode;
    var submittedFrameGen = state.authoredFrameGen;
    var submittedActionPolicy = resolveActionConfirmationPolicy(resolveActionDescriptor(actionName));
    var effectiveWantSkip = submittedActionPolicy === 'default' && Boolean(wantSkip);
    retireActiveProposal();
    var proposal = null;
    if (proposalCorrelationId && state.cardMode === 'authored-app') {
      proposal = {
        correlationId: proposalCorrelationId,
        port: authoredPort,
        bridgeMountId: state.authoredBridgeMountId,
        frameGen: state.authoredFrameGen,
        mountId: state.mountId,
        artifactId: state.artifactId,
        seq: state.seq,
        digest: state.digest,
        requestId: '',
        acceptedSent: false,
        terminalSent: false,
        retired: false,
      };
      activeProposal = proposal;
    }

    state.submitting = true;
    state.phase = 'submitting';
    state.statusMessage = isTypedMode ? 'Submitting action…' : 'Submitting check…';
    state.liveAnnouncement = state.statusMessage;
    renderCard();

    var actionArgs = {
      artifact_id: state.artifactId,
      mount_id: state.mountId,
      operation_id: opId,
      action: actionName,
      input: inputObj,
    };
    actionArgs['binding'] = state.signedToken;
    callTool('app_action', actionArgs).then(
      function (res) {
        if (gen !== generation) return;
        state.submitting = false;

        if (!res || res.isError) {
          var errText = extractToolText(res);
          if (proposal) {
            emitProposalTerminal(proposal, 'failed', { reason: 'action_failed' });
          }
          if (isTypedMode) {
            delete state.skipConfirmationByAction[actionName];
          } else {
            state.skipConfirmationActive = false;
          }
          if (isAccessLossMessage(errText)) {
            clearPrivateStateForAccessLoss(
              'Access or resource is unavailable. Reauthorize to continue.'
            );
            return;
          }
          if (isBindingInvalidationMessage(errText)) {
            state.signedToken = '';
            state.expiresAtMs = 0;
            state.pendingReview = null;
            state.reviewOpen = false;
          }
          // Invalidate list on uncertain/failed submit and expose Refresh.
          listSeq++;
          state.recentChecksLoaded = false;
          state.phase = 'failed';
          state.statusMessage =
            errText || (isTypedMode ? 'Could not submit action.' : 'Could not submit check.');
          state.liveAnnouncement = state.statusMessage;
          renderCard();
          return;
        }

        var meta = res._meta && res._meta['scion/app'];
        var validAcceptance =
          meta &&
          typeof meta.id === 'string' &&
          meta.id.length > 0 &&
          meta.seq === submittedSeq &&
          typeof meta.state === 'string' &&
          meta.state.length > 0 &&
          typeof meta.revision === 'number' &&
          meta.revision > 0 &&
          typeof meta.deadline === 'string' &&
          meta.deadline.length > 0;

        // Invalidate list & outstanding list reads on acceptance or malformed acceptance.
        listSeq++;
        state.recentChecksLoaded = false;

        if (!validAcceptance) {
          if (proposal) {
            emitProposalTerminal(proposal, 'failed', { reason: 'unknown_outcome' });
          }
          if (isTypedMode) {
            delete state.skipConfirmationByAction[actionName];
          } else {
            state.skipConfirmationActive = false;
          }
          state.phase = 'unknown';
          state.statusMessage =
            'Submission outcome is unknown. Refresh recent activity to verify before trying again.';
          state.liveAnnouncement = state.statusMessage;
          renderCard();
          return;
        }

        var stillOriginatingFrame =
          submittedCardMode === 'authored-app'
            ? state.cardMode === 'authored-app' && state.authoredFrameGen === submittedFrameGen
            : state.cardMode === submittedCardMode;

        var observedProposal = null;
        if (proposal && stillOriginatingFrame && isProposalLive(proposal)) {
          proposal.requestId = meta.id;
          if (emitProposalAccepted(proposal)) {
            observedProposal = proposal;
          }
        } else if (proposal) {
          proposal.retired = true;
          if (activeProposal === proposal) {
            activeProposal = null;
          }
        }
        if (effectiveWantSkip && stillOriginatingFrame) {
          if (isTypedMode) {
            state.skipConfirmationByAction[actionName] = true;
          } else {
            state.skipConfirmationActive = true;
          }
        }
        state.phase = 'pending';
        state.statusMessage = isTypedMode
          ? 'Action accepted. Waiting for owner response…'
          : 'Check accepted. Waiting for owner response…';
        state.liveAnnouncement = state.statusMessage;
        var deadlineMs = Date.parse(meta.deadline);
        if (!isFinite(deadlineMs)) {
          deadlineMs = Date.now() + 60000;
        }
        renderCard();
        startObserve(gen, meta.id, actionName, meta.revision, deadlineMs, true, observedProposal);
      },
      function () {
        if (gen !== generation) return;
        state.submitting = false;
        if (proposal) {
          emitProposalTerminal(proposal, 'failed', { reason: 'transport_error' });
        }
        if (isTypedMode) {
          delete state.skipConfirmationByAction[actionName];
        } else {
          state.skipConfirmationActive = false;
        }
        listSeq++;
        state.recentChecksLoaded = false;
        state.phase = 'unknown';
        state.statusMessage =
          'Submission outcome is unknown due to a transport error. Refresh recent activity to verify.';
        state.liveAnnouncement = state.statusMessage;
        renderCard();
      }
    );
  }

  function resolveActionDescriptor(actionName) {
    if (state.cardMode === 'typed-app' || state.cardMode === 'authored-app') {
      return state.typedActionsByName[actionName] || null;
    }
    if (state.matchedAction && state.matchedAction.name === actionName) {
      return state.matchedAction;
    }
    return null;
  }

  function onRefreshIntent() {
    if (state.accessDenied) return;
    if (state.cardMode === 'typed-app' && state.typedActions.length === 0) return;
    if (state.cardMode !== 'typed-app' && !state.matchedAction) return;

    var gen = generation;
    var myListSeq = ++listSeq;
    state.recentChecksLoading = true;
    state.recentChecksError = '';
    renderCard();

    callTool('app_recent_checks', {
      artifact_id: state.artifactId,
      seq: state.seq,
    }).then(
      function (res) {
        if (gen !== generation || myListSeq !== listSeq) return;
        state.recentChecksLoading = false;

        if (!res || res.isError) {
          var errText = extractToolText(res);
          if (isAccessLossMessage(errText)) {
            clearPrivateStateForAccessLoss(
              'Access or resource is unavailable. Reauthorize to view recent activity.'
            );
            return;
          }
          state.recentChecksError = errText || 'Could not load recent requests.';
          renderCard();
          return;
        }

        var meta = res._meta && res._meta['scion/app'];
        var rawList = meta && Array.isArray(meta.requests) ? meta.requests : [];
        var filtered = [];
        var byKey = Object.create(null);

        for (var i = 0; i < rawList.length && filtered.length < 5; i++) {
          var r = rawList[i];
          if (!r || typeof r.id !== 'string' || !r.id) continue;
          if (r.seq !== state.seq) continue;
          var actDesc = resolveActionDescriptor(r.action);
          if (!actDesc) continue;
          var key = 'row-' + filtered.length;
          byKey[key] = {
            id: r.id,
            seq: r.seq,
            action: r.action,
            label: actDesc.label,
            state: typeof r.state === 'string' ? r.state : 'unknown',
            revision: typeof r.revision === 'number' ? r.revision : 0,
            createdAt: typeof r.createdAt === 'string' ? r.createdAt : '',
          };
          filtered.push({
            key: key,
            label: actDesc.label + ' #' + (filtered.length + 1),
            state: byKey[key].state,
            createdAtText: byKey[key].createdAt,
          });
        }

        state.recentChecks = filtered;
        state.recentByKey = byKey;
        state.recentChecksLoaded = true;
        // Never auto-select newest.
        renderCard();
      },
      function () {
        if (gen !== generation || myListSeq !== listSeq) return;
        state.recentChecksLoading = false;
        state.recentChecksError = 'Could not load recent requests.';
        renderCard();
      }
    );
  }

  function onInspectIntent(ev) {
    if (state.accessDenied) return;
    var key = ev && ev.detail && typeof ev.detail.key === 'string' ? ev.detail.key : '';
    var row = key ? state.recentByKey[key] : null;
    if (!row) return;
    var actDesc = resolveActionDescriptor(row.action);
    if (!actDesc) return;

    var gen = generation;
    state.selectedCheckKey = key;
    // Clear old detail immediately before reading.
    state.selectedResult = {
      label: actDesc.label,
      state: row.state,
      statusText: 'Loading request details…',
      fields: [],
      timedOut: false,
      canInspectAgain: false,
    };
    renderCard();
    // Inspect starts at after=0 and never emits proposal callbacks.
    startObserve(gen, row.id, row.action, 0, Date.now() + 60000, false, null);
  }

  function validateOutputForAction(actDesc, rawResult) {
    if (!actDesc) return null;
    if (state.cardMode === 'typed-app' || state.cardMode === 'authored-app') {
      return typedKit ? typedKit.validateTypedOutput(rawResult, actDesc.output) : null;
    }
    return kit ? kit.validateResultOutput(rawResult, actDesc.output) : null;
  }

  function startObserve(gen, requestId, actionName, initialAfter, deadlineMs, isActiveSubmit, proposal) {
    if (waitTimer !== null) {
      clearTimeout(waitTimer);
      waitTimer = null;
    }
    var mySelectSeq = ++selectSeq;
    var startedAt = Date.now();
    var cursor = initialAfter;
    var backoffMs = 250;
    var knownDeadlineMs = deadlineMs;
    var liveProposal = isActiveSubmit && proposal ? proposal : null;

    function pollOnce() {
      if (gen !== generation || mySelectSeq !== selectSeq) return;
      var actDesc = resolveActionDescriptor(actionName);
      var actLabel = actDesc ? actDesc.label : actionName;

      callTool('app_wait', {
        artifact_id: state.artifactId,
        request_id: requestId,
        after: cursor,
      }).then(
        function (res) {
          if (gen !== generation || mySelectSeq !== selectSeq) return;

          if (!res || res.isError) {
            var errText = extractToolText(res);
            if (isAccessLossMessage(errText)) {
              clearPrivateStateForAccessLoss(
                'Access or resource is unavailable. Reauthorize to view results.'
              );
              return;
            }
            state.selectedResult = {
              label: actLabel,
              state: 'failed',
              fields: [],
              errorMessage: errText || 'Could not read request result.',
              timedOut: false,
              canInspectAgain: false,
            };
            if (isActiveSubmit) {
              if (liveProposal) {
                emitProposalUncertain(liveProposal, 'transport_error', requestId);
                delete state.skipConfirmationByAction[actionName];
              }
              if (state.cardMode === 'authored-app') {
                state.phase = 'unknown';
                state.statusMessage =
                  'Could not confirm request outcome. Use Reload state to recheck without resubmitting.';
              } else {
                state.phase = 'failed';
                state.statusMessage = state.selectedResult.errorMessage;
              }
              state.liveAnnouncement = state.statusMessage;
            }
            renderCard();
            return;
          }

          var meta = res._meta && res._meta['scion/app'];
          if (meta && meta.timed_out === true) {
            var now = Date.now();
            var stopAt = Math.min(knownDeadlineMs, startedAt + 60000);
            if (now >= stopAt) {
              state.selectedResult = {
                label: actLabel,
                state: 'pending',
                statusText: 'Still waiting for owner response (wait timed out).',
                fields: [],
                timedOut: true,
                canInspectAgain: Boolean(state.selectedCheckKey),
              };
              if (isActiveSubmit) {
                if (liveProposal) {
                  emitProposalUncertain(liveProposal, 'timeout', requestId);
                  delete state.skipConfirmationByAction[actionName];
                }
                state.phase = 'timeout';
                state.statusMessage =
                  state.cardMode === 'authored-app'
                    ? 'Wait timed out. Use Reload state to recheck without resubmitting.'
                    : 'Wait timed out. Refresh recent activity to inspect again.';
                state.liveAnnouncement = state.statusMessage;
              }
              renderCard();
              return;
            }
            var delay = Math.min(backoffMs, Math.max(0, stopAt - now));
            backoffMs = Math.min(4000, backoffMs * 2);
            waitTimer = setTimeout(pollOnce, delay);
            return;
          }

          // Validate matching id, seq, action, and positive advancing revision.
          if (
            !meta ||
            meta.id !== requestId ||
            meta.seq !== state.seq ||
            meta.action !== actionName ||
            typeof meta.revision !== 'number' ||
            meta.revision <= 0 ||
            meta.revision <= cursor
          ) {
            state.selectedResult = {
              label: actLabel,
              state: 'unknown',
              fields: [],
              errorMessage: 'Received an unexpected response for this request.',
              timedOut: false,
              canInspectAgain: Boolean(state.selectedCheckKey),
            };
            if (isActiveSubmit) {
              if (liveProposal) {
                emitProposalUncertain(liveProposal, 'unknown_outcome', requestId);
                delete state.skipConfirmationByAction[actionName];
              }
              if (state.cardMode === 'authored-app') {
                state.phase = 'unknown';
                state.statusMessage =
                  'Received an unexpected wait response. Use Reload state to recheck without resubmitting.';
                state.liveAnnouncement = state.statusMessage;
              }
            }
            renderCard();
            return;
          }

          cursor = meta.revision;
          if (typeof meta.deadline === 'string') {
            var parsedDeadline = Date.parse(meta.deadline);
            if (isFinite(parsedDeadline)) {
              knownDeadlineMs = parsedDeadline;
            }
          }

          var reqState = typeof meta.state === 'string' ? meta.state : 'unknown';
          if (reqState === 'queued' || reqState === 'claimed' || reqState === 'sent') {
            state.selectedResult = {
              label: actLabel,
              state: reqState,
              statusText: 'Waiting for owner response…',
              fields: [],
              timedOut: false,
              canInspectAgain: false,
            };
            if (isActiveSubmit) {
              state.phase = 'pending';
              state.statusMessage = 'Request is ' + reqState + '. Waiting for owner response…';
              state.liveAnnouncement = state.statusMessage;
            }
            renderCard();
            backoffMs = 250;
            pollOnce();
            return;
          }

          if (reqState === 'completed') {
            var fields = validateOutputForAction(actDesc, meta.result);
            if (!fields) {
              state.selectedResult = {
                label: actLabel,
                state: 'completed',
                fields: [],
                errorMessage: 'Completed response did not match the declared output contract.',
                timedOut: false,
                canInspectAgain: false,
              };
            } else {
              state.selectedResult = {
                label: actLabel,
                state: 'completed',
                statusText: 'Completed.',
                fields: fields,
                timedOut: false,
                canInspectAgain: false,
              };
            }
            if (isActiveSubmit) {
              if (liveProposal) {
                emitProposalTerminal(liveProposal, 'completed', {}, requestId);
              }
              state.phase = 'completed';
              state.statusMessage = fields
                ? state.cardMode === 'typed-app' || state.cardMode === 'authored-app'
                  ? actLabel + ' completed.'
                  : 'Check completed.'
                : state.selectedResult.errorMessage;
              state.liveAnnouncement = state.statusMessage;
            }
            renderCard();

            // Read-only app_load reload after completion for typed and authored apps (never invokes owner).
            if (isActiveSubmit && (state.cardMode === 'typed-app' || state.cardMode === 'authored-app')) {
              reloadAppLoad('post-complete', state.stateRevision);
            }
            return;
          }

          // failed, canceled, expired: hide receipt.
          var errMsg = 'Request did not complete (' + reqState + ').';
          if (reqState === 'expired') errMsg = 'This request expired before the owner replied.';
          else if (reqState === 'canceled') errMsg = 'This request was canceled.';
          else if (reqState === 'failed') errMsg = 'The owner could not complete this request.';
          state.selectedResult = {
            label: actLabel,
            state: reqState,
            fields: [],
            errorMessage: errMsg,
            timedOut: false,
            canInspectAgain: false,
          };
          if (isActiveSubmit) {
            if (liveProposal) {
              emitProposalTerminal(
                liveProposal,
                'failed',
                { reason: boundedTerminalFailureReason(reqState) },
                requestId
              );
            }
            state.phase = reqState;
            state.statusMessage = errMsg;
            state.liveAnnouncement = errMsg;
          }
          renderCard();
        },
        function () {
          if (gen !== generation || mySelectSeq !== selectSeq) return;
          // Stop on transport failure; never infer cancellation.
          state.selectedResult = {
            label: actLabel,
            state: 'unknown',
            fields: [],
            errorMessage: 'Connection interrupted while waiting. Inspect again to recheck.',
            timedOut: true,
            canInspectAgain: Boolean(state.selectedCheckKey),
          };
          if (isActiveSubmit) {
            if (liveProposal) {
              emitProposalUncertain(liveProposal, 'transport_error', requestId);
              delete state.skipConfirmationByAction[actionName];
            }
            if (state.cardMode === 'authored-app') {
              state.phase = 'unknown';
              state.statusMessage =
                'Connection interrupted while waiting. Use Reload state to recheck without resubmitting.';
              state.liveAnnouncement = state.statusMessage;
            }
          }
          renderCard();
        }
      );
    }

    pollOnce();
  }

  function hasWebLink() {
    var link = document.getElementById('web-fallback-link');
    return Boolean(link && !link.hidden && state.webUrl);
  }

  function showPreviewFallback(noteWithLink, noteWithoutLink) {
    var statusEl = document.getElementById('app-status');
    var note = document.getElementById('preview-only-note');
    var prefix =
      state.seq > 0 ? 'Preview link card for version ' + state.seq + '. ' : 'Preview link card. ';
    var linked = hasWebLink();
    if (statusEl) {
      statusEl.textContent = linked
        ? prefix + 'Open in Scion Web to use this app.'
        : prefix + 'Scion Web link is unavailable because the Hub public URL is not configured.';
    }
    if (note) {
      note.textContent = linked ? noteWithLink : noteWithoutLink;
    }
    setInteractiveVisible(false);
  }

  function showUnsupportedContractFallback() {
    showPreviewFallback(
      'This app contract is not supported for inline controls in this MCP host yet, so a preview is shown here. Use the Scion Web link above to open it.',
      'This app contract is not supported for inline controls in this MCP host yet, so a preview is shown here, and no Scion Web link is available because the Hub public URL is not configured.'
    );
  }

  function showIneligiblePreviewFallback() {
    showPreviewFallback(
      'Interactive controls for this app are not available in this MCP host, so only a preview is shown here. Use the Scion Web link above to open it.',
      'Interactive controls for this app are not available in this MCP host, so only a preview is shown here, and no Scion Web link is available because the Hub public URL is not configured.'
    );
  }

  function setSupportedInteractiveStatus() {
    var statusEl = document.getElementById('app-status');
    if (!statusEl) return;
    if (hasWebLink()) {
      statusEl.textContent =
        'Interactive controls are available in this host for version ' +
        state.seq +
        '. You can also open the full app in Scion Web.';
    } else {
      statusEl.textContent =
        'Interactive controls are available in this host for version ' +
        state.seq +
        '. No Scion Web link is available because the Hub public URL is not configured.';
    }
  }

  function classifyToolInput(params) {
    if (!isPlainObject(params)) {
      return { kind: 'invalid', artifactId: '', seq: 0 };
    }
    if (params.arguments === undefined) {
      return { kind: 'empty', artifactId: '', seq: 0 };
    }
    if (!isPlainObject(params.arguments)) {
      return { kind: 'invalid', artifactId: '', seq: 0 };
    }
    var args = params.arguments;
    var keys = Object.keys(args);
    if (keys.length === 0) {
      return { kind: 'empty', artifactId: '', seq: 0 };
    }
    for (var i = 0; i < keys.length; i++) {
      if (keys[i] !== 'artifact_id' && keys[i] !== 'seq') {
        return { kind: 'invalid', artifactId: '', seq: 0 };
      }
    }
    if (typeof args.artifact_id !== 'string' || !args.artifact_id.trim()) {
      return { kind: 'invalid', artifactId: '', seq: 0 };
    }
    var seqVal = 0;
    if (args.seq !== undefined) {
      if (!Number.isSafeInteger(args.seq) || args.seq <= 0) {
        return { kind: 'invalid', artifactId: '', seq: 0 };
      }
      seqVal = args.seq;
    }
    return {
      kind: 'pinned',
      artifactId: args.artifact_id.trim(),
      seq: seqVal,
    };
  }

  function handleToolInput(params) {
    // Invalidate prior content immediately on a new tool input so pending,
    // rejected, malformed, empty, or superseded launches never expose old detail.
    returnToPickerAvailable = false;
    resetMountState();
    var classified = classifyToolInput(params);
    pendingToolInput = {
      gen: generation,
      kind: classified.kind,
      artifactId: classified.artifactId,
      seq: classified.seq,
    };
    var titleEl = document.getElementById('app-title');
    if (titleEl) {
      titleEl.textContent = classified.kind === 'empty' ? 'Scion Apps' : 'Scion App Preview';
    }
    var statusEl = document.getElementById('app-status');
    if (statusEl) {
      statusEl.textContent =
        classified.kind === 'empty' ? 'Opening panel…' : 'Loading app…';
    }
    notifySizeChanged();
  }

  function handleToolCancelled() {
    pendingToolInput = null;
    returnToPickerAvailable = false;
    resetMountState();
    showUnboundPanelState('App launch was canceled. Ask your agent to open an app in this panel');
  }

  function handleToolResult(params) {
    var expectedInput = pendingToolInput;
    pendingToolInput = null;
    returnToPickerAvailable = false;

    // Always reset prior state before applying, even without a prior tool-input
    // event or when the incoming result is an error, unbound, or malformed.
    resetMountState();

    if (!isPlainObject(params)) {
      showUnboundPanelState(
        'Received an invalid app launch result. Ask your agent to open an app in this panel'
      );
      return;
    }

    if (params.isError === true) {
      showUnboundPanelState(
        extractToolText(params) ||
          'Could not open app. Ask your agent to open an app in this panel'
      );
      return;
    }

    var sc = isPlainObject(params.structuredContent) ? params.structuredContent : null;
    var meta =
      isPlainObject(params._meta) && isPlainObject(params._meta['scion/app'])
        ? params._meta['scion/app']
        : null;

    if ((sc && sc.picker === true) || (meta && meta.picker === true)) {
      if (expectedInput && expectedInput.kind === 'pinned') {
        showUnboundPanelState(
          'App launch input and result did not match. Reopen Scion Apps to browse.'
        );
        return;
      }
      showGlobalPicker();
      return;
    }

    if ((sc && sc.unbound === true) || (meta && meta.unbound === true)) {
      if (expectedInput && expectedInput.kind === 'pinned') {
        showUnboundPanelState(
          'App launch input and result did not match. Ask your agent to open an app in this panel'
        );
        return;
      }
      showUnboundPanelState('Ask your agent to open an app in this panel');
      return;
    }

    applyPinnedLaunchResult(params, expectedInput);
  }

  function applyPinnedLaunchResult(params, expectedInput) {
    var sc = isPlainObject(params.structuredContent) ? params.structuredContent : null;
    var meta =
      isPlainObject(params._meta) && isPlainObject(params._meta['scion/app'])
        ? params._meta['scion/app']
        : null;

    if (
      !sc ||
      typeof sc.artifact_id !== 'string' ||
      !sc.artifact_id.trim() ||
      (sc.seq !== undefined && (!Number.isSafeInteger(sc.seq) || sc.seq < 0))
    ) {
      showUnboundPanelState(
        'Received an invalid app launch result. Ask your agent to open an app in this panel'
      );
      return;
    }

    var resArtifactId = sc.artifact_id.trim();
    var resSeq = sc.seq !== undefined ? Number(sc.seq) : 0;

    if (expectedInput !== null) {
      var inputMatches =
        expectedInput.kind === 'pinned' &&
        expectedInput.artifactId === resArtifactId &&
        (expectedInput.seq === 0 || expectedInput.seq === resSeq);
      if (!inputMatches) {
        showUnboundPanelState(
          'App launch input and result did not match. Ask your agent to select and open an app again.'
        );
        return;
      }
    }

    var title = sc.title ? String(sc.title) : 'Scion App Preview';
    var resProjectId =
      typeof sc.project_id === 'string' && sc.project_id.trim() ? sc.project_id.trim() : '';
    state.title = title;
    state.visiblePinnedTitle = title;
    state.visiblePinnedSeq = resSeq;
    state.projectId = resProjectId;
    var titleEl = document.getElementById('app-title');
    if (titleEl) titleEl.textContent = title;

    var link = document.getElementById('web-fallback-link');
    var rawUrl = typeof sc.web_url === 'string' ? sc.web_url : '';
    var validatedUrl = validateCanonicalWebUrl(rawUrl, resArtifactId, resSeq, resProjectId);
    state.webUrl = validatedUrl;
    if (link) {
      if (validatedUrl) {
        link.href = validatedUrl;
        link.hidden = false;
      } else {
        link.removeAttribute('href');
        link.hidden = true;
      }
    }

    var requestedPlacement =
      meta && typeof meta.requestedPlacement === 'string' ? meta.requestedPlacement : '';
    state.requestedPlacement = requestedPlacement;
    state.fullscreenAttempted = false;

    var statusEl = document.getElementById('app-status');
    state.artifactId = resArtifactId;
    state.seq = resSeq;
    state.mountId = generateUUID();

    var gen = generation;
    if (requestedPlacement === 'fullscreen' && initialized) {
      negotiateFullscreenForCurrentLaunch(gen, false);
    }

    var eligible = Boolean(meta && meta.interactiveEligible === true);
    state.interactiveEligible = eligible;

    if (!eligible || !state.artifactId || state.seq <= 0 || !state.mountId) {
      showIneligiblePreviewFallback();
      return;
    }

    var mountEl = document.getElementById('interactive-mount');
    if (mountEl) mountEl.hidden = true;
    var noteEl = document.getElementById('preview-only-note');
    if (noteEl) noteEl.hidden = true;
    if (statusEl) {
      statusEl.textContent = 'Loading interactive controls for version ' + state.seq + '…';
    }
    notifySizeChanged();

    var myLoadSeq = ++loadSeq;
    callTool(
      'app_load',
      buildAppLoadArgs({
        artifact_id: state.artifactId,
        seq: state.seq,
        mount_id: state.mountId,
        include_bundle: true,
      })
    ).then(
      function (res) {
        if (gen !== generation || myLoadSeq !== loadSeq) return;
        if (!res || res.isError) {
          showIneligiblePreviewFallback();
          return;
        }
        var loaded = res._meta && res._meta['scion/app'];
        if (!loaded || typeof loaded !== 'object') {
          showIneligiblePreviewFallback();
          return;
        }
        if (loaded.seq !== state.seq) {
          showIneligiblePreviewFallback();
          return;
        }

        // 1. Preserve existing single-action diagnostic element on its exact contract
        // without letting it hide multi-action apps.
        var isSingleDiagnostic =
          Array.isArray(loaded.actions) &&
          loaded.actions.length === 1 &&
          kit &&
          kit.matchZeroInputStatusAction(loaded.actions);

        if (isSingleDiagnostic) {
          state.cardMode = 'status-check';
          state.matchedAction = Object.assign({}, isSingleDiagnostic, {
            confirmation: resolveActionConfirmationPolicy(loaded.actions[0]),
          });
          state.ownerDisplayName =
            typeof loaded.ownerDisplayName === 'string' ? loaded.ownerDisplayName : '';
          state.ownerAvailability =
            typeof loaded.ownerAvailability === 'string' ? loaded.ownerAvailability : '';
          state.digest = typeof loaded.digest === 'string' ? loaded.digest : '';

          applyBindingFromLoaded(gen, loaded);

          if (state.ownerAvailability !== 'available') {
            state.statusMessage =
              'Owner is currently ' +
              (state.ownerAvailability || 'unavailable') +
              '. You can still refresh recent checks.';
          } else {
            state.statusMessage = '';
          }

          setSupportedInteractiveStatus();
          ensureCardElement();
          setInteractiveVisible(true);
          renderCard();
          return;
        }

        // 2. Generic schema-driven typed controls for any validated manifest v1 contract.
        var normalized = typedKit ? typedKit.normalizeTypedActions(loaded.actions) : null;
        if (!normalized || normalized.length === 0) {
          showUnsupportedContractFallback();
          return;
        }

        var hasAuthoredBundle =
          isPlainObject(loaded.authoredBundle) &&
          typeof loaded.authoredBundle.srcdocHtml === 'string' &&
          loaded.authoredBundle.srcdocHtml.length > 0;

        if (hasAuthoredBundle) {
          state.cardMode = 'authored-app';
          state.authoredEntry =
            typeof loaded.authoredBundle.entry === 'string' ? loaded.authoredBundle.entry : '';
          state.authoredSrcdocHtml = loaded.authoredBundle.srcdocHtml;
          state.authoredReady = false;
          state.authoredLastPushedRev = 0;
        } else {
          state.cardMode = 'typed-app';
        }
        state.typedActions = normalized;
        state.typedActionsByName = Object.create(null);
        for (var i = 0; i < normalized.length; i++) {
          state.typedActionsByName[normalized[i].name] = normalized[i];
        }
        state.ownerDisplayName =
          typeof loaded.ownerDisplayName === 'string' ? loaded.ownerDisplayName : '';
        state.ownerAvailability =
          typeof loaded.ownerAvailability === 'string' ? loaded.ownerAvailability : '';
        state.digest = typeof loaded.digest === 'string' ? loaded.digest : '';

        applyBindingFromLoaded(gen, loaded);
        applyLoadedStateSnapshot(loaded, 'initial', 0);

        if (state.ownerAvailability !== 'available') {
          state.statusMessage =
            'Owner is currently ' +
            (state.ownerAvailability || 'unavailable') +
            '. You can still inspect shared state and refresh recent activity.';
        } else {
          state.statusMessage = '';
        }

        setSupportedInteractiveStatus();
        if (hasAuthoredBundle) {
          mountAuthoredApp(gen);
        } else {
          ensureTypedCardElement();
          setInteractiveVisible(true);
          renderCard();
        }
      },
      function () {
        if (gen !== generation || myLoadSeq !== loadSeq) return;
        showIneligiblePreviewFallback();
      }
    );
  }

  // Register all MCP Apps SDK handlers before connecting to the parent host.
  app.ontoolinput = function (params) {
    handleToolInput(params);
  };
  app.ontoolcancelled = function () {
    handleToolCancelled();
  };
  app.onhostcontextchanged = function (params) {
    if (isPlainObject(params)) {
      applyHostContext(params);
    }
    notifySizeChanged();
  };
  app.ontoolresult = function (params) {
    if (params) {
      handleToolResult(params);
    }
  };
  app.onteardown = function () {
    pendingToolInput = null;
    returnToPickerAvailable = false;
    resetMountState();
    return Promise.resolve({});
  };

  window.addEventListener('pagehide', function () {
    pendingToolInput = null;
    returnToPickerAvailable = false;
    resetMountState();
  });

  bindWebLinkHandlers();
  bindShellControls();
  observeSizeChanges();

  app
    .connect(new PostMessageTransport(window.parent, window.parent))
    .then(function () {
      initialized = true;
      var caps = app.getHostCapabilities();
      hostSupportsOpenLinks = Boolean(
        caps &&
          isPlainObject(caps) &&
          caps.openLinks !== undefined &&
          caps.openLinks !== null &&
          caps.openLinks !== false
      );
      var hostCtx = app.getHostContext();
      if (hostCtx) {
        applyHostContext(hostCtx);
      }
      notifySizeChanged();
      if (state.requestedPlacement === 'fullscreen' && !state.fullscreenAttempted) {
        negotiateFullscreenForCurrentLaunch(generation, false);
      }
    })
    .catch(function () {
      var statusEl = document.getElementById('app-status');
      if (statusEl) {
        statusEl.textContent =
          'Host bridge unavailable. Interactive controls cannot load in this host; open this app in Scion Web instead.';
      }
    });
})();
