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
 * Shared, versioned, zero-dependency custom element for zero-input status checks
 * across Scion Web and MCP Apps (ptone/scion#12369, ptone/scion#12776).
 *
 * Pure presentation + semantic intent emitter:
 * - No transport, no storage, no tokens, no signed bindings, no host branches.
 * - Renders all strings via textContent (never innerHTML with dynamic data).
 * - Emits semantic CustomEvents only:
 *     scion-check-run
 *     scion-check-cancel
 *     scion-check-confirm ({ skipConfirmation: boolean })
 *     scion-check-restore-review
 *     scion-check-refresh
 *     scion-check-inspect ({ key: string })
 */
(function (root) {
  'use strict';

  var KIT_VERSION = '1.0.0';
  var TAG_NAME = 'scion-status-check-card';
  var SUPPORTED_ACTION_NAME = 'checkOwner';
  var VALID_FIELD_KINDS = { string: true, boolean: true, integer: true, enum: true };
  var FORBIDDEN_KEYS = { __proto__: true, constructor: true, prototype: true };

  function isPlainObject(v) {
    if (!v || typeof v !== 'object' || Array.isArray(v)) return false;
    var proto = Object.getPrototypeOf(v);
    return proto === null || Object.getPrototypeOf(proto) === null;
  }

  function safeString(v, fallback) {
    if (typeof v === 'string') return v;
    return fallback || '';
  }

  function safeBool(v) {
    return v === true;
  }

  function safePositiveInt(v) {
    return typeof v === 'number' && Number.isInteger(v) && v > 0 ? v : 0;
  }

  function normalizeConfirmation(v) {
    if (v === undefined || v === '' || v === 'default') return 'default';
    if (v === 'none') return 'none';
    return 'always';
  }

  function validateFieldSchema(schema) {
    if (!isPlainObject(schema)) return false;
    if (typeof schema.kind !== 'string' || !VALID_FIELD_KINDS[schema.kind]) return false;
    if (schema.kind === 'enum') {
      if (!Array.isArray(schema.enum) || schema.enum.length === 0) return false;
      for (var i = 0; i < schema.enum.length; i++) {
        if (typeof schema.enum[i] !== 'string') return false;
      }
    }
    return true;
  }

  /**
   * Matches the reviewed zero-input checkOwner action contract (empty input {}
   * and non-empty declared scalar output schema). Returns a cloned descriptor
   * or null if the manifest does not match.
   */
  function matchZeroInputStatusAction(actions) {
    if (!Array.isArray(actions)) return null;
    for (var i = 0; i < actions.length; i++) {
      var act = actions[i];
      if (!isPlainObject(act)) continue;
      if (act.name !== SUPPORTED_ACTION_NAME) continue;
      if (!isPlainObject(act.input) || Object.keys(act.input).length !== 0) continue;
      if (!isPlainObject(act.output)) continue;
      var outKeys = Object.keys(act.output);
      if (outKeys.length === 0) continue;
      var validOutput = true;
      var outputCopy = {};
      for (var j = 0; j < outKeys.length; j++) {
        var k = outKeys[j];
        if (FORBIDDEN_KEYS[k] || !validateFieldSchema(act.output[k])) {
          validOutput = false;
          break;
        }
        outputCopy[k] = Object.assign({}, act.output[k]);
        if (Array.isArray(act.output[k].enum)) {
          outputCopy[k].enum = act.output[k].enum.slice();
        }
      }
      if (!validOutput) continue;
      return {
        name: act.name,
        label: safeString(act.label, act.name),
        mode: safeString(act.mode, 'request'),
        confirmation: normalizeConfirmation(act.confirmation),
        input: {},
        output: outputCopy,
      };
    }
    return null;
  }

  /**
   * Validates a completed action result against the declared output schema and
   * returns sorted plain-text key/value pairs, or null if invalid.
   */
  function validateResultOutput(result, outputSchema) {
    if (!isPlainObject(result) || !isPlainObject(outputSchema)) return null;
    var schemaKeys = Object.keys(outputSchema).sort();
    var resultKeys = Object.keys(result);
    if (schemaKeys.length === 0 || resultKeys.length !== schemaKeys.length) return null;
    for (var i = 0; i < resultKeys.length; i++) {
      var rk = resultKeys[i];
      if (FORBIDDEN_KEYS[rk] || !Object.prototype.hasOwnProperty.call(outputSchema, rk)) {
        return null;
      }
    }
    var fields = [];
    for (var j = 0; j < schemaKeys.length; j++) {
      var key = schemaKeys[j];
      var schema = outputSchema[key];
      var val = result[key];
      if (schema.kind === 'string') {
        if (typeof val !== 'string' || val.indexOf('\0') !== -1) return null;
        fields.push({ key: key, value: val });
      } else if (schema.kind === 'boolean') {
        if (typeof val !== 'boolean') return null;
        fields.push({ key: key, value: String(val) });
      } else if (schema.kind === 'integer') {
        if (typeof val !== 'number' || !Number.isInteger(val)) return null;
        if (typeof schema.minimum === 'number' && val < schema.minimum) return null;
        if (typeof schema.maximum === 'number' && val > schema.maximum) return null;
        fields.push({ key: key, value: String(val) });
      } else if (schema.kind === 'enum') {
        if (typeof val !== 'string' || !Array.isArray(schema.enum) || schema.enum.indexOf(val) === -1) {
          return null;
        }
        fields.push({ key: key, value: val });
      } else {
        return null;
      }
    }
    return fields;
  }

  function normalizeModel(raw) {
    var src = isPlainObject(raw) ? raw : {};
    var rows = [];
    if (Array.isArray(src.recentChecks)) {
      for (var i = 0; i < src.recentChecks.length; i++) {
        var r = src.recentChecks[i];
        if (!isPlainObject(r) || typeof r.key !== 'string' || !r.key) continue;
        rows.push({
          key: r.key,
          label: safeString(r.label, r.key),
          state: safeString(r.state, 'unknown'),
          createdAtText: safeString(r.createdAtText, ''),
        });
      }
    }

    var selectedResult = null;
    if (isPlainObject(src.selectedResult)) {
      var sr = src.selectedResult;
      var fields = [];
      if (Array.isArray(sr.fields)) {
        for (var j = 0; j < sr.fields.length; j++) {
          var f = sr.fields[j];
          if (!isPlainObject(f) || typeof f.key !== 'string') continue;
          fields.push({
            key: f.key,
            value: safeString(f.value, ''),
          });
        }
      }
      selectedResult = {
        label: safeString(sr.label, ''),
        state: safeString(sr.state, 'unknown'),
        statusText: safeString(sr.statusText, ''),
        fields: fields,
        errorMessage: safeString(sr.errorMessage, ''),
        timedOut: safeBool(sr.timedOut),
        canInspectAgain: safeBool(sr.canInspectAgain),
      };
    }

    return {
      title: safeString(src.title, 'Status check'),
      version: safePositiveInt(src.version),
      owner: safeString(src.owner, ''),
      actionLabel: safeString(src.actionLabel, 'Check status'),
      availability: safeString(src.availability, ''),
      phase: safeString(src.phase, 'idle'),
      canRun: safeBool(src.canRun),
      canRecover: safeBool(src.canRecover),
      allowSkipConfirmation: src.allowSkipConfirmation === false ? false : true,
      skipConfirmationActive: safeBool(src.skipConfirmationActive),
      reviewOpen: safeBool(src.reviewOpen),
      reviewInputSummary: safeString(src.reviewInputSummary, '{}'),
      recentChecks: rows,
      recentChecksLoaded: safeBool(src.recentChecksLoaded),
      recentChecksLoading: safeBool(src.recentChecksLoading),
      recentChecksEmptyMessage: safeString(
        src.recentChecksEmptyMessage,
        'No matching check in the last five requests for this version'
      ),
      recentChecksError: safeString(src.recentChecksError, ''),
      recentChecksNotice: safeString(
        src.recentChecksNotice,
        'Showing up to 5 recent checks for this version.'
      ),
      selectedCheckKey: safeString(src.selectedCheckKey, ''),
      selectedResult: selectedResult,
      statusMessage: safeString(src.statusMessage, ''),
      liveAnnouncement: safeString(src.liveAnnouncement, ''),
      accessDenied: safeBool(src.accessDenied),
      reauthMessage: safeString(src.reauthMessage, ''),
    };
  }

  var STYLES = [
    ':host{display:block;font-family:inherit;color:var(--scion-text,inherit)}',
    '*,*::before,*::after{box-sizing:border-box}',
    '.kit{display:flex;flex-direction:column;gap:10px;border:1px solid var(--scion-border,currentColor);border-radius:var(--scion-radius,8px);padding:12px;background:var(--scion-surface,transparent)}',
    '.kit-head{display:flex;align-items:baseline;justify-content:space-between;gap:8px;flex-wrap:wrap}',
    '.kit-title{margin:0;font-size:0.95rem;font-weight:600;overflow-wrap:anywhere}',
    '.kit-meta{font-size:0.8rem;opacity:0.8;color:var(--scion-text-muted,inherit)}',
    '.section{display:flex;flex-direction:column;gap:6px;padding-top:8px;border-top:1px solid var(--scion-border,currentColor)}',
    '.section-head{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap}',
    '.section-title{margin:0;font-size:0.85rem;font-weight:600}',
    '.row-list{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:6px}',
    '.row-item{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap;padding:6px 8px;border:1px solid var(--scion-border,currentColor);border-radius:var(--scion-radius,6px);background:var(--scion-bg,transparent)}',
    '.row-item[data-selected="true"]{outline:2px solid var(--scion-primary,currentColor);outline-offset:1px}',
    '.row-info{display:flex;align-items:center;gap:6px;flex-wrap:wrap;min-width:0;font-size:0.82rem}',
    '.badge{display:inline-block;padding:1px 6px;border-radius:999px;border:1px solid var(--scion-border,currentColor);font-size:0.75rem;font-weight:600}',
    '.btn{display:inline-flex;align-items:center;justify-content:center;gap:4px;padding:4px 10px;border-radius:var(--scion-radius,6px);border:1px solid var(--scion-border,currentColor);background:var(--scion-surface,transparent);color:inherit;font:inherit;font-size:0.82rem;font-weight:500;cursor:pointer}',
    '.btn-primary{font-weight:600;border-color:var(--scion-primary,currentColor)}',
    '.btn:disabled{opacity:0.55;cursor:not-allowed}',
    '.btn:focus-visible,input:focus-visible{outline:2px solid var(--scion-primary,currentColor);outline-offset:2px}',
    '.controls{display:flex;align-items:center;gap:8px;flex-wrap:wrap}',
    '.notice{padding:6px 8px;border-radius:var(--scion-radius,6px);border:1px solid var(--scion-border,currentColor);font-size:0.82rem;background:var(--scion-bg,transparent)}',
    '.notice-warn{border-color:var(--scion-warning-border,currentColor);background:var(--scion-warning-bg,transparent);color:var(--scion-warning-text,inherit)}',
    '.review-box{display:flex;flex-direction:column;gap:8px;padding:10px;border:1px solid var(--scion-border,currentColor);border-radius:var(--scion-radius,6px);background:var(--scion-bg,transparent)}',
    '.review-dl{margin:0;display:grid;grid-template-columns:auto 1fr;gap:4px 10px;font-size:0.82rem}',
    '.review-dl dt{font-weight:600;opacity:0.8}',
    '.review-dl dd{margin:0;overflow-wrap:anywhere}',
    '.checkbox-label{display:inline-flex;align-items:center;gap:6px;font-size:0.82rem;cursor:pointer}',
    '.detail-box{display:flex;flex-direction:column;gap:6px;padding:8px;border:1px solid var(--scion-border,currentColor);border-radius:var(--scion-radius,6px);background:var(--scion-bg,transparent)}',
    '.field-list{margin:0;display:flex;flex-direction:column;gap:4px}',
    '.field-key{font-size:0.75rem;font-weight:600;opacity:0.8}',
    '.field-val{margin:0;font-size:0.84rem;white-space:pre-wrap;overflow-wrap:anywhere}',
    '.muted{font-size:0.8rem;opacity:0.8;color:var(--scion-text-muted,inherit)}',
    '.sr-only{position:absolute;width:1px;height:1px;padding:0;margin:-1px;overflow:clip;clip-path:inset(50%);white-space:nowrap;border:0}',
  ].join('');

  var HTMLElementBase = typeof HTMLElement === 'function' ? HTMLElement : Object;

  function ScionStatusCheckCard() {
    var self = Reflect.construct(HTMLElementBase, [], ScionStatusCheckCard);
    self._model = normalizeModel(null);
    self._reviewDraftSkip = false;
    self._lastReviewOpen = false;
    self._root = typeof self.attachShadow === 'function' ? self.attachShadow({ mode: 'open' }) : null;
    return self;
  }

  ScionStatusCheckCard.VERSION = KIT_VERSION;
  ScionStatusCheckCard.prototype = Object.create(HTMLElementBase.prototype);
  ScionStatusCheckCard.prototype.constructor = ScionStatusCheckCard;

  Object.defineProperty(ScionStatusCheckCard.prototype, 'kitVersion', {
    get: function () {
      return KIT_VERSION;
    },
    enumerable: true,
  });

  Object.defineProperty(ScionStatusCheckCard.prototype, 'model', {
    get: function () {
      return this._model;
    },
    set: function (value) {
      this.setModel(value);
    },
    enumerable: true,
  });

  ScionStatusCheckCard.prototype.setModel = function (value) {
    var next = normalizeModel(value);
    if (!next.reviewOpen || !this._lastReviewOpen) {
      this._reviewDraftSkip = false;
    }
    this._lastReviewOpen = next.reviewOpen;
    this._model = next;
    this._render();
  };

  ScionStatusCheckCard.prototype.connectedCallback = function () {
    this._render();
  };

  ScionStatusCheckCard.prototype._emit = function (name, detail) {
    if (typeof this.dispatchEvent !== 'function') return;
    var EventCtor = typeof CustomEvent === 'function' ? CustomEvent : null;
    if (!EventCtor) return;
    this.dispatchEvent(
      new EventCtor(name, {
        detail: detail === undefined ? null : detail,
        bubbles: true,
        composed: true,
      })
    );
  };

  ScionStatusCheckCard.prototype._el = function (doc, tag, className, text) {
    var el = doc.createElement(tag);
    if (className) el.className = className;
    if (text !== undefined && text !== null) el.textContent = String(text);
    return el;
  };

  ScionStatusCheckCard.prototype._render = function () {
    if (!this._root) return;
    var doc = this.ownerDocument || (typeof document !== 'undefined' ? document : null);
    if (!doc) return;
    var m = this._model;
    var self = this;

    while (this._root.firstChild) {
      this._root.removeChild(this._root.firstChild);
    }

    var style = doc.createElement('style');
    style.textContent = STYLES;
    this._root.appendChild(style);

    var container = this._el(doc, 'section', 'kit');
    container.setAttribute('aria-label', m.title);
    container.setAttribute('data-kit-version', KIT_VERSION);
    container.setAttribute('data-phase', m.phase);

    // Polite live region for pending and terminal state transitions.
    var live = this._el(doc, 'div', 'sr-only', m.liveAnnouncement || m.statusMessage);
    live.setAttribute('role', 'status');
    live.setAttribute('aria-live', 'polite');
    live.setAttribute('aria-atomic', 'true');
    live.setAttribute('data-kit-live', 'true');
    container.appendChild(live);

    // Header
    var head = this._el(doc, 'div', 'kit-head');
    head.appendChild(this._el(doc, 'h2', 'kit-title', m.title));
    var metaParts = [];
    if (m.version > 0) metaParts.push('v' + m.version);
    if (m.owner) metaParts.push('Owner: ' + m.owner);
    if (m.availability) metaParts.push(m.availability);
    if (metaParts.length > 0) {
      head.appendChild(this._el(doc, 'span', 'kit-meta', metaParts.join(' · ')));
    }
    container.appendChild(head);

    if (m.accessDenied) {
      var deniedBox = this._el(
        doc,
        'div',
        'notice notice-warn',
        m.reauthMessage ||
          'Access to this app is unavailable. Reauthorize or check your permissions to continue.'
      );
      deniedBox.setAttribute('role', 'alert');
      deniedBox.setAttribute('data-kit-denied', 'true');
      container.appendChild(deniedBox);
      this._root.appendChild(container);
      return;
    }

    if (m.statusMessage) {
      var statusNote = this._el(
        doc,
        'div',
        m.phase === 'failed' || m.phase === 'unknown' || m.phase === 'unavailable'
          ? 'notice notice-warn'
          : 'notice',
        m.statusMessage
      );
      statusNote.setAttribute('data-kit-status', 'true');
      container.appendChild(statusNote);
    }

    // 1. Recent checks section FIRST (before Run a new check).
    if (m.canRecover) {
      var recentSec = this._el(doc, 'div', 'section');
      recentSec.setAttribute('data-kit-section', 'recent');

      var recentHead = this._el(doc, 'div', 'section-head');
      recentHead.appendChild(this._el(doc, 'h3', 'section-title', 'Recent checks'));
      var refreshBtn = this._el(
        doc,
        'button',
        'btn',
        m.recentChecksLoading ? 'Refreshing…' : 'Refresh'
      );
      refreshBtn.type = 'button';
      refreshBtn.disabled = m.recentChecksLoading;
      refreshBtn.setAttribute('data-kit-action', 'refresh');
      refreshBtn.addEventListener('click', function () {
        self._emit('scion-check-refresh');
      });
      recentHead.appendChild(refreshBtn);
      recentSec.appendChild(recentHead);

      if (m.recentChecksNotice) {
        recentSec.appendChild(this._el(doc, 'div', 'muted', m.recentChecksNotice));
      }

      if (m.recentChecksError) {
        var errEl = this._el(doc, 'div', 'notice notice-warn', m.recentChecksError);
        errEl.setAttribute('role', 'alert');
        recentSec.appendChild(errEl);
      } else if (m.recentChecksLoaded && m.recentChecks.length === 0) {
        var emptyEl = this._el(doc, 'div', 'muted', m.recentChecksEmptyMessage);
        emptyEl.setAttribute('data-kit-recent-empty', 'true');
        recentSec.appendChild(emptyEl);
      } else if (m.recentChecks.length > 0) {
        var list = this._el(doc, 'ul', 'row-list');
        list.setAttribute('data-kit-recent-list', 'true');
        for (var i = 0; i < m.recentChecks.length; i++) {
          (function (row) {
            var li = self._el(doc, 'li', 'row-item');
            li.setAttribute('data-row-key', row.key);
            if (row.key === m.selectedCheckKey) {
              li.setAttribute('data-selected', 'true');
            }
            var info = self._el(doc, 'div', 'row-info');
            info.appendChild(self._el(doc, 'span', '', row.label));
            info.appendChild(self._el(doc, 'span', 'badge', row.state));
            if (row.createdAtText) {
              info.appendChild(self._el(doc, 'span', 'muted', row.createdAtText));
            }
            li.appendChild(info);

            var inspectBtn = self._el(doc, 'button', 'btn', 'Inspect');
            inspectBtn.type = 'button';
            inspectBtn.setAttribute('data-kit-action', 'inspect');
            inspectBtn.setAttribute('data-inspect-key', row.key);
            inspectBtn.addEventListener('click', function () {
              self._emit('scion-check-inspect', { key: row.key });
            });
            li.appendChild(inspectBtn);
            list.appendChild(li);
          })(m.recentChecks[i]);
        }
        recentSec.appendChild(list);
      }

      if (m.selectedResult) {
        var sr = m.selectedResult;
        var detail = this._el(doc, 'div', 'detail-box');
        detail.setAttribute('data-kit-detail', 'true');
        detail.setAttribute('data-detail-state', sr.state);

        var dHead = this._el(doc, 'div', 'section-head');
        dHead.appendChild(
          this._el(doc, 'span', 'section-title', sr.label || m.actionLabel)
        );
        dHead.appendChild(this._el(doc, 'span', 'badge', sr.state));
        detail.appendChild(dHead);

        if (sr.statusText) {
          detail.appendChild(this._el(doc, 'div', 'muted', sr.statusText));
        }
        if (sr.state === 'completed' && sr.fields.length > 0) {
          var fl = this._el(doc, 'dl', 'field-list');
          fl.setAttribute('data-kit-result-fields', 'true');
          for (var fIdx = 0; fIdx < sr.fields.length; fIdx++) {
            fl.appendChild(this._el(doc, 'dt', 'field-key', sr.fields[fIdx].key));
            fl.appendChild(this._el(doc, 'dd', 'field-val', sr.fields[fIdx].value));
          }
          detail.appendChild(fl);
        }
        if (sr.errorMessage) {
          var dErr = this._el(doc, 'div', 'notice notice-warn', sr.errorMessage);
          dErr.setAttribute('role', 'alert');
          detail.appendChild(dErr);
        }
        if (sr.timedOut && sr.canInspectAgain && m.selectedCheckKey) {
          var againBtn = this._el(doc, 'button', 'btn', 'Inspect again');
          againBtn.type = 'button';
          againBtn.setAttribute('data-kit-action', 'inspect-again');
          againBtn.addEventListener('click', function () {
            self._emit('scion-check-inspect', { key: m.selectedCheckKey });
          });
          detail.appendChild(againBtn);
        }
        recentSec.appendChild(detail);
      }

      container.appendChild(recentSec);
    }

    // 2. Run a new check section SECOND.
    var runSec = this._el(doc, 'div', 'section');
    runSec.setAttribute('data-kit-section', 'run');
    runSec.appendChild(this._el(doc, 'h3', 'section-title', 'Run a new check'));

    var controls = this._el(doc, 'div', 'controls');
    var runBtn = this._el(
      doc,
      'button',
      'btn btn-primary',
      m.phase === 'submitting' ? 'Submitting…' : m.actionLabel
    );
    runBtn.type = 'button';
    runBtn.disabled = !m.canRun || m.phase === 'submitting' || m.reviewOpen;
    runBtn.setAttribute('data-kit-action', 'run');
    runBtn.addEventListener('click', function () {
      self._emit('scion-check-run');
    });
    controls.appendChild(runBtn);

    if (m.skipConfirmationActive && m.allowSkipConfirmation) {
      var skipBadge = this._el(doc, 'span', 'badge', 'Confirmation off');
      skipBadge.setAttribute('data-kit-skip-indicator', 'true');
      controls.appendChild(skipBadge);

      var restoreBtn = this._el(doc, 'button', 'btn', 'Restore confirmation');
      restoreBtn.type = 'button';
      restoreBtn.setAttribute('data-kit-action', 'restore-review');
      restoreBtn.addEventListener('click', function () {
        self._emit('scion-check-restore-review');
      });
      controls.appendChild(restoreBtn);
    }
    runSec.appendChild(controls);

    if (m.reviewOpen) {
      var review = this._el(doc, 'div', 'review-box');
      review.setAttribute('role', 'region');
      review.setAttribute('aria-label', 'Review action before running');
      review.setAttribute('data-kit-review', 'true');

      var dl = this._el(doc, 'dl', 'review-dl');
      dl.appendChild(this._el(doc, 'dt', '', 'Source'));
      dl.appendChild(this._el(doc, 'dd', '', m.title));
      dl.appendChild(this._el(doc, 'dt', '', 'Version'));
      dl.appendChild(this._el(doc, 'dd', '', m.version > 0 ? 'v' + m.version : 'unknown'));
      dl.appendChild(this._el(doc, 'dt', '', 'Owner'));
      dl.appendChild(this._el(doc, 'dd', '', m.owner || 'owning agent'));
      dl.appendChild(this._el(doc, 'dt', '', 'Action'));
      dl.appendChild(this._el(doc, 'dd', '', m.actionLabel));
      dl.appendChild(this._el(doc, 'dt', '', 'Input'));
      dl.appendChild(this._el(doc, 'dd', '', m.reviewInputSummary));
      review.appendChild(dl);

      if (m.allowSkipConfirmation) {
        var cbLabel = this._el(doc, 'label', 'checkbox-label');
        var cb = doc.createElement('input');
        cb.type = 'checkbox';
        cb.checked = this._reviewDraftSkip;
        cb.setAttribute('data-kit-skip-checkbox', 'true');
        cb.addEventListener('change', function () {
          self._reviewDraftSkip = Boolean(cb.checked);
        });
        cbLabel.appendChild(cb);
        cbLabel.appendChild(
          doc.createTextNode('Skip confirmation for this action while this card is open')
        );
        review.appendChild(cbLabel);
      }

      var reviewActions = this._el(doc, 'div', 'controls');
      var confirmBtn = this._el(
        doc,
        'button',
        'btn btn-primary',
        m.phase === 'submitting' ? 'Submitting…' : 'Confirm'
      );
      confirmBtn.type = 'button';
      confirmBtn.disabled = m.phase === 'submitting';
      confirmBtn.setAttribute('data-kit-action', 'confirm');
      confirmBtn.addEventListener('click', function () {
        confirmBtn.disabled = true;
        self._emit('scion-check-confirm', {
          skipConfirmation: m.allowSkipConfirmation ? Boolean(self._reviewDraftSkip) : false,
        });
      });
      reviewActions.appendChild(confirmBtn);

      var cancelBtn = this._el(doc, 'button', 'btn', 'Cancel');
      cancelBtn.type = 'button';
      cancelBtn.disabled = m.phase === 'submitting';
      cancelBtn.setAttribute('data-kit-action', 'cancel');
      cancelBtn.addEventListener('click', function () {
        self._reviewDraftSkip = false;
        self._emit('scion-check-cancel');
      });
      reviewActions.appendChild(cancelBtn);

      review.appendChild(reviewActions);
      runSec.appendChild(review);
    }

    container.appendChild(runSec);
    this._root.appendChild(container);
  };

  if (typeof customElements !== 'undefined' && typeof customElements.define === 'function') {
    if (!customElements.get(TAG_NAME)) {
      customElements.define(TAG_NAME, ScionStatusCheckCard);
    }
  }

  root.__scionStatusCheckCardKit = Object.freeze({
    version: KIT_VERSION,
    tagName: TAG_NAME,
    supportedActionName: SUPPORTED_ACTION_NAME,
    ElementClass: ScionStatusCheckCard,
    matchZeroInputStatusAction: matchZeroInputStatusAction,
    validateResultOutput: validateResultOutput,
    normalizeModel: normalizeModel,
  });
})(typeof globalThis !== 'undefined' ? globalThis : window);
