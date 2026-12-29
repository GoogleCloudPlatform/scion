/* Reusable interactive-board grid controller (domain-agnostic).
 * Provides:
 * - Single-Tab-entry ARIA grid roving-tabindex keyboard navigation
 *   (ArrowLeft, ArrowRight, ArrowUp, ArrowDown, Home, End)
 * - Configurable cols/rows synchronized with CSS `--board-cols`
 * - Click-only activation gated on isInteractive() && !isReviewArmed()
 *   (so armed Review selection emits zero proposals or pending flashes)
 * - Domain-agnostic pending-mark hooks (setPending / clearPending / getPending)
 *
 * Contains zero game or seat-picker rules.
 */
(function (global) {
  "use strict";

  function parsePositiveInt(val, fallback) {
    var n = parseInt(val, 10);
    return isFinite(n) && n > 0 ? n : fallback;
  }

  function createBoardGrid(options) {
    var opts = options || {};
    var boardEl = opts.boardEl;
    if (!boardEl) {
      throw new Error("ScionBoardGrid: boardEl is required");
    }

    var cells = Array.prototype.slice.call(boardEl.querySelectorAll("[data-cell]"));
    var total = cells.length;
    var cols = parsePositiveInt(opts.cols || boardEl.getAttribute("data-cols"), 3);
    var rows = parsePositiveInt(
      opts.rows || boardEl.getAttribute("data-rows"),
      total > 0 ? Math.ceil(total / cols) : 1
    );
    var onActivate = opts.onActivate;
    var onPendingChange = opts.onPendingChange;
    var isInteractive = opts.isInteractive || function () { return true; };
    var isReviewArmed = opts.isReviewArmed || function () { return false; };
    var pendingClass = typeof opts.pendingClass === "string" && opts.pendingClass
      ? opts.pendingClass
      : "is-pending";

    // Keep CSS grid layout columns synchronized with keyboard navigation columns.
    boardEl.style.setProperty("--board-cols", String(cols));
    boardEl.setAttribute("data-cols", String(cols));
    boardEl.setAttribute("data-rows", String(rows));

    var activeIndex = 0;
    var pendingIndex = -1;

    function syncTabIndex(focusIndex) {
      if (total === 0) return;
      var clamped = Math.max(0, Math.min(total - 1, focusIndex));
      activeIndex = clamped;
      for (var i = 0; i < total; i++) {
        cells[i].setAttribute("tabindex", i === activeIndex ? "0" : "-1");
      }
    }

    function moveFocus(nextIndex) {
      if (total === 0) return;
      var clamped = Math.max(0, Math.min(total - 1, nextIndex));
      syncTabIndex(clamped);
      cells[clamped].focus();
    }

    function moveDown(idx) {
      var next = idx + cols;
      if (next < total) return next;
      return idx % cols;
    }

    function moveUp(idx) {
      var prev = idx - cols;
      if (prev >= 0) return prev;
      var col = idx % cols;
      var last = col + (rows - 1) * cols;
      while (last >= total && last >= cols) {
        last -= cols;
      }
      return last;
    }

    function setPending(index) {
      var next = typeof index === "number" && index >= 0 && index < total ? index : -1;
      if (next === pendingIndex) {
        return pendingIndex;
      }
      var prev = pendingIndex;
      if (prev >= 0 && prev < total) {
        cells[prev].classList.remove(pendingClass);
        cells[prev].removeAttribute("data-pending");
      }
      pendingIndex = next;
      if (pendingIndex >= 0 && pendingIndex < total) {
        cells[pendingIndex].classList.add(pendingClass);
        cells[pendingIndex].setAttribute("data-pending", "true");
      }
      if (typeof onPendingChange === "function") {
        onPendingChange(pendingIndex, prev);
      }
      return pendingIndex;
    }

    function onKeyDown(e) {
      var target = e.target && e.target.closest ? e.target.closest("[data-cell]") : null;
      if (!target) return;
      var idx = cells.indexOf(target);
      if (idx === -1) return;

      var handled = true;
      switch (e.key) {
        case "ArrowRight":
          moveFocus((idx + 1) % total);
          break;
        case "ArrowLeft":
          moveFocus((idx - 1 + total) % total);
          break;
        case "ArrowDown":
          moveFocus(moveDown(idx));
          break;
        case "ArrowUp":
          moveFocus(moveUp(idx));
          break;
        case "Home":
          moveFocus(0);
          break;
        case "End":
          moveFocus(total - 1);
          break;
        default:
          handled = false;
          break;
      }
      if (handled) {
        e.preventDefault();
      }
    }

    for (var i = 0; i < total; i++) {
      (function (cellIdx) {
        var btn = cells[cellIdx];
        btn.addEventListener("focus", function () {
          syncTabIndex(cellIdx);
        });
        // Click-only activation: never trigger actions or pending marks on pointerdown
        // so armed Review element selection does not emit a proposal or flash.
        btn.addEventListener("click", function () {
          if (!isInteractive() || isReviewArmed()) {
            return;
          }
          if (typeof onActivate === "function") {
            onActivate(cellIdx, btn);
          }
        });
      })(i);
    }

    boardEl.addEventListener("keydown", onKeyDown);
    syncTabIndex(0);

    return {
      getCells: function () {
        return cells.slice();
      },
      getDimensions: function () {
        return { cols: cols, rows: rows, count: total };
      },
      getActiveIndex: function () {
        return activeIndex;
      },
      setActiveIndex: function (index) {
        syncTabIndex(index);
      },
      setPending: setPending,
      clearPending: function () {
        return setPending(-1);
      },
      getPending: function () {
        return pendingIndex;
      },
      setDisabled: function (disabled) {
        var flag = Boolean(disabled);
        for (var j = 0; j < total; j++) {
          cells[j].disabled = flag;
        }
      }
    };
  }

  global.ScionBoardGrid = {
    create: createBoardGrid
  };
})(window);
