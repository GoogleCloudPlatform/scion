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
 * Generic, zero-dependency Web Component for schema-driven typed controls and
 * readable flat shared state in Scion MCP Apps (ptone/scion#12965, #12369).
 *
 * Pure presentation + semantic intent emitter:
 * - Zero hardcoded application identifiers, action names, or field names.
 * - No transport, no storage, no tokens, no signed bindings, no timers.
 * - Renders all dynamic strings via textContent / createTextNode only.
 * - Emits semantic CustomEvents only:
 *     scion-app-run ({ action: string, input: Object })
 *     scion-app-cancel
 *     scion-app-confirm ({ skipConfirmation: boolean })
 *     scion-app-restore-review ({ action: string })
 *     scion-app-reload
 *     scion-app-refresh
 *     scion-app-inspect ({ key: string })
 */
(function (root) {
  'use strict';

  var KIT_VERSION = '1.0.0';
  var TAG_NAME = 'scion-typed-app-card';
  var IDENT_RE = /^[A-Za-z][A-Za-z0-9_]{0,63}$/;
  var DIGITS_RE = /^\d+$/;
  var INT_INPUT_RE = /^-?\d+$/;
  var MIN_APP_INT = -2147483647;
  var MAX_APP_INT = 2147483647;
  var MAX_ACTIONS = 16;
  var MAX_FIELDS = 16;
  var MAX_LABEL_RUNES = 80;
  var MAX_STRING_LEN = 2000;
  var MAX_ENUM_VALUES = 32;
  var MAX_ENUM_RUNES = 80;
  var VALID_FIELD_KINDS = { string: true, boolean: true, integer: true, enum: true };
  var ALLOWED_SCHEMA_KEYS = {
    kind: true,
    type: true,
    maxLength: true,
    minimum: true,
    maximum: true,
    enum: true,
  };
  var FORBIDDEN_KEYS = { __proto__: true, constructor: true, prototype: true };

  function isPlainObject(v) {
    if (!v || typeof v !== 'object' || Array.isArray(v)) return false;
    var proto = Object.getPrototypeOf(v);
    return proto === null || Object.getPrototypeOf(proto) === null;
  }

  function safeString(v, fallback) {
    return typeof v === 'string' ? v : fallback || '';
  }

  function safeBool(v) {
    return v === true;
  }

  function safeNonNegInt(v) {
    return typeof v === 'number' && Number.isSafeInteger(v) && v >= 0 ? v : 0;
  }

  function runeLength(str) {
    return Array.from(str).length;
  }

  function isValidPlainLabel(str, maxRunes) {
    if (typeof str !== 'string' || str.length === 0) return false;
    if (runeLength(str) > maxRunes) return false;
    for (var i = 0; i < str.length; i++) {
      var code = str.charCodeAt(i);
      if (code < 0x20 || code === 0x7f) return false;
    }
    return true;
  }

  function isSafeIdentifier(name) {
    return typeof name === 'string' && !FORBIDDEN_KEYS[name] && IDENT_RE.test(name);
  }

  function validateTypedFieldSchema(schema) {
    if (!isPlainObject(schema)) return null;
    var keys = Object.keys(schema);
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      if (FORBIDDEN_KEYS[k] || !ALLOWED_SCHEMA_KEYS[k]) return null;
    }
    var kind = schema.kind;
    if (typeof kind !== 'string' || !VALID_FIELD_KINDS[kind]) return null;

    if (schema.type !== undefined) {
      if (kind === 'enum' || typeof schema.type !== 'string' || schema.type !== kind) {
        return null;
      }
    }

    if (kind === 'string') {
      if (schema.enum !== undefined || schema.minimum !== undefined || schema.maximum !== undefined) {
        return null;
      }
      var maxLen = MAX_STRING_LEN;
      if (schema.maxLength !== undefined) {
        if (
          typeof schema.maxLength !== 'number' ||
          !Number.isSafeInteger(schema.maxLength) ||
          schema.maxLength < 1 ||
          schema.maxLength > MAX_STRING_LEN
        ) {
          return null;
        }
        maxLen = schema.maxLength;
      }
      return { kind: 'string', maxLength: maxLen };
    }

    if (kind === 'boolean') {
      if (
        schema.enum !== undefined ||
        schema.maxLength !== undefined ||
        schema.minimum !== undefined ||
        schema.maximum !== undefined
      ) {
        return null;
      }
      return { kind: 'boolean' };
    }

    if (kind === 'integer') {
      if (schema.enum !== undefined || schema.maxLength !== undefined) {
        return null;
      }
      var out = { kind: 'integer' };
      if (schema.minimum !== undefined) {
        if (
          typeof schema.minimum !== 'number' ||
          !Number.isSafeInteger(schema.minimum) ||
          schema.minimum < MIN_APP_INT ||
          schema.minimum > MAX_APP_INT
        ) {
          return null;
        }
        out.minimum = schema.minimum;
      }
      if (schema.maximum !== undefined) {
        if (
          typeof schema.maximum !== 'number' ||
          !Number.isSafeInteger(schema.maximum) ||
          schema.maximum < MIN_APP_INT ||
          schema.maximum > MAX_APP_INT
        ) {
          return null;
        }
        out.maximum = schema.maximum;
      }
      if (out.minimum !== undefined && out.maximum !== undefined && out.minimum > out.maximum) {
        return null;
      }
      return out;
    }

    if (kind === 'enum') {
      if (
        schema.maxLength !== undefined ||
        schema.minimum !== undefined ||
        schema.maximum !== undefined
      ) {
        return null;
      }
      if (
        !Array.isArray(schema.enum) ||
        schema.enum.length < 1 ||
        schema.enum.length > MAX_ENUM_VALUES
      ) {
        return null;
      }
      var seen = Object.create(null);
      var values = [];
      for (var j = 0; j < schema.enum.length; j++) {
        var ev = schema.enum[j];
        if (!isValidPlainLabel(ev, MAX_ENUM_RUNES) || seen[ev]) return null;
        seen[ev] = true;
        values.push(ev);
      }
      return { kind: 'enum', enum: values };
    }

    return null;
  }

  function normalizeFieldMap(rawMap, minFields, maxFields) {
    if (!isPlainObject(rawMap)) return null;
    var keys = Object.keys(rawMap);
    if (keys.length < minFields || keys.length > maxFields) return null;
    var out = Object.create(null);
    keys.sort();
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      if (!isSafeIdentifier(k)) return null;
      var norm = validateTypedFieldSchema(rawMap[k]);
      if (!norm) return null;
      out[k] = norm;
    }
    return out;
  }

  /**
   * Resolves an action's confirmation policy fail-closed:
   * undefined / '' / 'default' -> 'default'
   * 'none' -> 'none'
   * 'always' or any other non-empty / non-string value -> 'always'
   */
  function resolveActionConfirmation(raw) {
    if (raw === undefined || raw === '' || raw === 'default') return 'default';
    if (raw === 'none') return 'none';
    return 'always';
  }

  /**
   * Normalizes and validates declared manifest v1 typed actions.
   * Rejects duplicate names, unsafe keys, ambiguous field types, or unsupported
   * modes/schemas by returning null.
   */
  function normalizeTypedActions(rawActions) {
    if (!Array.isArray(rawActions) || rawActions.length < 1 || rawActions.length > MAX_ACTIONS) {
      return null;
    }
    var seenNames = Object.create(null);
    var result = [];
    for (var i = 0; i < rawActions.length; i++) {
      var act = rawActions[i];
      if (!isPlainObject(act)) return null;
      if (!isSafeIdentifier(act.name) || seenNames[act.name]) return null;
      if (!isValidPlainLabel(act.label, MAX_LABEL_RUNES)) return null;
      if (act.mode !== 'typed') return null;

      var input = normalizeFieldMap(act.input, 0, MAX_FIELDS);
      if (!input) return null;
      var output = normalizeFieldMap(act.output, 1, MAX_FIELDS);
      if (!output) return null;

      seenNames[act.name] = true;
      result.push({
        name: act.name,
        label: act.label,
        mode: 'typed',
        confirmation: resolveActionConfirmation(act.confirmation),
        input: input,
        output: output,
      });
    }
    return result;
  }

  function validateTypedValue(val, schema) {
    if (!schema) return { ok: false, error: 'Missing field schema.' };
    if (schema.kind === 'string') {
      if (typeof val !== 'string') return { ok: false, error: 'Expected a string value.' };
      if (val.indexOf('\0') !== -1) return { ok: false, error: 'NUL characters are not allowed.' };
      var maxLen = typeof schema.maxLength === 'number' ? schema.maxLength : MAX_STRING_LEN;
      if (runeLength(val) > maxLen) {
        return { ok: false, error: 'Must be at most ' + maxLen + ' characters.' };
      }
      return { ok: true, value: val };
    }
    if (schema.kind === 'boolean') {
      if (typeof val !== 'boolean') return { ok: false, error: 'Expected a boolean value.' };
      return { ok: true, value: val };
    }
    if (schema.kind === 'integer') {
      if (typeof val !== 'number' || !Number.isSafeInteger(val)) {
        return { ok: false, error: 'Expected a whole integer.' };
      }
      if (val < MIN_APP_INT || val > MAX_APP_INT) {
        return { ok: false, error: 'Integer is out of allowed 32-bit range.' };
      }
      if (typeof schema.minimum === 'number' && val < schema.minimum) {
        return { ok: false, error: 'Must be at least ' + schema.minimum + '.' };
      }
      if (typeof schema.maximum === 'number' && val > schema.maximum) {
        return { ok: false, error: 'Must be at most ' + schema.maximum + '.' };
      }
      return { ok: true, value: val };
    }
    if (schema.kind === 'enum') {
      if (typeof val !== 'string' || !Array.isArray(schema.enum) || schema.enum.indexOf(val) === -1) {
        return { ok: false, error: 'Must match one of the allowed options.' };
      }
      return { ok: true, value: val };
    }
    return { ok: false, error: 'Unsupported field kind.' };
  }

  /**
   * Validates rawInput against an action's normalized input schema with exact-key checks.
   */
  function validateTypedInput(rawInput, inputSchema) {
    if (!isPlainObject(rawInput) || !isPlainObject(inputSchema)) {
      return { ok: false, error: 'Input must be an object matching the declared schema.' };
    }
    var schemaKeys = Object.keys(inputSchema).sort();
    var inputKeys = Object.keys(rawInput);
    if (inputKeys.length !== schemaKeys.length) {
      return { ok: false, error: 'Input keys must exactly match the declared action fields.' };
    }
    for (var i = 0; i < inputKeys.length; i++) {
      var ik = inputKeys[i];
      if (FORBIDDEN_KEYS[ik] || !Object.prototype.hasOwnProperty.call(inputSchema, ik)) {
        return { ok: false, error: 'Unexpected input field: ' + ik };
      }
    }
    var canonical = {};
    for (var j = 0; j < schemaKeys.length; j++) {
      var k = schemaKeys[j];
      var res = validateTypedValue(rawInput[k], inputSchema[k]);
      if (!res.ok) {
        return { ok: false, error: k + ': ' + res.error };
      }
      canonical[k] = res.value;
    }
    return { ok: true, value: canonical };
  }

  /**
   * Validates a completed action result against the declared output schema and
   * returns sorted plain-text key/value pairs, or null if invalid.
   */
  function validateTypedOutput(rawOutput, outputSchema) {
    if (!isPlainObject(rawOutput) || !isPlainObject(outputSchema)) return null;
    var schemaKeys = Object.keys(outputSchema).sort();
    var outputKeys = Object.keys(rawOutput);
    if (schemaKeys.length === 0 || outputKeys.length !== schemaKeys.length) return null;
    for (var i = 0; i < outputKeys.length; i++) {
      var okKey = outputKeys[i];
      if (FORBIDDEN_KEYS[okKey] || !Object.prototype.hasOwnProperty.call(outputSchema, okKey)) {
        return null;
      }
    }
    var fields = [];
    for (var j = 0; j < schemaKeys.length; j++) {
      var k = schemaKeys[j];
      var check = validateTypedValue(rawOutput[k], outputSchema[k]);
      if (!check.ok) return null;
      fields.push({ key: k, value: String(check.value) });
    }
    return fields;
  }

  /**
   * Returns true if obj is a plain object whose values are all flat scalars
   * (string without NUL, boolean, or safe integer).
   */
  function isFlatScalarState(obj) {
    if (!isPlainObject(obj)) return false;
    var keys = Object.keys(obj);
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      if (!k || FORBIDDEN_KEYS[k]) return false;
      var v = obj[k];
      if (typeof v === 'string') {
        if (v.indexOf('\0') !== -1) return false;
      } else if (typeof v === 'boolean') {
        // valid
      } else if (typeof v === 'number') {
        if (!Number.isSafeInteger(v)) return false;
      } else {
        return false;
      }
    }
    return true;
  }

  /**
   * Parses a flat key into { prefix, indexStr, indexNum, field } if it has
   * exactly one numeric segment surrounded by non-empty prefix and field parts.
   * Returns { kind: 'ambiguous' } if multiple numeric segments exist, or
   * { kind: 'scalar' } if no numeric middle segment exists.
   */
  function classifyFlatKey(key) {
    var parts = key.split('_');
    if (parts.length < 3) return { kind: 'scalar' };
    var numericPositions = [];
    for (var i = 1; i < parts.length - 1; i++) {
      if (DIGITS_RE.test(parts[i])) {
        numericPositions.push(i);
      }
    }
    if (numericPositions.length === 0) return { kind: 'scalar' };
    if (numericPositions.length > 1) return { kind: 'ambiguous' };
    var pos = numericPositions[0];
    var prefix = parts.slice(0, pos).join('_');
    var indexStr = parts[pos];
    var field = parts.slice(pos + 1).join('_');
    if (!prefix || !field) return { kind: 'scalar' };
    var indexNum = Number(indexStr);
    if (!Number.isSafeInteger(indexNum) || indexNum < 0) return { kind: 'ambiguous' };
    return {
      kind: 'grouped',
      prefix: prefix,
      indexStr: indexStr,
      indexNum: indexNum,
      field: field,
    };
  }

  /**
   * Groups flat state keys of the form prefix_index_field into structured rows
   * sorted by numeric index, while keeping scalars and ambiguous keys as exact
   * flat key/value pairs. Grouping affects layout only; zero and false remain
   * distinct from absent.
   */
  function groupFlatState(stateObj) {
    if (!isFlatScalarState(stateObj)) {
      return { groups: [], scalars: [] };
    }
    var keys = Object.keys(stateObj).sort();
    var candidates = Object.create(null); // prefix -> { keys: [], rows: Map<indexNum, ...>, ambiguous: bool }
    var scalars = [];

    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      var val = stateObj[k];
      var cls = classifyFlatKey(k);
      if (cls.kind !== 'grouped') {
        scalars.push({ key: k, value: val, valueType: typeof val });
        continue;
      }
      var bucket = candidates[cls.prefix];
      if (!bucket) {
        bucket = {
          prefix: cls.prefix,
          rawKeys: [],
          rowsByIndex: Object.create(null),
          fieldSet: Object.create(null),
          ambiguous: false,
        };
        candidates[cls.prefix] = bucket;
      }
      bucket.rawKeys.push(k);
      var rowKey = String(cls.indexNum);
      var row = bucket.rowsByIndex[rowKey];
      if (!row) {
        row = {
          indexNum: cls.indexNum,
          indexStr: cls.indexStr,
          cells: Object.create(null),
        };
        bucket.rowsByIndex[rowKey] = row;
      } else if (row.indexStr !== cls.indexStr && Object.prototype.hasOwnProperty.call(row.cells, cls.field)) {
        bucket.ambiguous = true;
      }
      if (Object.prototype.hasOwnProperty.call(row.cells, cls.field)) {
        bucket.ambiguous = true;
      } else {
        row.cells[cls.field] = {
          key: k,
          field: cls.field,
          value: val,
          valueType: typeof val,
        };
        bucket.fieldSet[cls.field] = true;
      }
    }

    var groups = [];
    var prefixes = Object.keys(candidates).sort();
    for (var pIdx = 0; pIdx < prefixes.length; pIdx++) {
      var b = candidates[prefixes[pIdx]];
      var fieldNames = Object.keys(b.fieldSet).sort();
      var rowKeys = Object.keys(b.rowsByIndex);
      var qualifies = !b.ambiguous && (rowKeys.length >= 2 || fieldNames.length >= 2);
      if (!qualifies) {
        for (var rIdx = 0; rIdx < b.rawKeys.length; rIdx++) {
          var fk = b.rawKeys[rIdx];
          scalars.push({ key: fk, value: stateObj[fk], valueType: typeof stateObj[fk] });
        }
        continue;
      }
      var rows = [];
      for (var rkIdx = 0; rkIdx < rowKeys.length; rkIdx++) {
        rows.push(b.rowsByIndex[rowKeys[rkIdx]]);
      }
      rows.sort(function (a, c) {
        return a.indexNum - c.indexNum;
      });
      groups.push({
        prefix: b.prefix,
        fields: fieldNames,
        rows: rows,
      });
    }

    scalars.sort(function (a, b) {
      return a.key < b.key ? -1 : a.key > b.key ? 1 : 0;
    });

    return { groups: groups, scalars: scalars };
  }

  function formatScalar(val) {
    if (val === undefined) return '—';
    if (typeof val === 'boolean') return val ? 'true' : 'false';
    if (typeof val === 'number') return String(val);
    return String(val);
  }

  function normalizeModel(raw) {
    var src = isPlainObject(raw) ? raw : {};
    var actions = normalizeTypedActions(src.actions) || [];
    var actionsByName = Object.create(null);
    for (var actIdx = 0; actIdx < actions.length; actIdx++) {
      actionsByName[actions[actIdx].name] = actions[actIdx];
    }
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
          fields.push({ key: f.key, value: safeString(f.value, '') });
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

    var pendingReview = null;
    if (isPlainObject(src.pendingReview) && typeof src.pendingReview.actionName === 'string') {
      var reviewFields = [];
      if (Array.isArray(src.pendingReview.inputFields)) {
        for (var k = 0; k < src.pendingReview.inputFields.length; k++) {
          var rf = src.pendingReview.inputFields[k];
          if (!isPlainObject(rf) || typeof rf.key !== 'string') continue;
          reviewFields.push({ key: rf.key, value: safeString(rf.value, '') });
        }
      }
      pendingReview = {
        actionName: src.pendingReview.actionName,
        actionLabel: safeString(src.pendingReview.actionLabel, src.pendingReview.actionName),
        inputFields: reviewFields,
      };
    }

    var skipMap = Object.create(null);
    if (isPlainObject(src.skipConfirmationByAction)) {
      var skKeys = Object.keys(src.skipConfirmationByAction);
      for (var sIdx = 0; sIdx < skKeys.length; sIdx++) {
        var sk = skKeys[sIdx];
        if (!FORBIDDEN_KEYS[sk] && src.skipConfirmationByAction[sk] === true) {
          var skAction = actionsByName[sk];
          if (!skAction || skAction.confirmation === 'default') {
            skipMap[sk] = true;
          }
        }
      }
    }

    var stateSnapshot = isFlatScalarState(src.stateSnapshot) ? src.stateSnapshot : null;
    var stateStatus = safeString(src.stateStatus, stateSnapshot ? 'ready' : 'unknown');

    return {
      title: safeString(src.title, 'Interactive App'),
      version: safeNonNegInt(src.version),
      owner: safeString(src.owner, ''),
      availability: safeString(src.availability, ''),
      phase: safeString(src.phase, 'idle'),
      canRun: safeBool(src.canRun),
      canReload: safeBool(src.canReload),
      canRecover: safeBool(src.canRecover),
      actions: actions,
      stateStatus: stateStatus,
      stateScope: safeString(src.stateScope, ''),
      stateRevision: safeNonNegInt(src.stateRevision),
      stateSnapshot: stateSnapshot,
      syncState: safeString(src.syncState, 'idle'),
      syncMessage: safeString(src.syncMessage, ''),
      reviewOpen: safeBool(src.reviewOpen) && Boolean(pendingReview),
      pendingReview: pendingReview,
      skipConfirmationByAction: skipMap,
      recentChecks: rows,
      recentChecksLoaded: safeBool(src.recentChecksLoaded),
      recentChecksLoading: safeBool(src.recentChecksLoading),
      recentChecksEmptyMessage: safeString(
        src.recentChecksEmptyMessage,
        'No matching requests in the last five requests for this version.'
      ),
      recentChecksError: safeString(src.recentChecksError, ''),
      recentChecksNotice: safeString(
        src.recentChecksNotice,
        'Showing up to 5 recent requests for this version.'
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
    ':host{display:block;font-family:inherit;color:var(--scion-text,#0f172a)}',
    '*,*::before,*::after{box-sizing:border-box}',
    '.kit{display:flex;flex-direction:column;gap:12px;padding-top:4px;background:transparent}',
    '.kit-head{display:flex;align-items:baseline;justify-content:space-between;gap:6px 10px;flex-wrap:wrap}',
    '.kit-title{margin:0;font-size:0.95rem;font-weight:600;overflow-wrap:anywhere;min-width:0}',
    '.kit-meta{font-size:0.78rem;color:var(--scion-text-muted,#475569);overflow-wrap:anywhere}',
    '.section{display:flex;flex-direction:column;gap:8px;padding-top:10px;border-top:1px solid var(--scion-border-subtle,#e2e8f0)}',
    '.section-secondary{opacity:0.95}',
    '.section-head{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap}',
    '.section-title{margin:0;font-size:0.86rem;font-weight:600;letter-spacing:0.01em}',
    '.controls{display:flex;align-items:center;gap:6px;flex-wrap:wrap}',
    '.btn{display:inline-flex;align-items:center;justify-content:center;gap:4px;min-height:30px;padding:4px 11px;border-radius:var(--scion-radius,6px);border:1px solid var(--scion-border,#cbd5e1);background:var(--scion-surface,#ffffff);color:var(--scion-text,#0f172a);font:inherit;font-size:0.82rem;font-weight:500;cursor:pointer;max-width:100%;overflow-wrap:anywhere}',
    '.btn:hover:not(:disabled){background:var(--scion-surface-subtle,#f1f5f9)}',
    '.btn-primary{font-weight:600;background:var(--scion-primary,#1d4ed8);color:var(--scion-primary-text,#ffffff);border-color:var(--scion-primary,#1d4ed8)}',
    '.btn-primary:hover:not(:disabled){background:var(--scion-primary-hover,#1e40af);border-color:var(--scion-primary-hover,#1e40af)}',
    '.btn-active{background:var(--scion-selected-bg,#eff6ff);border:2px solid var(--scion-primary,#1d4ed8);font-weight:600}',
    '.btn-chip{min-height:24px;padding:1px 8px;font-size:0.78rem;border-radius:999px;font-variant-numeric:tabular-nums}',
    '.btn:disabled{opacity:0.5;cursor:not-allowed;border-style:dashed}',
    '.btn:focus-visible,input:focus-visible,select:focus-visible{outline:2px solid var(--scion-primary,#1d4ed8);outline-offset:2px}',
    '.badge{display:inline-block;padding:1px 7px;border-radius:999px;border:1px solid var(--scion-border,#cbd5e1);background:var(--scion-surface-subtle,#f1f5f9);color:var(--scion-text,#0f172a);font-size:0.74rem;font-weight:600}',
    '.badge-bool-true{border-style:solid;font-weight:700}',
    '.badge-bool-false{border-style:dashed;color:var(--scion-text-muted,#475569)}',
    '.notice{padding:8px 10px;border-radius:var(--scion-radius,6px);border:1px solid var(--scion-border,#cbd5e1);border-left-width:3px;font-size:0.82rem;background:var(--scion-surface-subtle,#f1f5f9);color:var(--scion-text,#0f172a);overflow-wrap:anywhere}',
    '.notice-warn{border-color:var(--scion-warning-border,#d97706);background:var(--scion-warning-bg,#fef3c7);color:var(--scion-warning-text,#92400e)}',
    '.notice-error{border-color:var(--scion-error-border,#dc2626);background:var(--scion-error-bg,#fee2e2);color:var(--scion-error-text,#991b1b)}',
    '.state-table-wrap{overflow-x:auto;border:1px solid var(--scion-border-subtle,#e2e8f0);border-radius:var(--scion-radius,6px)}',
    '.state-table{width:100%;border-collapse:collapse;font-size:0.82rem}',
    '.state-table th,.state-table td{padding:6px 8px;border-bottom:1px solid var(--scion-border-subtle,#e2e8f0);text-align:left;vertical-align:middle;overflow-wrap:anywhere}',
    '.state-table tr:last-child td{border-bottom:none}',
    '.state-table th{font-weight:600;font-size:0.76rem;color:var(--scion-text-muted,#475569);background:var(--scion-surface-subtle,#f1f5f9)}',
    '.scalar-dl{margin:0;display:grid;grid-template-columns:minmax(0,auto) minmax(0,1fr);gap:4px 12px;font-size:0.82rem}',
    '.scalar-dl dt{font-weight:600;color:var(--scion-text-muted,#475569);overflow-wrap:anywhere}',
    '.scalar-dl dd{margin:0;overflow-wrap:anywhere}',
    '.form-box{display:flex;flex-direction:column;gap:10px;padding:12px;border:1px solid var(--scion-border,#cbd5e1);border-radius:var(--scion-radius,6px);background:var(--scion-surface-subtle,#f1f5f9)}',
    '.field-row{display:flex;flex-direction:column;gap:4px;min-width:0}',
    '.field-label{font-size:0.8rem;font-weight:600;overflow-wrap:anywhere}',
    '.field-input{padding:6px 8px;min-height:32px;border-radius:var(--scion-radius,6px);border:1px solid var(--scion-border,#cbd5e1);background:var(--scion-surface,#ffffff);color:var(--scion-text,#0f172a);font:inherit;font-size:0.84rem;width:100%}',
    '.checkbox-label{display:inline-flex;align-items:center;gap:6px;font-size:0.82rem;cursor:pointer;overflow-wrap:anywhere}',
    '.review-box{display:flex;flex-direction:column;gap:10px;padding:12px;border:2px solid var(--scion-primary,#1d4ed8);border-radius:var(--scion-radius,6px);background:var(--scion-selected-bg,#eff6ff)}',
    '.row-list{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:6px}',
    '.row-item{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap;padding:6px 8px;border:1px solid var(--scion-border-subtle,#e2e8f0);border-radius:var(--scion-radius,6px);background:var(--scion-surface-subtle,#f1f5f9)}',
    '.row-item[data-selected="true"]{border:2px solid var(--scion-primary,#1d4ed8);background:var(--scion-selected-bg,#eff6ff)}',
    '.row-info{display:flex;align-items:center;gap:6px;flex-wrap:wrap;min-width:0;font-size:0.82rem}',
    '.detail-box{display:flex;flex-direction:column;gap:6px;padding:10px;border:1px solid var(--scion-border,#cbd5e1);border-radius:var(--scion-radius,6px);background:var(--scion-surface-subtle,#f1f5f9)}',
    '.field-list{margin:0;display:flex;flex-direction:column;gap:4px}',
    '.field-key{font-size:0.75rem;font-weight:600;color:var(--scion-text-muted,#475569)}',
    '.field-val{margin:0;font-size:0.84rem;white-space:pre-wrap;overflow-wrap:anywhere}',
    '.muted{font-size:0.8rem;color:var(--scion-text-muted,#475569);overflow-wrap:anywhere}',
    '.sr-only{position:absolute;width:1px;height:1px;padding:0;margin:-1px;overflow:clip;clip-path:inset(50%);white-space:nowrap;border:0}',
    '@media (max-width:420px){.scalar-dl{grid-template-columns:1fr}.kit-head,.section-head{flex-direction:column;align-items:flex-start}}',
  ].join('');

  var HTMLElementBase = typeof HTMLElement === 'function' ? HTMLElement : Object;

  function ScionTypedAppCard() {
    var self = Reflect.construct(HTMLElementBase, [], ScionTypedAppCard);
    self._model = normalizeModel(null);
    self._selectedActionName = '';
    self._draftInputs = Object.create(null); // actionName -> { fieldName: rawValue }
    self._draftSources = Object.create(null); // actionName -> { fieldName: sourceLabel }
    self._validationError = '';
    self._pickedInteger = null; // { value: number, sourceKey: string, sourceLabel: string }
    self._reviewDraftSkip = false;
    self._lastReviewOpen = false;
    self._root = typeof self.attachShadow === 'function' ? self.attachShadow({ mode: 'open' }) : null;
    return self;
  }

  ScionTypedAppCard.VERSION = KIT_VERSION;
  ScionTypedAppCard.prototype = Object.create(HTMLElementBase.prototype);
  ScionTypedAppCard.prototype.constructor = ScionTypedAppCard;

  Object.defineProperty(ScionTypedAppCard.prototype, 'kitVersion', {
    get: function () {
      return KIT_VERSION;
    },
    enumerable: true,
  });

  Object.defineProperty(ScionTypedAppCard.prototype, 'model', {
    get: function () {
      return this._model;
    },
    set: function (value) {
      this.setModel(value);
    },
    enumerable: true,
  });

  ScionTypedAppCard.prototype.setModel = function (value) {
    var next = normalizeModel(value);
    if (!next.reviewOpen || !this._lastReviewOpen) {
      this._reviewDraftSkip = false;
    } else if (next.pendingReview) {
      var revAct = null;
      for (var rActIdx = 0; rActIdx < next.actions.length; rActIdx++) {
        if (next.actions[rActIdx].name === next.pendingReview.actionName) {
          revAct = next.actions[rActIdx];
          break;
        }
      }
      if (!revAct || resolveActionConfirmation(revAct.confirmation) !== 'default') {
        this._reviewDraftSkip = false;
      }
    }
    this._lastReviewOpen = next.reviewOpen;

    // On access denial, clear all local UI drafts and picked state immediately.
    if (next.accessDenied) {
      this._selectedActionName = '';
      this._draftInputs = Object.create(null);
      this._draftSources = Object.create(null);
      this._validationError = '';
      this._pickedInteger = null;
    } else {
      // Keep selected action only if still present in the current contract.
      var foundSelected = false;
      for (var i = 0; i < next.actions.length; i++) {
        if (next.actions[i].name === this._selectedActionName) {
          foundSelected = true;
          break;
        }
      }
      if (!foundSelected) {
        this._selectedActionName = next.actions.length === 1 ? next.actions[0].name : '';
        this._validationError = '';
      }
    }

    this._model = next;
    this._render();
  };

  ScionTypedAppCard.prototype.connectedCallback = function () {
    this._render();
  };

  ScionTypedAppCard.prototype._emit = function (name, detail) {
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

  ScionTypedAppCard.prototype._el = function (doc, tag, className, text) {
    var el = doc.createElement(tag);
    if (className) el.className = className;
    if (text !== undefined && text !== null) el.textContent = String(text);
    return el;
  };

  ScionTypedAppCard.prototype._getActionByName = function (name) {
    for (var i = 0; i < this._model.actions.length; i++) {
      if (this._model.actions[i].name === name) return this._model.actions[i];
    }
    return null;
  };

  ScionTypedAppCard.prototype._ensureDraft = function (action) {
    var draft = this._draftInputs[action.name];
    if (!draft) {
      draft = Object.create(null);
      var keys = Object.keys(action.input);
      for (var i = 0; i < keys.length; i++) {
        var k = keys[i];
        var schema = action.input[k];
        if (schema.kind === 'boolean') draft[k] = false;
        else draft[k] = '';
      }
      this._draftInputs[action.name] = draft;
    }
    if (!this._draftSources[action.name]) {
      this._draftSources[action.name] = Object.create(null);
    }
    return draft;
  };

  ScionTypedAppCard.prototype._onPickInteger = function (val, sourceKey, sourceLabel) {
    this._pickedInteger = {
      value: val,
      sourceKey: sourceKey,
      sourceLabel: sourceLabel,
    };
    this._validationError = '';

    // Never guess an action or submit on selection.
    // Only if the user has already opened an action form with exactly one
    // integer input field, populate that draft input with visible source
    // attribution (editable, unsubmitted).
    var activeAction = this._getActionByName(this._selectedActionName);
    if (activeAction) {
      var intFields = [];
      var keys = Object.keys(activeAction.input);
      for (var i = 0; i < keys.length; i++) {
        if (activeAction.input[keys[i]].kind === 'integer') {
          intFields.push(keys[i]);
        }
      }
      if (intFields.length === 1) {
        var draft = this._ensureDraft(activeAction);
        draft[intFields[0]] = String(val);
        this._draftSources[activeAction.name][intFields[0]] = sourceKey;
      }
    }
    this._render();
  };

  ScionTypedAppCard.prototype._parseDraftForAction = function (action) {
    var draft = this._ensureDraft(action);
    var keys = Object.keys(action.input).sort();
    var parsed = {};
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      var schema = action.input[k];
      var raw = draft[k];
      if (schema.kind === 'string') {
        parsed[k] = typeof raw === 'string' ? raw : '';
      } else if (schema.kind === 'boolean') {
        parsed[k] = raw === true;
      } else if (schema.kind === 'integer') {
        var strVal = typeof raw === 'string' ? raw.trim() : String(raw == null ? '' : raw).trim();
        if (!INT_INPUT_RE.test(strVal)) {
          return { ok: false, error: k + ': Enter a valid whole integer.' };
        }
        var numVal = Number(strVal);
        if (!Number.isSafeInteger(numVal)) {
          return { ok: false, error: k + ': Integer is out of safe range.' };
        }
        parsed[k] = numVal;
      } else if (schema.kind === 'enum') {
        parsed[k] = typeof raw === 'string' ? raw : '';
      }
    }
    return validateTypedInput(parsed, action.input);
  };

  ScionTypedAppCard.prototype._render = function () {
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

    if (m.syncMessage) {
      var syncNote = this._el(
        doc,
        'div',
        m.syncState === 'error' || m.syncState === 'pending_sync' ? 'notice notice-warn' : 'notice',
        m.syncMessage
      );
      syncNote.setAttribute('data-kit-sync-status', m.syncState);
      container.appendChild(syncNote);
    }

    // 1. Shared State Snapshot Section
    var stateSec = this._el(doc, 'div', 'section');
    stateSec.setAttribute('data-kit-section', 'state');

    var stateHead = this._el(doc, 'div', 'section-head');
    var stateHeading =
      m.stateStatus === 'ready' && m.stateRevision > 0
        ? 'Shared state (rev ' + m.stateRevision + ')'
        : 'Shared state';
    stateHead.appendChild(this._el(doc, 'h3', 'section-title', stateHeading));

    if (m.canReload) {
      var reloadBtn = this._el(
        doc,
        'button',
        'btn',
        m.syncState === 'reloading' ? 'Reloading…' : 'Reload state'
      );
      reloadBtn.type = 'button';
      reloadBtn.disabled = m.syncState === 'reloading';
      reloadBtn.setAttribute('data-kit-action', 'reload-state');
      reloadBtn.addEventListener('click', function () {
        self._emit('scion-app-reload');
      });
      stateHead.appendChild(reloadBtn);
    }
    stateSec.appendChild(stateHead);

    if (m.stateStatus === 'ready' && m.stateSnapshot) {
      var grouped = groupFlatState(m.stateSnapshot);
      var hasIntAction = false;
      for (var aIdx = 0; aIdx < m.actions.length; aIdx++) {
        var inKeys = Object.keys(m.actions[aIdx].input);
        for (var kIdx = 0; kIdx < inKeys.length; kIdx++) {
          if (m.actions[aIdx].input[inKeys[kIdx]].kind === 'integer') {
            hasIntAction = true;
            break;
          }
        }
        if (hasIntAction) break;
      }

      if (grouped.scalars.length > 0) {
        var scalarDl = this._el(doc, 'dl', 'scalar-dl');
        scalarDl.setAttribute('data-kit-state-scalars', 'true');
        for (var scIdx = 0; scIdx < grouped.scalars.length; scIdx++) {
          var item = grouped.scalars[scIdx];
          scalarDl.appendChild(this._el(doc, 'dt', '', item.key));
          scalarDl.appendChild(this._el(doc, 'dd', '', formatScalar(item.value)));
        }
        stateSec.appendChild(scalarDl);
      }

      for (var gIdx = 0; gIdx < grouped.groups.length; gIdx++) {
        var grp = grouped.groups[gIdx];
        var wrap = this._el(doc, 'div', 'state-table-wrap');
        wrap.setAttribute('data-kit-state-group', grp.prefix);

        var tbl = this._el(doc, 'table', 'state-table');
        var thead = this._el(doc, 'thead', '');
        var htr = this._el(doc, 'tr', '');
        htr.appendChild(this._el(doc, 'th', '', grp.prefix));
        for (var cIdx = 0; cIdx < grp.fields.length; cIdx++) {
          htr.appendChild(this._el(doc, 'th', '', grp.fields[cIdx]));
        }
        thead.appendChild(htr);
        tbl.appendChild(thead);

        var tbody = this._el(doc, 'tbody', '');
        for (var rowIdx = 0; rowIdx < grp.rows.length; rowIdx++) {
          var row = grp.rows[rowIdx];
          var tr = this._el(doc, 'tr', '');
          tr.setAttribute('data-state-row-index', String(row.indexNum));
          tr.appendChild(this._el(doc, 'td', 'muted', row.indexStr));

          for (var fIdx = 0; fIdx < grp.fields.length; fIdx++) {
            var fieldName = grp.fields[fIdx];
            var cell = row.cells[fieldName];
            var td = this._el(doc, 'td', '');
            if (!cell) {
              td.textContent = '—';
            } else if (hasIntAction && cell.valueType === 'number' && Number.isSafeInteger(cell.value)) {
              (function (c, prefix, idxStr) {
                var chip = self._el(doc, 'button', 'btn btn-chip', String(c.value));
                chip.type = 'button';
                chip.setAttribute('data-kit-pick-int', 'true');
                chip.setAttribute('data-pick-value', String(c.value));
                chip.setAttribute('data-pick-source', c.key);
                chip.setAttribute(
                  'aria-label',
                  'Select ' + c.field + ' ' + c.value + ' from ' + prefix + ' ' + idxStr
                );
                chip.addEventListener('click', function () {
                  self._onPickInteger(c.value, c.key, prefix + ' ' + idxStr + ' · ' + c.field);
                });
                td.appendChild(chip);
              })(cell, grp.prefix, row.indexStr);
            } else if (cell.valueType === 'boolean') {
              td.appendChild(
                this._el(
                  doc,
                  'span',
                  cell.value ? 'badge badge-bool-true' : 'badge badge-bool-false',
                  formatScalar(cell.value)
                )
              );
            } else {
              td.textContent = formatScalar(cell.value);
            }
            tr.appendChild(td);
          }
          tbody.appendChild(tr);
        }
        tbl.appendChild(tbody);
        wrap.appendChild(tbl);
        stateSec.appendChild(wrap);
      }

      if (this._pickedInteger) {
        var pickBar = this._el(doc, 'div', 'controls');
        pickBar.setAttribute('data-kit-picked-bar', 'true');
        pickBar.appendChild(
          this._el(
            doc,
            'span',
            'muted',
            'Selected integer: ' +
              this._pickedInteger.value +
              ' (from ' +
              this._pickedInteger.sourceKey +
              ')'
          )
        );
        var clearPickBtn = this._el(doc, 'button', 'btn btn-chip', 'Clear');
        clearPickBtn.type = 'button';
        clearPickBtn.setAttribute('data-kit-action', 'clear-pick');
        clearPickBtn.addEventListener('click', function () {
          self._pickedInteger = null;
          self._render();
        });
        pickBar.appendChild(clearPickBtn);
        stateSec.appendChild(pickBar);
      }
    } else if (m.stateStatus === 'empty_declared') {
      var emptyDeclared = this._el(
        doc,
        'div',
        'muted',
        'Shared state has not been saved yet (no snapshot recorded).'
      );
      emptyDeclared.setAttribute('data-kit-state-status', 'empty_declared');
      stateSec.appendChild(emptyDeclared);
    } else {
      var unknownState = this._el(
        doc,
        'div',
        'muted',
        'Shared state is currently unknown or unavailable.'
      );
      unknownState.setAttribute('data-kit-state-status', 'unknown');
      stateSec.appendChild(unknownState);
    }
    container.appendChild(stateSec);

    // 2. Typed Actions Section
    var actSec = this._el(doc, 'div', 'section');
    actSec.setAttribute('data-kit-section', 'actions');
    actSec.appendChild(this._el(doc, 'h3', 'section-title', 'Actions'));

    var selectorRow = this._el(doc, 'div', 'controls');
    selectorRow.setAttribute('data-kit-action-selector', 'true');
    for (var sIdx = 0; sIdx < m.actions.length; sIdx++) {
      (function (act) {
        var isSelected = self._selectedActionName === act.name;
        var tabBtn = self._el(
          doc,
          'button',
          isSelected ? 'btn btn-active' : 'btn',
          act.label
        );
        tabBtn.type = 'button';
        tabBtn.setAttribute('aria-pressed', isSelected ? 'true' : 'false');
        tabBtn.setAttribute('data-kit-select-action', act.name);
        tabBtn.disabled = m.reviewOpen || m.phase === 'submitting';
        tabBtn.addEventListener('click', function () {
          self._selectedActionName = act.name;
          self._validationError = '';
          self._render();
        });
        selectorRow.appendChild(tabBtn);
      })(m.actions[sIdx]);
    }
    actSec.appendChild(selectorRow);

    var selectedAction = this._getActionByName(this._selectedActionName);
    if (selectedAction && !m.reviewOpen) {
      var formBox = this._el(doc, 'div', 'form-box');
      formBox.setAttribute('data-kit-action-form', selectedAction.name);

      var draft = this._ensureDraft(selectedAction);
      var sources = this._draftSources[selectedAction.name];
      var inputKeys = Object.keys(selectedAction.input).sort();

      if (inputKeys.length === 0) {
        formBox.appendChild(this._el(doc, 'div', 'muted', 'No input parameters required.'));
      } else {
        for (var inIdx = 0; inIdx < inputKeys.length; inIdx++) {
          (function (fieldKey, schema) {
            var fieldRow = self._el(doc, 'div', 'field-row');
            var inputId = 'scion-field-' + selectedAction.name + '-' + fieldKey;

            var hintParts = [schema.kind];
            if (schema.kind === 'string' && schema.maxLength) {
              hintParts.push('max ' + schema.maxLength + ' chars');
            }
            if (schema.kind === 'integer') {
              if (schema.minimum !== undefined) hintParts.push('min ' + schema.minimum);
              if (schema.maximum !== undefined) hintParts.push('max ' + schema.maximum);
            }

            if (schema.kind === 'boolean') {
              var cbLabel = self._el(doc, 'label', 'checkbox-label');
              var cb = doc.createElement('input');
              cb.type = 'checkbox';
              cb.id = inputId;
              cb.checked = draft[fieldKey] === true;
              cb.setAttribute('data-kit-field-input', fieldKey);
              cb.addEventListener('change', function () {
                draft[fieldKey] = Boolean(cb.checked);
                self._validationError = '';
              });
              cbLabel.appendChild(cb);
              cbLabel.appendChild(doc.createTextNode(fieldKey + ' (boolean)'));
              fieldRow.appendChild(cbLabel);
            } else {
              var lbl = self._el(
                doc,
                'label',
                'field-label',
                fieldKey + ' (' + hintParts.join(', ') + ')'
              );
              lbl.setAttribute('for', inputId);
              fieldRow.appendChild(lbl);

              if (schema.kind === 'enum') {
                var sel = self._el(doc, 'select', 'field-input');
                sel.id = inputId;
                sel.setAttribute('data-kit-field-input', fieldKey);
                var blankOpt = self._el(doc, 'option', '', 'Select…');
                blankOpt.value = '';
                sel.appendChild(blankOpt);
                for (var eIdx = 0; eIdx < schema.enum.length; eIdx++) {
                  var optVal = schema.enum[eIdx];
                  var opt = self._el(doc, 'option', '', optVal);
                  opt.value = optVal;
                  if (draft[fieldKey] === optVal) opt.selected = true;
                  sel.appendChild(opt);
                }
                sel.value = typeof draft[fieldKey] === 'string' ? draft[fieldKey] : '';
                sel.addEventListener('change', function () {
                  draft[fieldKey] = sel.value;
                  self._validationError = '';
                });
                fieldRow.appendChild(sel);
              } else {
                var inp = self._el(doc, 'input', 'field-input');
                inp.id = inputId;
                inp.type = schema.kind === 'integer' ? 'number' : 'text';
                if (schema.kind === 'integer') {
                  inp.setAttribute('step', '1');
                  if (schema.minimum !== undefined) inp.setAttribute('min', String(schema.minimum));
                  if (schema.maximum !== undefined) inp.setAttribute('max', String(schema.maximum));
                } else if (schema.maxLength) {
                  inp.setAttribute('maxlength', String(schema.maxLength));
                }
                inp.value = typeof draft[fieldKey] === 'string' ? draft[fieldKey] : '';
                inp.setAttribute('data-kit-field-input', fieldKey);
                inp.addEventListener('input', function () {
                  draft[fieldKey] = inp.value;
                  delete sources[fieldKey];
                  self._validationError = '';
                });
                fieldRow.appendChild(inp);

                if (schema.kind === 'integer' && self._pickedInteger) {
                  var applyBtn = self._el(
                    doc,
                    'button',
                    'btn btn-chip',
                    'Use ' +
                      self._pickedInteger.value +
                      ' (from ' +
                      self._pickedInteger.sourceKey +
                      ')'
                  );
                  applyBtn.type = 'button';
                  applyBtn.setAttribute('data-kit-apply-pick', fieldKey);
                  applyBtn.addEventListener('click', function () {
                    if (!self._pickedInteger) return;
                    draft[fieldKey] = String(self._pickedInteger.value);
                    sources[fieldKey] = self._pickedInteger.sourceKey;
                    self._validationError = '';
                    self._render();
                  });
                  fieldRow.appendChild(applyBtn);
                }

                if (sources[fieldKey]) {
                  var srcEl = self._el(doc, 'div', 'muted', 'Source: ' + sources[fieldKey]);
                  srcEl.setAttribute('data-kit-field-source', fieldKey);
                  fieldRow.appendChild(srcEl);
                }
              }
            }

            formBox.appendChild(fieldRow);
          })(inputKeys[inIdx], selectedAction.input[inputKeys[inIdx]]);
        }
      }

      if (this._validationError) {
        var valErr = this._el(doc, 'div', 'notice notice-warn', this._validationError);
        valErr.setAttribute('role', 'alert');
        valErr.setAttribute('data-kit-validation-error', 'true');
        formBox.appendChild(valErr);
      }

      var actionControls = this._el(doc, 'div', 'controls');
      var actionConfirmation = resolveActionConfirmation(selectedAction.confirmation);
      var isSkipActive =
        actionConfirmation === 'default' && Boolean(m.skipConfirmationByAction[selectedAction.name]);
      var isDirectRun = actionConfirmation === 'none' || isSkipActive;
      var runBtn = this._el(
        doc,
        'button',
        'btn btn-primary',
        m.phase === 'submitting'
          ? 'Submitting…'
          : isDirectRun
            ? 'Run ' + selectedAction.label
            : 'Review ' + selectedAction.label
      );
      runBtn.type = 'button';
      runBtn.disabled = !m.canRun || m.phase === 'submitting';
      runBtn.setAttribute('data-kit-action', 'run');
      runBtn.addEventListener('click', function () {
        var parsed = self._parseDraftForAction(selectedAction);
        if (!parsed.ok) {
          self._validationError = parsed.error;
          self._render();
          return;
        }
        self._validationError = '';
        self._emit('scion-app-run', {
          action: selectedAction.name,
          input: parsed.value,
        });
      });
      actionControls.appendChild(runBtn);

      if (isSkipActive) {
        var skipBadge = this._el(doc, 'span', 'badge', 'Confirmation off');
        skipBadge.setAttribute('data-kit-skip-indicator', selectedAction.name);
        actionControls.appendChild(skipBadge);

        var restoreBtn = this._el(doc, 'button', 'btn', 'Restore confirmation');
        restoreBtn.type = 'button';
        restoreBtn.setAttribute('data-kit-action', 'restore-review');
        restoreBtn.addEventListener('click', function () {
          self._emit('scion-app-restore-review', { action: selectedAction.name });
        });
        actionControls.appendChild(restoreBtn);
      }

      formBox.appendChild(actionControls);
      actSec.appendChild(formBox);
    } else if (!m.reviewOpen && m.actions.length > 1) {
      actSec.appendChild(
        this._el(doc, 'div', 'muted', 'Select an action above to enter parameters and review.')
      );
    }

    if (m.reviewOpen && m.pendingReview) {
      var pr = m.pendingReview;
      var review = this._el(doc, 'div', 'review-box');
      review.setAttribute('role', 'region');
      review.setAttribute('aria-label', 'Review action before running');
      review.setAttribute('data-kit-review', 'true');

      var dl = this._el(doc, 'dl', 'scalar-dl');
      dl.appendChild(this._el(doc, 'dt', '', 'Source'));
      dl.appendChild(this._el(doc, 'dd', '', m.title));
      dl.appendChild(this._el(doc, 'dt', '', 'Version'));
      dl.appendChild(this._el(doc, 'dd', '', m.version > 0 ? 'v' + m.version : 'unknown'));
      dl.appendChild(this._el(doc, 'dt', '', 'Owner'));
      dl.appendChild(this._el(doc, 'dd', '', m.owner || 'owning agent'));
      dl.appendChild(this._el(doc, 'dt', '', 'Action'));
      dl.appendChild(this._el(doc, 'dd', '', pr.actionLabel));
      if (pr.inputFields.length === 0) {
        dl.appendChild(this._el(doc, 'dt', '', 'Input'));
        dl.appendChild(this._el(doc, 'dd', '', '{}'));
      } else {
        for (var rIdx = 0; rIdx < pr.inputFields.length; rIdx++) {
          dl.appendChild(this._el(doc, 'dt', '', 'Input · ' + pr.inputFields[rIdx].key));
          dl.appendChild(this._el(doc, 'dd', '', pr.inputFields[rIdx].value));
        }
      }
      review.appendChild(dl);

      var prAction = this._getActionByName(pr.actionName);
      var prConfirmation = prAction
        ? resolveActionConfirmation(prAction.confirmation)
        : 'always';
      var allowSkip = prConfirmation === 'default';

      if (allowSkip) {
        var skipLbl = this._el(doc, 'label', 'checkbox-label');
        var skipCb = doc.createElement('input');
        skipCb.type = 'checkbox';
        skipCb.checked = this._reviewDraftSkip;
        skipCb.setAttribute('data-kit-skip-checkbox', 'true');
        skipCb.addEventListener('change', function () {
          self._reviewDraftSkip = Boolean(skipCb.checked);
        });
        skipLbl.appendChild(skipCb);
        skipLbl.appendChild(
          doc.createTextNode('Skip confirmation for this action while this card is open')
        );
        review.appendChild(skipLbl);
      }

      var reviewBtns = this._el(doc, 'div', 'controls');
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
        var emitSkip = allowSkip && Boolean(self._reviewDraftSkip);
        self._reviewDraftSkip = false;
        self._emit('scion-app-confirm', {
          skipConfirmation: emitSkip,
        });
      });
      reviewBtns.appendChild(confirmBtn);

      var cancelBtn = this._el(doc, 'button', 'btn', 'Cancel');
      cancelBtn.type = 'button';
      cancelBtn.disabled = m.phase === 'submitting';
      cancelBtn.setAttribute('data-kit-action', 'cancel');
      cancelBtn.addEventListener('click', function () {
        self._reviewDraftSkip = false;
        self._emit('scion-app-cancel');
      });
      reviewBtns.appendChild(cancelBtn);

      review.appendChild(reviewBtns);
      actSec.appendChild(review);
    }

    container.appendChild(actSec);

    // 3. Recent Activity / Explicit Recovery Section
    if (m.canRecover) {
      var recentSec = this._el(doc, 'div', 'section');
      recentSec.setAttribute('data-kit-section', 'recent');

      var recentHead = this._el(doc, 'div', 'section-head');
      recentHead.appendChild(this._el(doc, 'h3', 'section-title', 'Recent activity'));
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
        self._emit('scion-app-refresh');
      });
      recentHead.appendChild(refreshBtn);
      recentSec.appendChild(recentHead);

      if (m.recentChecksNotice) {
        recentSec.appendChild(this._el(doc, 'div', 'muted', m.recentChecksNotice));
      }

      if (m.recentChecksError) {
        var rErr = this._el(doc, 'div', 'notice notice-warn', m.recentChecksError);
        rErr.setAttribute('role', 'alert');
        recentSec.appendChild(rErr);
      } else if (m.recentChecksLoaded && m.recentChecks.length === 0) {
        var emptyEl = this._el(doc, 'div', 'muted', m.recentChecksEmptyMessage);
        emptyEl.setAttribute('data-kit-recent-empty', 'true');
        recentSec.appendChild(emptyEl);
      } else if (m.recentChecks.length > 0) {
        var list = this._el(doc, 'ul', 'row-list');
        list.setAttribute('data-kit-recent-list', 'true');
        for (var lIdx = 0; lIdx < m.recentChecks.length; lIdx++) {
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
              self._emit('scion-app-inspect', { key: row.key });
            });
            li.appendChild(inspectBtn);
            list.appendChild(li);
          })(m.recentChecks[lIdx]);
        }
        recentSec.appendChild(list);
      }

      if (m.selectedResult) {
        var sr = m.selectedResult;
        var detail = this._el(doc, 'div', 'detail-box');
        detail.setAttribute('data-kit-detail', 'true');
        detail.setAttribute('data-detail-state', sr.state);

        var dHead = this._el(doc, 'div', 'section-head');
        dHead.appendChild(this._el(doc, 'span', 'section-title', sr.label || 'Result'));
        dHead.appendChild(this._el(doc, 'span', 'badge', sr.state));
        detail.appendChild(dHead);

        if (sr.statusText) {
          detail.appendChild(this._el(doc, 'div', 'muted', sr.statusText));
        }
        if (sr.state === 'completed' && sr.fields.length > 0) {
          var fl = this._el(doc, 'dl', 'field-list');
          fl.setAttribute('data-kit-result-fields', 'true');
          for (var rfIdx = 0; rfIdx < sr.fields.length; rfIdx++) {
            fl.appendChild(this._el(doc, 'dt', 'field-key', sr.fields[rfIdx].key));
            fl.appendChild(this._el(doc, 'dd', 'field-val', sr.fields[rfIdx].value));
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
            self._emit('scion-app-inspect', { key: m.selectedCheckKey });
          });
          detail.appendChild(againBtn);
        }
        recentSec.appendChild(detail);
      }

      container.appendChild(recentSec);
    }

    this._root.appendChild(container);
  };

  if (typeof customElements !== 'undefined' && typeof customElements.define === 'function') {
    if (!customElements.get(TAG_NAME)) {
      customElements.define(TAG_NAME, ScionTypedAppCard);
    }
  }

  root.__scionTypedAppCardKit = Object.freeze({
    version: KIT_VERSION,
    tagName: TAG_NAME,
    ElementClass: ScionTypedAppCard,
    validateTypedFieldSchema: validateTypedFieldSchema,
    resolveActionConfirmation: resolveActionConfirmation,
    normalizeTypedActions: normalizeTypedActions,
    validateTypedInput: validateTypedInput,
    validateTypedOutput: validateTypedOutput,
    isFlatScalarState: isFlatScalarState,
    groupFlatState: groupFlatState,
    normalizeModel: normalizeModel,
  });
})(typeof globalThis !== 'undefined' ? globalThis : window);
