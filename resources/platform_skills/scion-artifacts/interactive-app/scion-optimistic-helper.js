/* Scion Interactive App Optimistic-Update Helper (optional companion to scion-app-helper.js)
 * Strictly opt-in: apps that do not load this script behave identically to base scion.app.v1.
 * Classic script, zero network calls, zero storage access, works in both Scion Web and MCP srcdoc.
 */
(function () {
  "use strict";

  var DEFAULT_TIMEOUT_MS = 15000;
  var DEFAULT_COMPLETED_GRACE_MS = 4000;

  function cloneEntry(e) {
    if (!e) return null;
    return {
      key: e.key,
      action: e.action,
      input: e.input,
      preview: e.preview,
      status: e.status,
      correlationId: e.correlationId,
      baseRevision: e.baseRevision,
      completed: e.completed
    };
  }

  function normalizeMatchResult(res) {
    if (res === true || res === "matched") {
      return { status: "matched", message: "" };
    }
    if (res === "conflict" || res === "stale") {
      return { status: "conflict", message: "" };
    }
    if (res && typeof res === "object") {
      if (res.status === "matched" || res.status === "conflict") {
        return {
          status: res.status,
          message: typeof res.message === "string" ? res.message : ""
        };
      }
    }
    return { status: "pending", message: "" };
  }

  function createTracker(options) {
    var opts = options && typeof options === "object" ? options : {};
    var app = opts.app || window.scionApp;
    var defaultTimeoutMs =
      typeof opts.timeoutMs === "number" && opts.timeoutMs > 0
        ? opts.timeoutMs
        : DEFAULT_TIMEOUT_MS;
    var completedGraceMs =
      typeof opts.completedStateGraceMs === "number" && opts.completedStateGraceMs > 0
        ? opts.completedStateGraceMs
        : DEFAULT_COMPLETED_GRACE_MS;
    var onChange = typeof opts.onChange === "function" ? opts.onChange : null;
    var onEvent = typeof opts.onEvent === "function" ? opts.onEvent : null;
    var customRecheck = typeof opts.recheckState === "function" ? opts.recheckState : null;

    var pendingByKey = Object.create(null);
    var latestState = app && typeof app.getState === "function" ? app.getState() : null;
    var latestRevision =
      app && typeof app.getStateRevision === "function" ? app.getStateRevision() : 0;
    var destroyed = false;
    var unsubs = [];

    function emitChange() {
      if (destroyed || !onChange) return;
      try {
        onChange(getAllPending());
      } catch (_err) {
        // isolate listener errors
      }
    }

    function emitEvent(ev) {
      if (destroyed || !onEvent) return;
      try {
        onEvent(ev);
      } catch (_err) {
        // isolate listener errors
      }
    }

    function clearEntryTimer(entry) {
      if (entry && entry.timerId !== null) {
        clearTimeout(entry.timerId);
        entry.timerId = null;
      }
    }

    function removeEntry(key) {
      var entry = pendingByKey[key];
      if (!entry) return null;
      clearEntryTimer(entry);
      delete pendingByKey[key];
      return entry;
    }

    function armTimer(entry, ms, reason) {
      clearEntryTimer(entry);
      if (destroyed) return;
      entry.timerId = setTimeout(function () {
        entry.timerId = null;
        resolveUncertain(entry.key, reason || "timeout");
      }, ms);
    }

    function evaluateEntryAgainstState(entry, state, revision) {
      if (!entry || !state || typeof entry.matchesState !== "function") {
        return { status: "pending", message: "" };
      }
      try {
        return normalizeMatchResult(entry.matchesState(state, revision, cloneEntry(entry)));
      } catch (_err) {
        return { status: "pending", message: "" };
      }
    }

    function reconcileState(state, revision) {
      if (destroyed) return;
      latestState = state;
      if (typeof revision === "number") {
        latestRevision = revision;
      }
      var keys = Object.keys(pendingByKey);
      var changed = false;
      for (var i = 0; i < keys.length; i++) {
        var key = keys[i];
        var entry = pendingByKey[key];
        if (!entry) continue;
        var verdict = evaluateEntryAgainstState(entry, state, latestRevision);
        if (verdict.status === "matched") {
          removeEntry(key);
          changed = true;
          emitEvent({
            type: "confirmed",
            entry: cloneEntry(entry),
            state: state,
            revision: latestRevision
          });
        } else if (verdict.status === "conflict") {
          removeEntry(key);
          changed = true;
          emitEvent({
            type: "conflict",
            entry: cloneEntry(entry),
            state: state,
            revision: latestRevision,
            message: verdict.message
          });
        }
      }
      if (changed) {
        emitChange();
      }
    }

    function readRecheckedSnapshot() {
      if (customRecheck) {
        try {
          var res = customRecheck();
          if (res && typeof res === "object" && "state" in res) {
            return {
              state: res.state,
              revision: typeof res.revision === "number" ? res.revision : latestRevision
            };
          }
          if (res && typeof res === "object") {
            return { state: res, revision: latestRevision };
          }
        } catch (_err) {
          // fall through to cached state
        }
      }
      var st = app && typeof app.getState === "function" ? app.getState() : latestState;
      var rev =
        app && typeof app.getStateRevision === "function"
          ? app.getStateRevision()
          : latestRevision;
      return { state: st, revision: rev };
    }

    // Rechecks saved state on an uncertain outcome without ever replaying propose().
    function resolveUncertain(key, reason) {
      if (destroyed) return;
      var entry = pendingByKey[key];
      if (!entry) return;
      var snap = readRecheckedSnapshot();
      if (snap.state) {
        latestState = snap.state;
        latestRevision = snap.revision;
        var verdict = evaluateEntryAgainstState(entry, snap.state, snap.revision);
        if (verdict.status === "matched") {
          removeEntry(key);
          emitEvent({
            type: "confirmed",
            entry: cloneEntry(entry),
            state: snap.state,
            revision: snap.revision
          });
          emitChange();
          return;
        }
        if (verdict.status === "conflict") {
          removeEntry(key);
          emitEvent({
            type: "conflict",
            entry: cloneEntry(entry),
            state: snap.state,
            revision: snap.revision,
            message: verdict.message
          });
          emitChange();
          return;
        }
      }
      removeEntry(key);
      emitEvent({
        type: "uncertain",
        entry: cloneEntry(entry),
        reason: reason || "timeout",
        state: snap.state,
        revision: snap.revision
      });
      emitChange();
    }

    function handleSettlement(settlement) {
      if (destroyed || !settlement || !settlement.correlationId) return;
      var keys = Object.keys(pendingByKey);
      for (var i = 0; i < keys.length; i++) {
        var key = keys[i];
        var entry = pendingByKey[key];
        if (!entry || entry.correlationId !== settlement.correlationId) continue;

        if (settlement.status === "failed") {
          removeEntry(key);
          emitEvent({
            type: "failed",
            entry: cloneEntry(entry),
            reason: settlement.reason || "failed",
            late: true,
            state: latestState,
            revision: latestRevision
          });
          emitChange();
          return;
        }

        if (settlement.status === "completed") {
          entry.completed = true;
          // Check whether matching state already arrived; otherwise wait briefly
          // for the follow-up state push before declaring uncertain (without replay).
          var verdict = evaluateEntryAgainstState(entry, latestState, latestRevision);
          if (verdict.status === "matched") {
            removeEntry(key);
            emitEvent({
              type: "confirmed",
              entry: cloneEntry(entry),
              state: latestState,
              revision: latestRevision
            });
            emitChange();
          } else if (verdict.status === "conflict") {
            removeEntry(key);
            emitEvent({
              type: "conflict",
              entry: cloneEntry(entry),
              state: latestState,
              revision: latestRevision,
              message: verdict.message
            });
            emitChange();
          } else {
            armTimer(entry, completedGraceMs, "missing_state");
          }
          return;
        }
      }
    }

    function handleMountReset() {
      if (destroyed) return;
      var keys = Object.keys(pendingByKey);
      for (var i = 0; i < keys.length; i++) {
        resolveUncertain(keys[i], "remount");
      }
    }

    if (app && typeof app.onState === "function") {
      unsubs.push(
        app.onState(function (state, revision) {
          reconcileState(state, revision);
        })
      );
    }

    if (app && typeof app.onSettlement === "function") {
      unsubs.push(
        app.onSettlement(function (settlement) {
          handleSettlement(settlement);
        })
      );
    }

    if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
      window.addEventListener("scion:app-ready", handleMountReset);
      unsubs.push(function () {
        window.removeEventListener("scion:app-ready", handleMountReset);
      });
    }

    function submit(spec) {
      if (destroyed) {
        return Promise.resolve({ status: "failed", reason: "destroyed" });
      }
      if (!app || typeof app.isReady !== "function" || !app.isReady()) {
        return Promise.resolve({ status: "failed", reason: "not_ready" });
      }
      // Never paint a pending mark or propose while Review selection is armed.
      if (typeof app.isReviewArmed === "function" && app.isReviewArmed()) {
        return Promise.resolve({ status: "declined", reason: "review_active" });
      }
      if (!spec || typeof spec.key !== "string" || !spec.key || typeof spec.action !== "string") {
        return Promise.resolve({ status: "failed", reason: "invalid_spec" });
      }
      if (pendingByKey[spec.key]) {
        return Promise.resolve({ status: "declined", reason: "already_pending" });
      }

      var entryTimeoutMs =
        typeof spec.timeoutMs === "number" && spec.timeoutMs > 0
          ? spec.timeoutMs
          : defaultTimeoutMs;

      var entry = {
        key: spec.key,
        action: spec.action,
        input: spec.input || {},
        preview: spec.preview,
        status: "proposing",
        correlationId: "",
        baseRevision: latestRevision,
        completed: false,
        matchesState: spec.matchesState,
        timerId: null
      };

      pendingByKey[entry.key] = entry;
      emitChange();

      var promise;
      try {
        promise = app.propose(entry.action, entry.input);
      } catch (_err) {
        removeEntry(entry.key);
        emitEvent({
          type: "failed",
          entry: cloneEntry(entry),
          reason: "propose_threw",
          late: false,
          state: latestState,
          revision: latestRevision
        });
        emitChange();
        return Promise.resolve({ status: "failed", reason: "propose_threw" });
      }

      return Promise.resolve(promise).then(
        function (res) {
          if (destroyed) return res;
          // Entry may already have been reconciled by a fast state push or mount reset.
          var live = pendingByKey[entry.key];
          if (!live || live !== entry) {
            return res;
          }

          var status = res && typeof res.status === "string" ? res.status : "failed";
          var reason = res && typeof res.reason === "string" ? res.reason : undefined;
          if (res && typeof res.correlationId === "string") {
            entry.correlationId = res.correlationId;
          }

          if (status === "accepted") {
            // Do NOT clear pending on accepted — wait for matching saved state.
            entry.status = "accepted";
            var verdict = evaluateEntryAgainstState(entry, latestState, latestRevision);
            if (verdict.status === "matched") {
              removeEntry(entry.key);
              emitEvent({
                type: "confirmed",
                entry: cloneEntry(entry),
                state: latestState,
                revision: latestRevision
              });
              emitChange();
              return res;
            }
            if (verdict.status === "conflict") {
              removeEntry(entry.key);
              emitEvent({
                type: "conflict",
                entry: cloneEntry(entry),
                state: latestState,
                revision: latestRevision,
                message: verdict.message
              });
              emitChange();
              return res;
            }
            armTimer(entry, entryTimeoutMs, "timeout");
            emitEvent({ type: "accepted", entry: cloneEntry(entry) });
            emitChange();
            return res;
          }

          if (status === "completed") {
            entry.status = "completed";
            entry.completed = true;
            var cVerdict = evaluateEntryAgainstState(entry, latestState, latestRevision);
            if (cVerdict.status === "matched") {
              removeEntry(entry.key);
              emitEvent({
                type: "confirmed",
                entry: cloneEntry(entry),
                state: latestState,
                revision: latestRevision
              });
              emitChange();
            } else if (cVerdict.status === "conflict") {
              removeEntry(entry.key);
              emitEvent({
                type: "conflict",
                entry: cloneEntry(entry),
                state: latestState,
                revision: latestRevision,
                message: cVerdict.message
              });
              emitChange();
            } else {
              armTimer(entry, completedGraceMs, "missing_state");
              emitChange();
            }
            return res;
          }

          if (status === "declined") {
            removeEntry(entry.key);
            emitEvent({
              type: "declined",
              entry: cloneEntry(entry),
              reason: reason || "user_declined",
              state: latestState,
              revision: latestRevision
            });
            emitChange();
            return res;
          }

          // Immediate failure (or unknown status).
          removeEntry(entry.key);
          emitEvent({
            type: "failed",
            entry: cloneEntry(entry),
            reason: reason || "failed",
            late: false,
            state: latestState,
            revision: latestRevision
          });
          emitChange();
          return res;
        },
        function () {
          if (destroyed) return { status: "failed", reason: "destroyed" };
          var live = pendingByKey[entry.key];
          if (live && live === entry) {
            resolveUncertain(entry.key, "disconnect");
          }
          return { status: "failed", reason: "disconnect" };
        }
      );
    }

    function getPending(key) {
      return cloneEntry(pendingByKey[key] || null);
    }

    function getAllPending() {
      var keys = Object.keys(pendingByKey);
      var out = [];
      for (var i = 0; i < keys.length; i++) {
        out.push(cloneEntry(pendingByKey[keys[i]]));
      }
      return out;
    }

    function hasPending() {
      return Object.keys(pendingByKey).length > 0;
    }

    function recheck(reason) {
      if (destroyed) return;
      var keys = Object.keys(pendingByKey);
      for (var i = 0; i < keys.length; i++) {
        resolveUncertain(keys[i], reason || "recheck");
      }
    }

    function destroy() {
      if (destroyed) return;
      destroyed = true;
      var keys = Object.keys(pendingByKey);
      for (var i = 0; i < keys.length; i++) {
        clearEntryTimer(pendingByKey[keys[i]]);
        delete pendingByKey[keys[i]];
      }
      for (var j = 0; j < unsubs.length; j++) {
        try {
          unsubs[j]();
        } catch (_err) {
          // ignore
        }
      }
      unsubs = [];
    }

    return {
      submit: submit,
      getPending: getPending,
      getAllPending: getAllPending,
      hasPending: hasPending,
      reconcileState: reconcileState,
      recheck: recheck,
      handleUncertain: resolveUncertain,
      destroy: destroy
    };
  }

  window.scionOptimistic = {
    createTracker: createTracker
  };

  if (window.scionApp && typeof window.scionApp === "object") {
    window.scionApp.createOptimisticTracker = createTracker;
  }
})();
