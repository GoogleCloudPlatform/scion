/* Reusable Scion Interactive List Controller.
 * Configure domain labels, item nouns, optional category/decorator hooks, and
 * optional secondary controls via `window.TASK_LIST_CONFIG` loaded before this file.
 * Uses `scion-app-helper.js` + `scion-optimistic-helper.js` (with `onSettlement`
 * late-failure rollback after `accepted`).
 * Classic script, zero network calls, zero storage access.
 */
(function () {
  "use strict";

  var cfg = (window.TASK_LIST_CONFIG && typeof window.TASK_LIST_CONFIG === "object")
    ? window.TASK_LIST_CONFIG
    : {};
  var rawLabels = (cfg.labels && typeof cfg.labels === "object") ? cfg.labels : {};
  var controls = (cfg.controls && typeof cfg.controls === "object") ? cfg.controls : {};

  var MAX_SLOTS = typeof cfg.maxSlots === "number" && cfg.maxSlots > 0 ? cfg.maxSlots : 12;
  var PENDING_TIMEOUT_MS = typeof cfg.pendingTimeoutMs === "number" && cfg.pendingTimeoutMs > 0
    ? cfg.pendingTimeoutMs
    : 35000;

  var DEFAULT_LABELS = {
    progressSuffix: "done",
    capacityUnit: "slots",
    inputPlaceholder: "Add an item…",
    inputPlaceholderFull: "List full (" + MAX_SLOTS + " / " + MAX_SLOTS + " slots) — delete or clear items first",
    emptyNoItems: "No items yet. Add one above!",
    emptyNoOpen: "All items are completed.",
    emptyNoDone: "No completed items yet.",
    emptyNoFilterMatch: "No items match the selected filter.",
    toggleMarkDonePrefix: "Mark done: ",
    toggleMarkOpenPrefix: "Mark undone: ",
    deleteButton: "Delete",
    deleteAriaPrefix: "Delete item #",
    addingAria: "Adding item",
    pendingDeleteChip: "Deleting…",
    pendingToggleChip: "Saving…",
    pendingAddChip: "Adding…",
    waitingInitialState: "Connected. Waiting for initial state snapshot…",
    errEmptyTitle: "Enter a non-empty title first.",
    errListFull: "List is full (" + MAX_SLOTS + " / " + MAX_SLOTS + " slots).",
    descTogglePrefix: "toggle item #",
    descDeletePrefix: "delete item #",
    descAddPrefix: "add item ",
    descRefresh: "refresh list",
    descClearCompleted: "clear completed items"
  };

  function label(key) {
    return typeof rawLabels[key] === "string" ? rawLabels[key] : DEFAULT_LABELS[key];
  }

  var filterSelector = typeof controls.filterButtonsSelector === "string"
    ? controls.filterButtonsSelector
    : ".filter-pill";
  var filterAttr = typeof controls.filterAttr === "string"
    ? controls.filterAttr
    : "data-filter";
  var categorySelectId = typeof controls.categorySelectId === "string"
    ? controls.categorySelectId
    : "";
  var categoryButtonsSelector = typeof controls.categoryButtonsSelector === "string"
    ? controls.categoryButtonsSelector
    : "";
  var categoryAttr = typeof controls.categoryAttr === "string"
    ? controls.categoryAttr
    : "data-category";

  var progressPill = document.getElementById("progress-pill");
  var progressTrack = document.getElementById("progress-track");
  var progressFill = document.getElementById("progress-fill");
  var refreshBtn = document.getElementById("refresh-btn");
  var statusBar = document.getElementById("status-bar");
  var statusText = document.getElementById("status-text");
  var revText = document.getElementById("rev-text");
  var categorySelect = categorySelectId ? document.getElementById(categorySelectId) : null;
  var newTaskInput = document.getElementById("new-task-input");
  var addBtn = document.getElementById("add-btn");
  var taskListEl = document.getElementById("task-list");
  var clearCompletedBtn = document.getElementById("clear-completed-btn");
  var updatedText = document.getElementById("updated-text");
  var capacityText = document.getElementById("capacity-text");
  var countAllEl = document.getElementById("count-all");
  var countOpenEl = document.getElementById("count-open");
  var countDoneEl = document.getElementById("count-done");
  var filterButtons = document.querySelectorAll(filterSelector);
  var categoryButtons = categoryButtonsSelector
    ? document.querySelectorAll(categoryButtonsSelector)
    : [];

  var appReady = false;
  var stateLoaded = false;
  var latestState = null;
  var latestRevision = 0;
  var statePushSeq = 0;
  var currentItems = [];
  var currentDoneCount = 0;
  var currentFilter = "all";
  var currentCategory = typeof controls.defaultCategory === "string"
    ? controls.defaultCategory
    : "all";

  var pendingSeq = 0;
  var optimistic = null;

  function setStatus(message, tone) {
    if (statusText) statusText.textContent = message;
    if (statusBar) statusBar.setAttribute("data-tone", tone || "neutral");
  }

  function pad2(n) {
    return n < 10 ? "0" + n : String(n);
  }

  function normalizeItem(base) {
    var parsed = typeof cfg.parseItem === "function" ? cfg.parseItem(base) : null;
    if (!parsed || typeof parsed !== "object") {
      return {
        id: base.id,
        rawTitle: base.rawTitle,
        title: base.rawTitle,
        done: base.done
      };
    }
    var item = {
      id: base.id,
      rawTitle: base.rawTitle,
      title: typeof parsed.title === "string" ? parsed.title : base.rawTitle,
      done: base.done
    };
    var keys = Object.keys(parsed);
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      if (k !== "id" && k !== "rawTitle" && k !== "title" && k !== "done") {
        item[k] = parsed[k];
      }
    }
    return item;
  }

  function extractItems(state) {
    var items = [];
    if (!state || typeof state !== "object") return items;
    for (var i = 1; i <= MAX_SLOTS; i++) {
      var prefix = "slot_" + pad2(i) + "_";
      var id = state[prefix + "id"];
      var title = state[prefix + "title"];
      var done = Boolean(state[prefix + "done"]);
      if (typeof id === "number" && id > 0) {
        items.push(normalizeItem({
          id: id,
          rawTitle: typeof title === "string" ? title : "",
          done: done
        }));
      }
    }
    return items;
  }

  function findItemById(items, id) {
    for (var i = 0; i < items.length; i++) {
      if (items[i].id === id) return items[i];
    }
    return null;
  }

  function matchesCurrentFilters(item) {
    if (typeof cfg.matchFilter === "function") {
      return Boolean(cfg.matchFilter(item, {
        statusFilter: currentFilter,
        categoryFilter: currentCategory
      }));
    }
    if (currentFilter === "open" && item.done) return false;
    if (currentFilter === "done" && !item.done) return false;
    if (currentCategory !== "all" && item.categoryId !== currentCategory) return false;
    return true;
  }

  function canAct() {
    return Boolean(
      window.scionApp &&
      window.scionApp.isReady() &&
      !window.scionApp.isReviewArmed()
    );
  }

  function getPendingToggle(itemId) {
    if (!optimistic) return null;
    var entry = optimistic.getPending("toggle:" + itemId);
    return entry && entry.preview ? entry.preview : null;
  }

  function getPendingDelete(itemId) {
    if (!optimistic) return null;
    var entry = optimistic.getPending("delete:" + itemId);
    return entry && entry.preview ? entry.preview : null;
  }

  function getPendingAdds() {
    if (!optimistic) return [];
    var all = optimistic.getAllPending();
    var out = [];
    for (var i = 0; i < all.length; i++) {
      if (all[i].preview && all[i].preview.kind === "add" && all[i].preview.item) {
        out.push(all[i].preview.item);
      }
    }
    return out;
  }

  function isRefreshPending() {
    return Boolean(optimistic && optimistic.getPending("global:refresh"));
  }

  function isClearCompletedPending() {
    return Boolean(optimistic && optimistic.getPending("global:clear_completed"));
  }

  function restoreAddInputIfNeeded(preview) {
    if (
      preview &&
      preview.kind === "add" &&
      typeof preview.rawText === "string" &&
      newTaskInput &&
      !newTaskInput.value
    ) {
      newTaskInput.value = preview.rawText;
    }
  }

  function handleOptimisticEvent(ev) {
    if (!ev || !ev.entry) return;
    var preview = ev.entry.preview || {};
    var desc = typeof preview.description === "string" && preview.description
      ? preview.description
      : ev.entry.action;

    switch (ev.type) {
      case "accepted":
        setStatus("Confirmed: " + desc + " (saving…)", "pending");
        break;
      case "confirmed":
        setStatus("Synced (rev " + latestRevision + ").", "ok");
        break;
      case "declined":
        restoreAddInputIfNeeded(preview);
        var decReason = ev.reason ? " (" + ev.reason + ")" : "";
        setStatus("Cancelled: " + desc + decReason + ".", "neutral");
        break;
      case "failed":
        restoreAddInputIfNeeded(preview);
        var failReason = ev.reason ? " (" + ev.reason + ")" : "";
        if (ev.late) {
          setStatus(
            "Failed after acceptance: " + desc + failReason + " — restored saved state.",
            "error"
          );
        } else {
          setStatus("Failed: " + desc + failReason + ".", "error");
        }
        break;
      case "conflict":
        setStatus(
          ev.message || ("Conflict while " + desc + " — showing saved state."),
          "error"
        );
        break;
      case "uncertain":
        setStatus(
          "Still waiting for saved state (" + (ev.reason || "timeout") + ") — click Refresh to sync.",
          "neutral"
        );
        break;
      default:
        break;
    }
  }

  function updateControlStates() {
    var enabled = appReady;
    var pendingAdds = getPendingAdds();
    var atCap = currentItems.length + pendingAdds.length >= MAX_SLOTS;

    if (refreshBtn) {
      refreshBtn.disabled = !enabled;
      refreshBtn.classList.toggle("is-pending", isRefreshPending());
    }

    if (categorySelect) {
      categorySelect.disabled = !enabled || atCap;
    }

    if (newTaskInput) {
      newTaskInput.disabled = !enabled || atCap;
      newTaskInput.placeholder = atCap
        ? label("inputPlaceholderFull")
        : label("inputPlaceholder");
    }

    if (addBtn) {
      addBtn.disabled = !enabled || atCap;
      addBtn.classList.toggle("is-pending", pendingAdds.length > 0);
    }

    if (clearCompletedBtn) {
      clearCompletedBtn.disabled = !enabled || currentDoneCount === 0;
      clearCompletedBtn.classList.toggle("is-pending", isClearCompletedPending());
    }
  }

  function render() {
    if (!stateLoaded || !latestState) {
      updateControlStates();
      return;
    }

    var totalCount = typeof latestState.task_count === "number"
      ? latestState.task_count
      : currentItems.length;
    currentDoneCount = typeof latestState.done_count === "number"
      ? latestState.done_count
      : currentItems.filter(function (item) { return item.done; }).length;
    var openCount = Math.max(0, totalCount - currentDoneCount);
    var pct = totalCount > 0 ? Math.round((currentDoneCount / totalCount) * 100) : 0;

    // Header counts always reflect authoritative saved state until onState returns.
    if (progressPill) {
      progressPill.textContent = currentDoneCount + " / " + totalCount + " " + label("progressSuffix");
    }
    if (progressFill) progressFill.style.width = pct + "%";
    if (progressTrack) progressTrack.setAttribute("aria-valuenow", String(pct));
    if (revText) revText.textContent = "rev " + latestRevision;
    if (updatedText) updatedText.textContent = "Updated: " + (latestState.last_updated || "—");
    if (capacityText) {
      capacityText.textContent = totalCount + " / " + MAX_SLOTS + " " + label("capacityUnit");
    }

    if (typeof cfg.onRenderSummary === "function") {
      cfg.onRenderSummary({
        totalCount: totalCount,
        doneCount: currentDoneCount,
        openCount: openCount,
        pct: pct,
        latestState: latestState,
        latestRevision: latestRevision
      });
    }

    if (countAllEl) countAllEl.textContent = String(totalCount);
    if (countOpenEl) countOpenEl.textContent = String(openCount);
    if (countDoneEl) countDoneEl.textContent = String(currentDoneCount);

    for (var f = 0; f < filterButtons.length; f++) {
      var btn = filterButtons[f];
      var active = btn.getAttribute(filterAttr) === currentFilter;
      btn.classList.toggle("is-active", active);
      btn.setAttribute("aria-selected", active ? "true" : "false");
      btn.setAttribute("tabindex", active ? "0" : "-1");
    }

    for (var c = 0; c < categoryButtons.length; c++) {
      var cbtn = categoryButtons[c];
      var cActive = cbtn.getAttribute(categoryAttr) === currentCategory;
      cbtn.classList.toggle("is-active", cActive);
      cbtn.setAttribute("aria-pressed", cActive ? "true" : "false");
    }

    var pendingAdds = getPendingAdds();
    var visibleItems = currentItems.filter(matchesCurrentFilters);
    var visiblePendingAdds = pendingAdds.filter(function (pa) {
      return matchesCurrentFilters(pa);
    });

    taskListEl.innerHTML = "";

    if (visibleItems.length === 0 && visiblePendingAdds.length === 0) {
      var emptyLi = document.createElement("li");
      emptyLi.className = "empty-state";
      if (currentItems.length === 0) {
        emptyLi.textContent = label("emptyNoItems");
      } else if (currentCategory !== "all") {
        emptyLi.textContent = label("emptyNoFilterMatch");
      } else if (currentFilter === "open") {
        emptyLi.textContent = label("emptyNoOpen");
      } else {
        emptyLi.textContent = label("emptyNoDone");
      }
      taskListEl.appendChild(emptyLi);
      updateControlStates();
      return;
    }

    for (var i = 0; i < visibleItems.length; i++) {
      (function (item) {
        var togglePending = getPendingToggle(item.id);
        var deletePending = getPendingDelete(item.id);
        var visualDone = togglePending ? togglePending.targetDone : item.done;

        var li = document.createElement("li");
        li.className = "task-item" +
          (visualDone ? " is-done" : "") +
          (togglePending ? " is-pending" : "") +
          (deletePending ? " is-pending-delete" : "");

        var toggleBtn = document.createElement("button");
        toggleBtn.type = "button";
        toggleBtn.className = "task-toggle";
        toggleBtn.disabled = !appReady || Boolean(deletePending);
        toggleBtn.setAttribute(
          "aria-label",
          (visualDone ? label("toggleMarkOpenPrefix") : label("toggleMarkDonePrefix")) + item.title
        );
        toggleBtn.setAttribute("aria-pressed", visualDone ? "true" : "false");
        toggleBtn.textContent = visualDone ? "✓" : "";
        toggleBtn.addEventListener("click", function () {
          handleToggle(item);
        });

        var bodyDiv = document.createElement("div");
        bodyDiv.className = "task-body";

        var idSpan = document.createElement("span");
        idSpan.className = "task-id";
        idSpan.textContent = "#" + item.id;
        bodyDiv.appendChild(idSpan);

        if (typeof cfg.decorateItemBody === "function") {
          cfg.decorateItemBody(item, bodyDiv, { isPendingAdd: false });
        }

        var titleSpan = document.createElement("span");
        titleSpan.className = "task-title";
        titleSpan.textContent = item.title;
        bodyDiv.appendChild(titleSpan);

        var actionsDiv = document.createElement("div");
        actionsDiv.className = "task-actions";

        if (deletePending) {
          var delChip = document.createElement("span");
          delChip.className = "pending-chip";
          delChip.textContent = label("pendingDeleteChip");
          actionsDiv.appendChild(delChip);
        } else if (togglePending) {
          var saveChip = document.createElement("span");
          saveChip.className = "pending-chip";
          saveChip.textContent = label("pendingToggleChip");
          actionsDiv.appendChild(saveChip);
        }

        var delBtn = document.createElement("button");
        delBtn.type = "button";
        delBtn.className = "btn btn-delete";
        delBtn.disabled = !appReady || Boolean(deletePending);
        delBtn.setAttribute("aria-label", label("deleteAriaPrefix") + item.id);
        delBtn.textContent = label("deleteButton");
        delBtn.addEventListener("click", function () {
          handleDelete(item);
        });
        actionsDiv.appendChild(delBtn);

        li.appendChild(toggleBtn);
        li.appendChild(bodyDiv);
        li.appendChild(actionsDiv);
        taskListEl.appendChild(li);
      })(visibleItems[i]);
    }

    if (visiblePendingAdds.length > 0) {
      for (var p = 0; p < visiblePendingAdds.length; p++) {
        var pa = visiblePendingAdds[p];
        var ghostLi = document.createElement("li");
        ghostLi.className = "task-item is-pending is-pending-add";

        var ghostToggle = document.createElement("button");
        ghostToggle.type = "button";
        ghostToggle.className = "task-toggle";
        ghostToggle.disabled = true;
        ghostToggle.setAttribute("aria-label", label("addingAria"));

        var ghostBody = document.createElement("div");
        ghostBody.className = "task-body";

        var ghostId = document.createElement("span");
        ghostId.className = "task-id";
        ghostId.textContent = "new";
        ghostBody.appendChild(ghostId);

        if (typeof cfg.decorateItemBody === "function") {
          cfg.decorateItemBody(pa, ghostBody, { isPendingAdd: true });
        }

        var ghostTitle = document.createElement("span");
        ghostTitle.className = "task-title";
        ghostTitle.textContent = pa.title;
        ghostBody.appendChild(ghostTitle);

        var ghostChip = document.createElement("span");
        ghostChip.className = "pending-chip";
        ghostChip.textContent = label("pendingAddChip");

        ghostLi.appendChild(ghostToggle);
        ghostLi.appendChild(ghostBody);
        ghostLi.appendChild(ghostChip);
        taskListEl.appendChild(ghostLi);
      }
    }

    updateControlStates();
  }

  function submitTrackedAction(spec) {
    if (!canAct()) {
      setStatus("Action ignored (bridge not ready or Review mode armed).", "neutral");
      return;
    }
    var desc = (spec.preview && spec.preview.description) || spec.action;
    setStatus("Working: " + desc + "…", "pending");

    if (optimistic) {
      optimistic.submit(spec);
      return;
    }

    // Fallback if scion-optimistic-helper.js was not loaded.
    window.scionApp.propose(spec.action, spec.input).then(function (receipt) {
      if (!receipt || typeof receipt !== "object") {
        setStatus("No receipt received for " + desc + ".", "error");
        return;
      }
      if (receipt.status === "accepted") {
        setStatus("Confirmed: " + desc + " (saving…)", "pending");
      } else if (receipt.status === "completed") {
        setStatus("Completed: " + desc + ".", "ok");
      } else if (receipt.status === "declined") {
        restoreAddInputIfNeeded(spec.preview);
        var decReason = receipt.reason ? " (" + receipt.reason + ")" : "";
        setStatus("Cancelled: " + desc + decReason + ".", "neutral");
      } else {
        restoreAddInputIfNeeded(spec.preview);
        var failReason = receipt.reason ? " (" + receipt.reason + ")" : "";
        setStatus("Failed: " + desc + failReason + ".", "error");
      }
    });
  }

  function handleToggle(item) {
    if (!canAct()) return;
    var targetDone = !item.done;
    var desc = label("descTogglePrefix") + item.id;
    submitTrackedAction({
      key: "toggle:" + item.id,
      action: "toggle_task",
      input: { task_id: item.id },
      preview: {
        kind: "toggle",
        itemId: item.id,
        targetDone: targetDone,
        description: desc
      },
      matchesState: function (state) {
        var found = findItemById(extractItems(state), item.id);
        if (!found) {
          return {
            status: "conflict",
            message: "Item #" + item.id + " was removed — showing saved state."
          };
        }
        return found.done === targetDone ? "matched" : "pending";
      }
    });
  }

  function handleDelete(item) {
    if (!canAct()) return;
    var desc = label("descDeletePrefix") + item.id;
    submitTrackedAction({
      key: "delete:" + item.id,
      action: "delete_task",
      input: { task_id: item.id },
      preview: {
        kind: "delete",
        itemId: item.id,
        description: desc
      },
      matchesState: function (state) {
        return findItemById(extractItems(state), item.id) ? "pending" : "matched";
      }
    });
  }

  function submitNewTask() {
    if (!canAct()) return;
    var rawText = newTaskInput ? (newTaskInput.value || "").trim() : "";
    if (!rawText) {
      setStatus(label("errEmptyTitle"), "error");
      return;
    }
    var pendingAdds = getPendingAdds();
    if (currentItems.length + pendingAdds.length >= MAX_SLOTS) {
      setStatus(label("errListFull"), "error");
      return;
    }

    var selectedCat = categorySelect ? categorySelect.value : "";
    var wireTitle = typeof cfg.formatNewTitle === "function"
      ? cfg.formatNewTitle(rawText, { categoryId: selectedCat, maxLength: 120 })
      : rawText.slice(0, 120);
    if (typeof wireTitle !== "string") {
      wireTitle = rawText.slice(0, 120);
    } else if (wireTitle.length > 120) {
      wireTitle = wireTitle.slice(0, 120);
    }

    if (newTaskInput) newTaskInput.value = "";
    pendingSeq += 1;
    var reqId = pendingSeq;
    var startPushSeq = statePushSeq;
    var existingIds = {};
    for (var i = 0; i < currentItems.length; i++) {
      existingIds[currentItems[i].id] = true;
    }
    var pendingEntry = normalizeItem({
      id: reqId,
      rawTitle: wireTitle,
      done: false
    });
    var desc = label("descAddPrefix") + "\"" + pendingEntry.title + "\"";

    submitTrackedAction({
      key: "add:" + reqId,
      action: "add_task",
      input: { title: wireTitle },
      preview: {
        kind: "add",
        item: pendingEntry,
        rawText: rawText,
        description: desc
      },
      matchesState: function (state, revision, entry) {
        if (statePushSeq <= startPushSeq && revision <= entry.baseRevision) {
          return "pending";
        }
        var items = extractItems(state);
        for (var j = 0; j < items.length; j++) {
          if (items[j].rawTitle === wireTitle && !existingIds[items[j].id]) {
            return "matched";
          }
        }
        for (var k = 0; k < items.length; k++) {
          if (items[k].rawTitle === wireTitle) {
            return "matched";
          }
        }
        return "pending";
      }
    });
  }

  if (addBtn) {
    addBtn.addEventListener("click", submitNewTask);
  }

  if (newTaskInput) {
    newTaskInput.addEventListener("keydown", function (e) {
      if (e.key !== "Enter") return;
      if (e.isComposing || e.keyCode === 229 || e.repeat) return;
      e.preventDefault();
      submitNewTask();
    });
  }

  if (refreshBtn) {
    refreshBtn.addEventListener("click", function () {
      if (!canAct()) return;
      var startPushSeq = statePushSeq;
      submitTrackedAction({
        key: "global:refresh",
        action: "refresh_list",
        input: {},
        preview: {
          kind: "refresh",
          description: label("descRefresh")
        },
        matchesState: function (_state, revision, entry) {
          return statePushSeq > startPushSeq || revision > entry.baseRevision
            ? "matched"
            : "pending";
        }
      });
    });
  }

  if (clearCompletedBtn) {
    clearCompletedBtn.addEventListener("click", function () {
      if (!canAct()) return;
      var startPushSeq = statePushSeq;
      submitTrackedAction({
        key: "global:clear_completed",
        action: "clear_completed",
        input: {},
        preview: {
          kind: "clear_completed",
          description: label("descClearCompleted")
        },
        matchesState: function (state, revision, entry) {
          if (statePushSeq <= startPushSeq && revision <= entry.baseRevision) {
            return "pending";
          }
          var doneCount = typeof state.done_count === "number"
            ? state.done_count
            : extractItems(state).filter(function (it) { return it.done; }).length;
          return doneCount === 0 ? "matched" : "pending";
        }
      });
    });
  }

  function activateFilter(nextFilter) {
    if (nextFilter === "all" || nextFilter === "open" || nextFilter === "done") {
      currentFilter = nextFilter;
      render();
    }
  }

  for (var fb = 0; fb < filterButtons.length; fb++) {
    (function (index) {
      var button = filterButtons[index];
      button.addEventListener("click", function (ev) {
        if (window.scionApp && window.scionApp.isReviewArmed()) return;
        activateFilter(ev.currentTarget.getAttribute(filterAttr));
      });
      button.addEventListener("keydown", function (ev) {
        if (window.scionApp && window.scionApp.isReviewArmed()) return;
        if (!filterButtons.length) return;
        var targetIndex = -1;
        if (ev.key === "ArrowRight") {
          targetIndex = (index + 1) % filterButtons.length;
        } else if (ev.key === "ArrowLeft") {
          targetIndex = (index - 1 + filterButtons.length) % filterButtons.length;
        } else if (ev.key === "Home") {
          targetIndex = 0;
        } else if (ev.key === "End") {
          targetIndex = filterButtons.length - 1;
        }
        if (targetIndex >= 0) {
          ev.preventDefault();
          var targetBtn = filterButtons[targetIndex];
          activateFilter(targetBtn.getAttribute(filterAttr));
          targetBtn.focus();
        }
      });
    })(fb);
  }

  for (var cb = 0; cb < categoryButtons.length; cb++) {
    categoryButtons[cb].addEventListener("click", function (ev) {
      if (window.scionApp && window.scionApp.isReviewArmed()) return;
      var nextCat = ev.currentTarget.getAttribute(categoryAttr);
      if (nextCat) {
        currentCategory = nextCat;
        render();
      }
    });
  }

  if (window.scionApp) {
    window.scionApp.onReady(function () {
      appReady = true;
      updateControlStates();
      var st = window.scionApp.getState();
      if (st) {
        latestState = st;
        latestRevision = window.scionApp.getStateRevision ? window.scionApp.getStateRevision() : 0;
        stateLoaded = true;
        currentItems = extractItems(st);
        render();
        setStatus("Connected to Scion app bridge.", "ok");
      } else {
        setStatus(label("waitingInitialState"), "neutral");
      }
    });

    window.scionApp.onState(function (state, revision) {
      latestState = state;
      latestRevision = typeof revision === "number" ? revision : 0;
      stateLoaded = true;
      statePushSeq += 1;
      currentItems = extractItems(state);
      render();
      if (appReady) {
        setStatus("Synced (rev " + latestRevision + ").", "ok");
      }
    });

    if (window.scionOptimistic && typeof window.scionOptimistic.createTracker === "function") {
      optimistic = window.scionOptimistic.createTracker({
        app: window.scionApp,
        timeoutMs: PENDING_TIMEOUT_MS,
        onChange: function () {
          render();
        },
        onEvent: handleOptimisticEvent
      });
    }
  } else {
    setStatus("Standalone preview (outside Scion viewer — actions disabled).", "neutral");
  }
})();
