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
 * MCP Apps inline shell adapter for ui://scion/app-shell (ptone/scion#12369, #12776).
 *
 * Preserves #12829 preview-only fallback and #12754 sizing behavior.
 * When open_app delivers _meta["scion/app"].interactiveEligible === true,
 * loads the pinned version via app_load, mounts the shared <scion-status-check-card>
 * kit element, and mediates Run/Cancel/Confirm/Restore/Refresh/Inspect intents
 * through host tools/call with strict generation, list, and selection fencing.
 */
(function () {
  'use strict';

  var kit = (typeof globalThis !== 'undefined' ? globalThis : window).__scionStatusCheckCardKit;

  // All private state is kept strictly in memory (never localStorage/sessionStorage/URLs).
  var nextRpcId = 1;
  var inflight = new Map();
  var initId = null;
  var initialized = false;
  var lastWidth = 0;
  var lastHeight = 0;
  var resizeObserver = null;

  var generation = 0;
  var listSeq = 0;
  var selectSeq = 0;
  var waitTimer = null;
  var expiryTimer = null;

  var state = createEmptyState();
  var cardEl = null;

  function createEmptyState() {
    return {
      artifactId: '',
      seq: 0,
      title: 'Scion App Preview',
      webUrl: '',
      interactiveEligible: false,
      mountId: '',
      digest: '',
      signedToken: '',
      expiresAtMs: 0,
      ownerDisplayName: '',
      ownerAvailability: '',
      matchedAction: null,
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
  }

  function applyHostTheme(hostContext) {
    if (!hostContext || (hostContext.theme !== 'light' && hostContext.theme !== 'dark')) return;
    if (document.documentElement) {
      if (document.documentElement.style) {
        document.documentElement.style.colorScheme = hostContext.theme;
      }
      if (document.documentElement.dataset) {
        document.documentElement.dataset.theme = hostContext.theme;
      }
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
    window.parent.postMessage(
      {
        jsonrpc: '2.0',
        method: "ui/notifications/size-changed",
        params: { width: size.width, height: size.height },
      },
      '*'
    );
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

  function rpc(method, params) {
    var id = nextRpcId++;
    return new Promise(function (resolve, reject) {
      inflight.set(id, { resolve: resolve, reject: reject, gen: generation });
      window.parent.postMessage(
        { jsonrpc: '2.0', id: id, method: method, params: params || {} },
        '*'
      );
    });
  }

  function callTool(name, args) {
    return rpc('tools/call', { name: name, arguments: args || {} });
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

  function clearPrivateStateForAccessLoss(message) {
    clearTimers();
    listSeq++;
    selectSeq++;
    state.signedToken = '';
    state.expiresAtMs = 0;
    state.skipConfirmationActive = false;
    state.reviewOpen = false;
    state.submitting = false;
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

  function ensureCardElement() {
    var mount = document.getElementById('interactive-mount');
    if (!mount) return null;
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

  function canRunNow() {
    return Boolean(
      !state.accessDenied &&
        state.matchedAction &&
        state.signedToken &&
        state.expiresAtMs > Date.now() &&
        state.ownerAvailability === 'available'
    );
  }

  function renderCard() {
    if (!cardEl) return;
    cardEl.model = {
      title: state.title,
      version: state.seq,
      owner: state.ownerDisplayName,
      actionLabel: state.matchedAction ? state.matchedAction.label : 'Check status',
      availability: state.ownerAvailability,
      phase: state.phase,
      canRun: canRunNow(),
      canRecover: !state.accessDenied && Boolean(state.matchedAction),
      skipConfirmationActive: state.skipConfirmationActive,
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
      state.skipConfirmationActive = false;
      state.reviewOpen = false;
      state.statusMessage = 'Session binding expired. Reopen this card to run a new check.';
      state.liveAnnouncement = state.statusMessage;
      renderCard();
    }, delay);
  }

  function onRunIntent() {
    if (state.submitting || !canRunNow()) return;
    if (state.skipConfirmationActive) {
      submitAction(true);
      return;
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
    var wantSkip = Boolean(ev && ev.detail && ev.detail.skipConfirmation);
    state.reviewOpen = false;
    submitAction(wantSkip);
  }

  function onRestoreReviewIntent() {
    state.skipConfirmationActive = false;
    state.reviewOpen = false;
    state.statusMessage = 'Confirmation restored for this action.';
    state.liveAnnouncement = state.statusMessage;
    renderCard();
  }

  function submitAction(wantSkip) {
    if (state.submitting || !canRunNow()) return;
    var gen = generation;
    var opId = generateUUID();
    if (!opId) {
      state.phase = 'failed';
      state.statusMessage = 'Cannot submit check without a secure random UUID generator.';
      state.liveAnnouncement = state.statusMessage;
      renderCard();
      return;
    }
    var actionName = state.matchedAction.name;
    var submittedSeq = state.seq;

    state.submitting = true;
    state.phase = 'submitting';
    state.statusMessage = 'Submitting check…';
    state.liveAnnouncement = 'Submitting check.';
    renderCard();

    var actionArgs = {
      artifact_id: state.artifactId,
      mount_id: state.mountId,
      operation_id: opId,
      action: actionName,
      input: {},
    };
    actionArgs['binding'] = state.signedToken;
    callTool('app_action', actionArgs).then(
      function (res) {
        if (gen !== generation) return;
        state.submitting = false;

        if (!res || res.isError) {
          var errText = extractToolText(res);
          state.skipConfirmationActive = false;
          if (isAccessLossMessage(errText)) {
            clearPrivateStateForAccessLoss(
              'Access or resource is unavailable. Reauthorize to continue.'
            );
            return;
          }
          // Invalidate list on uncertain/failed submit and expose Refresh.
          listSeq++;
          state.recentChecksLoaded = false;
          state.phase = 'failed';
          state.statusMessage = errText || 'Could not submit check.';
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
          state.skipConfirmationActive = false;
          state.phase = 'unknown';
          state.statusMessage =
            'Submission outcome is unknown. Refresh recent checks to verify before trying again.';
          state.liveAnnouncement = state.statusMessage;
          renderCard();
          return;
        }

        if (wantSkip) {
          state.skipConfirmationActive = true;
        }
        state.phase = 'pending';
        state.statusMessage = 'Check accepted. Waiting for owner response…';
        state.liveAnnouncement = 'Check accepted. Waiting for owner response.';
        var deadlineMs = Date.parse(meta.deadline);
        if (!isFinite(deadlineMs)) {
          deadlineMs = Date.now() + 60000;
        }
        renderCard();
        startObserve(gen, meta.id, actionName, meta.revision, deadlineMs, true);
      },
      function () {
        if (gen !== generation) return;
        state.submitting = false;
        state.skipConfirmationActive = false;
        listSeq++;
        state.recentChecksLoaded = false;
        state.phase = 'unknown';
        state.statusMessage =
          'Submission outcome is unknown due to a transport error. Refresh recent checks to verify.';
        state.liveAnnouncement = state.statusMessage;
        renderCard();
      }
    );
  }

  function onRefreshIntent() {
    if (state.accessDenied || !state.matchedAction) return;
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
              'Access or resource is unavailable. Reauthorize to view recent checks.'
            );
            return;
          }
          state.recentChecksError = errText || 'Could not load recent checks.';
          renderCard();
          return;
        }

        var meta = res._meta && res._meta['scion/app'];
        var rawList = meta && Array.isArray(meta.requests) ? meta.requests : [];
        var actionName = state.matchedAction.name;
        var filtered = [];
        var byKey = Object.create(null);

        for (var i = 0; i < rawList.length && filtered.length < 5; i++) {
          var r = rawList[i];
          if (!r || typeof r.id !== 'string' || !r.id) continue;
          if (r.seq !== state.seq || r.action !== actionName) continue;
          var key = 'row-' + filtered.length;
          byKey[key] = {
            id: r.id,
            seq: r.seq,
            action: r.action,
            state: typeof r.state === 'string' ? r.state : 'unknown',
            revision: typeof r.revision === 'number' ? r.revision : 0,
            createdAt: typeof r.createdAt === 'string' ? r.createdAt : '',
          };
          filtered.push({
            key: key,
            label: state.matchedAction.label + ' #' + (filtered.length + 1),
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
        state.recentChecksError = 'Could not load recent checks.';
        renderCard();
      }
    );
  }

  function onInspectIntent(ev) {
    if (state.accessDenied || !state.matchedAction) return;
    var key = ev && ev.detail && typeof ev.detail.key === 'string' ? ev.detail.key : '';
    var row = key ? state.recentByKey[key] : null;
    if (!row) return;

    var gen = generation;
    state.selectedCheckKey = key;
    // Clear old detail immediately before reading.
    state.selectedResult = {
      label: state.matchedAction.label,
      state: row.state,
      statusText: 'Loading check details…',
      fields: [],
      timedOut: false,
      canInspectAgain: false,
    };
    renderCard();
    // Inspect starts at after=0.
    startObserve(gen, row.id, row.action, 0, Date.now() + 60000, false);
  }

  function startObserve(gen, requestId, actionName, initialAfter, deadlineMs, isActiveSubmit) {
    if (waitTimer !== null) {
      clearTimeout(waitTimer);
      waitTimer = null;
    }
    var mySelectSeq = ++selectSeq;
    var startedAt = Date.now();
    var cursor = initialAfter;
    var backoffMs = 250;
    var knownDeadlineMs = deadlineMs;

    function pollOnce() {
      if (gen !== generation || mySelectSeq !== selectSeq) return;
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
                'Access or resource is unavailable. Reauthorize to view check results.'
              );
              return;
            }
            state.selectedResult = {
              label: state.matchedAction ? state.matchedAction.label : actionName,
              state: 'failed',
              fields: [],
              errorMessage: errText || 'Could not read check result.',
              timedOut: false,
              canInspectAgain: false,
            };
            if (isActiveSubmit) {
              state.phase = 'failed';
              state.statusMessage = state.selectedResult.errorMessage;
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
                label: state.matchedAction ? state.matchedAction.label : actionName,
                state: 'pending',
                statusText: 'Still waiting for owner response (wait timed out).',
                fields: [],
                timedOut: true,
                canInspectAgain: Boolean(state.selectedCheckKey),
              };
              if (isActiveSubmit) {
                state.phase = 'timeout';
                state.statusMessage = 'Wait timed out. Refresh recent checks to inspect again.';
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
              label: state.matchedAction ? state.matchedAction.label : actionName,
              state: 'unknown',
              fields: [],
              errorMessage: 'Received an unexpected response for this check.',
              timedOut: false,
              canInspectAgain: Boolean(state.selectedCheckKey),
            };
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
              label: state.matchedAction ? state.matchedAction.label : actionName,
              state: reqState,
              statusText: 'Waiting for owner response…',
              fields: [],
              timedOut: false,
              canInspectAgain: false,
            };
            if (isActiveSubmit) {
              state.phase = 'pending';
              state.statusMessage = 'Check is ' + reqState + '. Waiting for owner response…';
              state.liveAnnouncement = state.statusMessage;
            }
            renderCard();
            backoffMs = 250;
            pollOnce();
            return;
          }

          if (reqState === 'completed') {
            var fields =
              kit && state.matchedAction
                ? kit.validateResultOutput(meta.result, state.matchedAction.output)
                : null;
            if (!fields) {
              state.selectedResult = {
                label: state.matchedAction ? state.matchedAction.label : actionName,
                state: 'completed',
                fields: [],
                errorMessage: 'Completed response did not match the declared output contract.',
                timedOut: false,
                canInspectAgain: false,
              };
            } else {
              state.selectedResult = {
                label: state.matchedAction ? state.matchedAction.label : actionName,
                state: 'completed',
                statusText: 'Completed.',
                fields: fields,
                timedOut: false,
                canInspectAgain: false,
              };
            }
            if (isActiveSubmit) {
              state.phase = 'completed';
              state.statusMessage = fields ? 'Check completed.' : state.selectedResult.errorMessage;
              state.liveAnnouncement = state.statusMessage;
            }
            renderCard();
            return;
          }

          // failed, canceled, expired: hide receipt.
          var errMsg = 'Check did not complete (' + reqState + ').';
          if (reqState === 'expired') errMsg = 'This check expired before the owner replied.';
          else if (reqState === 'canceled') errMsg = 'This check was canceled.';
          else if (reqState === 'failed') errMsg = 'The owner could not complete this check.';
          state.selectedResult = {
            label: state.matchedAction ? state.matchedAction.label : actionName,
            state: reqState,
            fields: [],
            errorMessage: errMsg,
            timedOut: false,
            canInspectAgain: false,
          };
          if (isActiveSubmit) {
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
            label: state.matchedAction ? state.matchedAction.label : actionName,
            state: 'unknown',
            fields: [],
            errorMessage: 'Connection interrupted while waiting. Inspect again to recheck.',
            timedOut: true,
            canInspectAgain: Boolean(state.selectedCheckKey),
          };
          renderCard();
        }
      );
    }

    pollOnce();
  }

  function handleToolResult(params) {
    // Reject malformed results.
    if (!params || !params.structuredContent || typeof params.structuredContent !== 'object') {
      return;
    }
    var sc = params.structuredContent;

    // New structured open_app result increments generation and clears all prior state.
    generation++;
    listSeq++;
    selectSeq++;
    clearTimers();
    state = createEmptyState();
    setInteractiveVisible(false);

    var title = sc.title ? String(sc.title) : 'Scion App Preview';
    state.title = title;
    var titleEl = document.getElementById('app-title');
    if (titleEl && sc.title) titleEl.textContent = title;

    var link = document.getElementById('web-fallback-link');
    var url = sc.web_url ? String(sc.web_url) : '';
    state.webUrl = url;
    if (link) {
      if (/^https?:\/\//i.test(url)) {
        link.href = url;
        link.hidden = false;
      } else {
        link.removeAttribute('href');
        link.hidden = true;
      }
    }

    var statusEl = document.getElementById('app-status');
    if (sc.artifact_id) {
      state.artifactId = String(sc.artifact_id);
      state.seq = Number(sc.seq || 0);
      state.mountId = generateUUID();
      var prefix =
        state.seq > 0 ? 'Preview link card for version ' + state.seq + '. ' : 'Preview link card. ';
      if (statusEl) {
        statusEl.textContent =
          link && link.hidden
            ? prefix + 'Scion Web link is unavailable because the Hub public URL is not configured.'
            : prefix + 'Open in Scion Web to use this app.';
      }
    }

    var meta = params._meta && params._meta['scion/app'];
    var eligible = Boolean(meta && meta.interactiveEligible === true);
    state.interactiveEligible = eligible;
    notifySizeChanged();

    if (!eligible || !state.artifactId || state.seq <= 0 || !state.mountId || !kit) {
      return;
    }

    var gen = generation;
    callTool('app_load', {
      artifact_id: state.artifactId,
      seq: state.seq,
      mount_id: state.mountId,
    }).then(
      function (res) {
        if (gen !== generation) return;
        if (!res || res.isError) {
          // Stay in preview-only mode on denial or error.
          return;
        }
        var loaded = res._meta && res._meta['scion/app'];
        if (!loaded || typeof loaded !== 'object') return;
        if (loaded.seq !== state.seq) return;

        var matched = kit.matchZeroInputStatusAction(loaded.actions);
        if (!matched) {
          // Unknown contract keeps preview-only fallback.
          return;
        }

        state.matchedAction = matched;
        state.ownerDisplayName =
          typeof loaded.ownerDisplayName === 'string' ? loaded.ownerDisplayName : '';
        state.ownerAvailability =
          typeof loaded.ownerAvailability === 'string' ? loaded.ownerAvailability : '';
        state.digest = typeof loaded.digest === 'string' ? loaded.digest : '';

        var signedToken = typeof loaded.binding === 'string' ? loaded.binding : '';
        var expMs = typeof loaded.expiresAt === 'string' ? Date.parse(loaded.expiresAt) : NaN;
        if (
          loaded.enabled === true &&
          state.digest &&
          signedToken.length > 0 &&
          signedToken.split('.').length === 3 &&
          isFinite(expMs) &&
          expMs > Date.now()
        ) {
          state.signedToken = signedToken;
          state.expiresAtMs = expMs;
          scheduleBindingExpiry(gen, expMs);
        }

        if (state.ownerAvailability !== 'available') {
          state.statusMessage =
            'Owner is currently ' +
            (state.ownerAvailability || 'unavailable') +
            '. You can still refresh recent checks.';
        } else {
          state.statusMessage = '';
        }

        ensureCardElement();
        setInteractiveVisible(true);
        renderCard();
      },
      function () {
        // Keep preview-only fallback on transport failure.
      }
    );
  }

  window.addEventListener('message', function (ev) {
    if (ev.source !== window.parent || !isPlainObject(ev.data) || ev.data.jsonrpc !== '2.0') return;
    var msg = ev.data;
    if (msg.id != null && inflight.has(msg.id)) {
      var h = inflight.get(msg.id);
      inflight.delete(msg.id);
      if (msg.error) {
        h.reject(msg.error);
        return;
      }
      if (msg.id === initId && !initialized && 'result' in msg) {
        initialized = true;
        if (msg.result && msg.result.hostContext) applyHostTheme(msg.result.hostContext);
        window.parent.postMessage(
          { jsonrpc: "2.0", method: "ui/notifications/initialized", params: {} },
          "*"
        );
        notifySizeChanged();
      }
      h.resolve(msg.result);
      return;
    }
    if (msg.method === "ui/notifications/tool-result" && msg.params) {
      handleToolResult(msg.params);
    }
  });

  window.addEventListener('pagehide', function () {
    generation++;
    listSeq++;
    selectSeq++;
    clearTimers();
    state = createEmptyState();
  });

  observeSizeChanges();

  initId = nextRpcId;
  rpc("ui/initialize", {
    appInfo: { name: "scion-app-shell", version: "1.0.0" },
    appCapabilities: {},
    protocolVersion: "2026-01-26",
  }).catch(function () {
    var statusEl = document.getElementById('app-status');
    if (statusEl) {
      statusEl.textContent =
        'Host bridge unavailable. Interactive controls are only in Scion Web.';
    }
  });
})();
