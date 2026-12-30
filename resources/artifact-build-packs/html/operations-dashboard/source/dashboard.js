/* Reusable, domain-agnostic Operations Dashboard controller.
 * Reads author-supplied dataset & labels from window.DASHBOARD_CONFIG
 * (loaded via ./dashboard-data.js).
 * Strictly local data, SVG charts, keyboard-accessible sort/filter controls,
 * armed-Review gesture guards, and in-place <tr> reordering that preserves
 * semantic data-review-id attributes without re-indexing.
 * Zero external libraries, zero network calls, zero storage access.
 */
(function () {
  "use strict";

  var SVG_NS = "http://www.w3.org/2000/svg";

  function isReviewArmed() {
    return document.documentElement.getAttribute("data-scion-review-armed") === "true";
  }

  function svgEl(tag, attrs, text) {
    var el = document.createElementNS(SVG_NS, tag);
    if (attrs) {
      var keys = Object.keys(attrs);
      for (var i = 0; i < keys.length; i++) {
        el.setAttribute(keys[i], String(attrs[keys[i]]));
      }
    }
    if (text !== undefined) {
      el.textContent = String(text);
    }
    return el;
  }

  function init() {
    var cfg = window.DASHBOARD_CONFIG;
    var tbody = document.getElementById("entity-tbody");
    if (!cfg || !Array.isArray(cfg.items) || !tbody) return;

    var items = cfg.items;
    var entityPlural = cfg.entityPlural || "items";
    var entitySingular = cfg.entitySingular || "item";
    var allEntitiesLabel = cfg.allEntitiesLabel || "All " + entityPlural;
    var allStatusesLabel = cfg.allStatusesLabel || "All statuses";
    var primaryLabel = cfg.primaryLabel || "value";
    var targetLabel = cfg.targetLabel || "target";
    var latencyUnit = cfg.latencyUnit || "days";
    var mutedStatusKey = cfg.mutedStatusKey || "";
    var primaryChartMax = cfg.primaryChartMax || 160;
    var primaryChartTicks = cfg.primaryChartTicks || [0, 40, 80, 120, 160];
    var quarterlyLabels = cfg.quarterlyLabels || ["Q1", "Q2", "Q3", "Q4"];
    var statusLabels = cfg.statusLabels || {};

    var state = {
      entity: "all",
      status: "all",
      sortField: "name",
      sortDir: "asc"
    };

    var itemNameById = Object.create(null);
    for (var n = 0; n < items.length; n++) {
      itemNameById[items[n].id] = items[n].name;
    }

    // Capture static semantic <tr> nodes by entity key so sorting/filtering
    // moves or detaches the exact elements without ever re-indexing data-review-id.
    var rowByEntity = Object.create(null);
    var initialRows = tbody.querySelectorAll("tr[data-entity]");
    for (var i = 0; i < initialRows.length; i++) {
      var key = initialRows[i].getAttribute("data-entity");
      if (key) rowByEntity[key] = initialRows[i];
    }

    var emptyRow = document.createElement("tr");
    var emptyCell = document.createElement("td");
    emptyCell.colSpan = 6;
    emptyCell.className = "empty-state";
    emptyCell.textContent =
      "No " + entityPlural + " match the active filters. Use Reset Filters to restore all rows.";
    emptyRow.appendChild(emptyCell);

    var entityBtns = document.querySelectorAll("[data-filter-entity]");
    var statusBtns = document.querySelectorAll("[data-filter-status]");
    var sortBtns = document.querySelectorAll("[data-sort-field]");
    var resetBtn = document.getElementById("reset-filters-btn");
    var statusBanner = document.getElementById("filter-status-text");

    function getFilteredAndSorted() {
      var list = items.filter(function (item) {
        if (state.entity !== "all" && item.id !== state.entity) return false;
        if (state.status !== "all" && item.statusKey !== state.status) return false;
        return true;
      });

      list.sort(function (a, b) {
        var cmp = 0;
        switch (state.sortField) {
          case "primary":
            cmp = a.primary - b.primary;
            break;
          case "latency":
            cmp = a.latency - b.latency;
            break;
          case "rate":
            cmp = a.rate - b.rate;
            break;
          case "status":
            cmp = a.statusLabel.localeCompare(b.statusLabel);
            break;
          case "name":
          default:
            cmp = a.name.localeCompare(b.name);
            break;
        }
        if (cmp === 0) cmp = a.name.localeCompare(b.name);
        return state.sortDir === "desc" ? -cmp : cmp;
      });

      return list;
    }

    function renderKPIs(rows) {
      var primaryEl = document.getElementById("kpi-val-primary");
      var primaryDeltaEl = document.getElementById("kpi-delta-primary");
      var secondaryEl = document.getElementById("kpi-val-secondary");
      var latencyEl = document.getElementById("kpi-val-latency");
      var rateEl = document.getElementById("kpi-val-rate");
      var scopeNoteEl = document.getElementById("kpi-scope-note");

      if (rows.length === 0) {
        if (primaryEl) primaryEl.textContent = "0";
        if (primaryDeltaEl) primaryDeltaEl.textContent = "No matching " + entityPlural;
        if (secondaryEl) secondaryEl.textContent = "0";
        if (latencyEl) latencyEl.textContent = "—";
        if (rateEl) rateEl.textContent = "—";
        if (scopeNoteEl) scopeNoteEl.textContent = "0 of " + items.length + " " + entityPlural + " visible";
        return;
      }

      var totalPrimary = 0;
      var totalTarget = 0;
      var totalSecondary = 0;
      var sumLatency = 0;
      var sumRate = 0;

      for (var r = 0; r < rows.length; r++) {
        totalPrimary += rows[r].primary;
        totalTarget += rows[r].target;
        totalSecondary += rows[r].secondary;
        sumLatency += rows[r].latency;
        sumRate += rows[r].rate;
      }

      var avgLatency = (sumLatency / rows.length).toFixed(1);
      var avgRate = Math.round(sumRate / rows.length);
      var diff = totalPrimary - totalTarget;
      var diffSign = diff >= 0 ? "+" : "";

      if (primaryEl) primaryEl.textContent = String(totalPrimary);
      if (primaryDeltaEl) {
        primaryDeltaEl.textContent = diffSign + diff + " vs. " + totalTarget + " " + targetLabel;
      }
      if (secondaryEl) secondaryEl.textContent = String(totalSecondary);
      if (latencyEl) latencyEl.textContent = avgLatency + " " + latencyUnit;
      if (rateEl) rateEl.textContent = avgRate + "%";
      if (scopeNoteEl) {
        scopeNoteEl.textContent = rows.length + " of " + items.length + " " + entityPlural + " visible";
      }
    }

    function renderPrimaryChart(rows) {
      var host = document.getElementById("svg-primary-host");
      if (!host) return;
      host.textContent = "";

      if (rows.length === 0) {
        var empty = document.createElement("p");
        empty.className = "empty-state";
        empty.textContent = "No " + entityPlural + " match the current filters.";
        host.appendChild(empty);
        return;
      }

      var width = 480;
      var rowH = 44;
      var padTop = 14;
      var padBottom = 26;
      var leftLabel = 74;
      var rightPad = 56;
      var plotW = width - leftLabel - rightPad;
      var height = padTop + rows.length * rowH + padBottom;

      var svg = svgEl("svg", {
        viewBox: "0 0 " + width + " " + height,
        role: "img",
        "aria-label":
          "Horizontal bar chart of " + primaryLabel + " versus " + targetLabel + " for " +
          rows.length + " visible " + (rows.length === 1 ? entitySingular : entityPlural) + "."
      });

      for (var t = 0; t < primaryChartTicks.length; t++) {
        var tx = leftLabel + (primaryChartTicks[t] / primaryChartMax) * plotW;
        svg.appendChild(svgEl("line", {
          x1: tx,
          y1: padTop,
          x2: tx,
          y2: height - padBottom,
          stroke: "var(--scion-divider)",
          "stroke-width": "1"
        }));
        svg.appendChild(svgEl("text", {
          x: tx,
          y: height - 8,
          fill: "var(--scion-text-secondary)",
          "font-size": "11",
          "text-anchor": "middle"
        }, primaryChartTicks[t]));
      }

      for (var idx = 0; idx < rows.length; idx++) {
        var item = rows[idx];
        var y = padTop + idx * rowH + 8;
        var barH = 22;
        var barW = Math.max(2, (item.primary / primaryChartMax) * plotW);
        var targetX = leftLabel + (item.target / primaryChartMax) * plotW;

        svg.appendChild(svgEl("text", {
          x: leftLabel - 10,
          y: y + 15,
          fill: "var(--scion-text)",
          "font-size": "13",
          "font-weight": "600",
          "text-anchor": "end"
        }, item.name));

        svg.appendChild(svgEl("rect", {
          x: leftLabel,
          y: y,
          width: barW,
          height: barH,
          rx: 4,
          fill: "var(--scion-accent)",
          opacity: item.statusKey === mutedStatusKey ? "0.72" : "0.95"
        }));

        svg.appendChild(svgEl("line", {
          x1: targetX,
          y1: y - 4,
          x2: targetX,
          y2: y + barH + 4,
          stroke: "var(--scion-text-secondary)",
          "stroke-width": "2",
          "stroke-dasharray": "3,2"
        }));

        svg.appendChild(svgEl("text", {
          x: leftLabel + barW + 8,
          y: y + 15,
          fill: "var(--scion-text)",
          "font-size": "12",
          "font-weight": "600"
        }, item.primary));
      }

      host.appendChild(svg);
    }

    function renderQuarterlyChart(rows) {
      var host = document.getElementById("svg-quarterly-host");
      if (!host) return;
      host.textContent = "";

      if (rows.length === 0) {
        var empty = document.createElement("p");
        empty.className = "empty-state";
        empty.textContent = "No quarterly data for the current filters.";
        host.appendChild(empty);
        return;
      }

      var totals = [0, 0, 0, 0];
      for (var r = 0; r < rows.length; r++) {
        for (var q = 0; q < 4; q++) {
          totals[q] += rows[r].quarterly[q];
        }
      }

      var width = 480;
      var height = 200;
      var padLeft = 44;
      var padRight = 20;
      var padTop = 24;
      var padBottom = 30;
      var plotW = width - padLeft - padRight;
      var plotH = height - padTop - padBottom;
      var maxQ = Math.max(40, Math.ceil(Math.max.apply(null, totals) / 20) * 20);

      var svg = svgEl("svg", {
        viewBox: "0 0 " + width + " " + height,
        role: "img",
        "aria-label":
          "Quarterly " + primaryLabel + " columns across " + quarterlyLabels.join(" to ") + ": " +
          quarterlyLabels[0] + " " + totals[0] + ", " +
          quarterlyLabels[1] + " " + totals[1] + ", " +
          quarterlyLabels[2] + " " + totals[2] + ", " +
          quarterlyLabels[3] + " " + totals[3] + "."
      });

      var steps = [0, 0.5, 1];
      for (var s = 0; s < steps.length; s++) {
        var val = Math.round(maxQ * steps[s]);
        var gy = padTop + plotH - steps[s] * plotH;
        svg.appendChild(svgEl("line", {
          x1: padLeft,
          y1: gy,
          x2: width - padRight,
          y2: gy,
          stroke: "var(--scion-divider)",
          "stroke-width": "1"
        }));
        svg.appendChild(svgEl("text", {
          x: padLeft - 8,
          y: gy + 4,
          fill: "var(--scion-text-secondary)",
          "font-size": "11",
          "text-anchor": "end"
        }, val));
      }

      var slotW = plotW / 4;
      var barW = Math.min(54, slotW * 0.48);
      var linePoints = [];

      for (var idx = 0; idx < 4; idx++) {
        var cx = padLeft + slotW * idx + slotW / 2;
        var bh = (totals[idx] / maxQ) * plotH;
        var by = padTop + plotH - bh;

        svg.appendChild(svgEl("rect", {
          x: cx - barW / 2,
          y: by,
          width: barW,
          height: Math.max(2, bh),
          rx: 4,
          fill: "var(--scion-selection-fill)",
          stroke: "var(--scion-accent)",
          "stroke-width": "1.5"
        }));

        linePoints.push(cx + "," + by);

        svg.appendChild(svgEl("text", {
          x: cx,
          y: by - 6,
          fill: "var(--scion-text)",
          "font-size": "12",
          "font-weight": "700",
          "text-anchor": "middle"
        }, totals[idx]));

        svg.appendChild(svgEl("text", {
          x: cx,
          y: height - 10,
          fill: "var(--scion-text-secondary)",
          "font-size": "12",
          "font-weight": "600",
          "text-anchor": "middle"
        }, quarterlyLabels[idx]));
      }

      svg.appendChild(svgEl("polyline", {
        points: linePoints.join(" "),
        fill: "none",
        stroke: "var(--scion-accent)",
        "stroke-width": "2"
      }));

      for (var p = 0; p < 4; p++) {
        var coords = linePoints[p].split(",");
        svg.appendChild(svgEl("circle", {
          cx: coords[0],
          cy: coords[1],
          r: "3.5",
          fill: "var(--scion-accent)"
        }));
      }

      host.appendChild(svg);
    }

    function syncControlStates() {
      for (var e = 0; e < entityBtns.length; e++) {
        entityBtns[e].setAttribute(
          "aria-pressed",
          entityBtns[e].getAttribute("data-filter-entity") === state.entity ? "true" : "false"
        );
      }
      for (var s = 0; s < statusBtns.length; s++) {
        statusBtns[s].setAttribute(
          "aria-pressed",
          statusBtns[s].getAttribute("data-filter-status") === state.status ? "true" : "false"
        );
      }
      for (var k = 0; k < sortBtns.length; k++) {
        var btn = sortBtns[k];
        var field = btn.getAttribute("data-sort-field");
        var dir = btn.getAttribute("data-sort-dir");
        if (dir) {
          var active = field === state.sortField && dir === state.sortDir;
          btn.setAttribute("aria-pressed", active ? "true" : "false");
        }
      }
      var ths = document.querySelectorAll("th[data-col-sort]");
      for (var h = 0; h < ths.length; h++) {
        var th = ths[h];
        var col = th.getAttribute("data-col-sort");
        var ind = th.querySelector(".sort-indicator");
        if (col === state.sortField) {
          th.setAttribute("aria-sort", state.sortDir === "asc" ? "ascending" : "descending");
          if (ind) ind.textContent = state.sortDir === "asc" ? "▲" : "▼";
        } else {
          th.setAttribute("aria-sort", "none");
          if (ind) ind.textContent = "";
        }
      }
    }

    function render() {
      var visible = getFilteredAndSorted();

      while (tbody.firstChild) {
        tbody.removeChild(tbody.firstChild);
      }
      if (visible.length === 0) {
        tbody.appendChild(emptyRow);
      } else {
        for (var v = 0; v < visible.length; v++) {
          var tr = rowByEntity[visible[v].id];
          if (tr) tbody.appendChild(tr);
        }
      }

      renderKPIs(visible);
      renderPrimaryChart(visible);
      renderQuarterlyChart(visible);
      syncControlStates();

      if (statusBanner) {
        var entityText = state.entity === "all" ? allEntitiesLabel : (itemNameById[state.entity] || state.entity);
        var statusText = state.status === "all" ? allStatusesLabel : (statusLabels[state.status] || state.status);
        statusBanner.textContent =
          "Showing " + visible.length + " of " + items.length + " " + entityPlural +
          " · Filter: " + entityText + " / " + statusText +
          " · Sorted by " + state.sortField + " (" + state.sortDir + ")";
      }
    }

    for (var eb = 0; eb < entityBtns.length; eb++) {
      entityBtns[eb].addEventListener("click", function (e) {
        if (isReviewArmed()) return;
        state.entity = e.currentTarget.getAttribute("data-filter-entity") || "all";
        render();
      });
    }

    for (var sb = 0; sb < statusBtns.length; sb++) {
      statusBtns[sb].addEventListener("click", function (e) {
        if (isReviewArmed()) return;
        state.status = e.currentTarget.getAttribute("data-filter-status") || "all";
        render();
      });
    }

    for (var kb = 0; kb < sortBtns.length; kb++) {
      sortBtns[kb].addEventListener("click", function (e) {
        if (isReviewArmed()) return;
        var field = e.currentTarget.getAttribute("data-sort-field") || "name";
        var explicitDir = e.currentTarget.getAttribute("data-sort-dir");
        if (explicitDir) {
          state.sortField = field;
          state.sortDir = explicitDir;
        } else if (state.sortField === field) {
          state.sortDir = state.sortDir === "asc" ? "desc" : "asc";
        } else {
          state.sortField = field;
          state.sortDir = field === "name" || field === "latency" ? "asc" : "desc";
        }
        render();
      });
    }

    if (resetBtn) {
      resetBtn.addEventListener("click", function () {
        if (isReviewArmed()) return;
        state.entity = "all";
        state.status = "all";
        state.sortField = "name";
        state.sortDir = "asc";
        render();
      });
    }

    render();
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
