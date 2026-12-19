/* Scion HTML Review Helper (scion.review.v1)
 * Inert until a live parent host establishes a MessageChannel handshake.
 * Classic script, zero network calls, zero storage access.
 */
(function () {
  "use strict";

  var PROTOCOL = "scion.review.v1";
  var MAX_EXCERPT = 240;
  var MAX_PATH_DEPTH = 64;
  var MAX_QUOTE_SCALARS = 1024;
  var MAX_CONTEXT_SCALARS = 32;
  var MAX_BLOCK_TEXT_CHARS = 16384;
  var MAX_RECTS = 100;
  // Helper layout caps stay conservatively below the parent bridge's ceilings
  // (48 blocks / 12288 chars / 32 KiB structured-clone budget) so dense
  // viewports with nested paths and line rects remain well within the wire limit.
  var MAX_LAYOUT_TAGS = 64;
  var MAX_LAYOUT_BLOCKS = 30;
  var MAX_LAYOUT_TEXT_CHARS = 4096;
  var MAX_LAYOUT_AMBIGUOUS = 32;
  var LAYOUT_VIEWPORT_MARGIN = 64;
  var LAYOUT_THROTTLE_MS = 64;
  var CAPABILITIES = [
    "element-tag",
    "element-untagged",
    "text-range",
    "page",
    "theme-tokens",
    "visible-layout"
  ];

  var ALLOWED_THEME_TOKENS = {
    "--scion-surface": true,
    "--scion-surface-subtle": true,
    "--scion-text": true,
    "--scion-text-secondary": true,
    "--scion-divider": true,
    "--scion-accent": true,
    "--scion-selection-fill": true
  };

  var EXCLUDED_TAGS = {
    SCRIPT: true,
    STYLE: true,
    NOSCRIPT: true,
    TEMPLATE: true,
    INPUT: true,
    TEXTAREA: true,
    SELECT: true,
    OPTION: true
  };

  var BLOCK_TAGS = {
    ADDRESS: true, ARTICLE: true, ASIDE: true, BLOCKQUOTE: true, CAPTION: true,
    DD: true, DETAILS: true, DIALOG: true, DIV: true, DL: true, DT: true,
    FIELDSET: true, FIGCAPTION: true, FIGURE: true, FOOTER: true, FORM: true,
    H1: true, H2: true, H3: true, H4: true, H5: true, H6: true, HEADER: true,
    LI: true, MAIN: true, NAV: true, OL: true, P: true, PRE: true, SECTION: true,
    SUMMARY: true, TABLE: true, TBODY: true, TD: true, TFOOT: true, TH: true,
    THEAD: true, TR: true, UL: true
  };

  var activePort = null;
  var activeMountId = null;
  var activeGeneration = 0;
  var enabled = false;
  var armed = false;
  var locatedSpec = null;
  var lastGeometryAt = 0;
  var lastLayoutAt = 0;
  var layoutTimer = null;
  var selectionTimer = null;
  var mutationObserver = null;
  var hasActiveTextSelection = false;

  function currentFileName() {
    try {
      var p = window.location.pathname || "";
      var marker = "/api/v1/artifacts/view/";
      var idx = p.indexOf(marker);
      if (idx >= 0) {
        var rest = p.slice(idx + marker.length);
        var slash = rest.indexOf("/");
        if (slash >= 0) {
          return decodeURIComponent(rest.slice(slash + 1));
        }
      }
      var segs = p.split("/").filter(Boolean);
      return segs.length ? decodeURIComponent(segs[segs.length - 1]) : "index.html";
    } catch (_e) {
      return "index.html";
    }
  }

  function send(msg) {
    if (!activePort) return;
    msg.protocol = PROTOCOL;
    msg.mountId = activeMountId;
    msg.generation = activeGeneration;
    try {
      activePort.postMessage(msg);
    } catch (_e) {
      // Port closed by host.
    }
  }

  function countTaggedElements(tag) {
    if (!tag || typeof tag !== "string") return { count: 0, el: null };
    var nodes = document.querySelectorAll("[data-review-id]");
    var match = null;
    var count = 0;
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].getAttribute("data-review-id") === tag) {
        match = nodes[i];
        count++;
        if (count > 1) return { count: count, el: null };
      }
    }
    return { count: count, el: count === 1 ? match : null };
  }

  function findUniqueTaggedElement(tag) {
    return countTaggedElements(tag).el;
  }

  function nearestTaggedAncestor(el, skipSelf) {
    var cur = skipSelf ? (el ? el.parentElement : null) : el;
    while (cur && cur.nodeType === 1) {
      if (cur.hasAttribute && cur.hasAttribute("data-review-id")) {
        var tag = cur.getAttribute("data-review-id");
        if (tag && findUniqueTaggedElement(tag) === cur) {
          return { el: cur, tag: tag };
        }
      }
      cur = cur.parentElement;
    }
    return null;
  }

  function computeElementPath(el) {
    if (!el || el.nodeType !== 1 || el === document.documentElement || el === document.body) {
      return [];
    }
    var rev = [];
    var cur = el;
    while (cur && cur !== document.documentElement && rev.length <= MAX_PATH_DEPTH) {
      var parent = cur.parentElement;
      if (!parent) break;
      var idx = -1;
      var kids = parent.children;
      for (var i = 0; i < kids.length; i++) {
        if (kids[i] === cur) {
          idx = i;
          break;
        }
      }
      if (idx < 0) return [];
      rev.push(idx);
      cur = parent;
    }
    if (cur !== document.documentElement || rev.length > MAX_PATH_DEPTH) {
      return [];
    }
    rev.reverse();
    return rev;
  }

  function resolveElementPath(path) {
    if (!Array.isArray(path) || path.length === 0 || path.length > MAX_PATH_DEPTH) {
      return null;
    }
    var cur = document.documentElement;
    for (var i = 0; i < path.length; i++) {
      var idx = path[i];
      if (typeof idx !== "number" || idx < 0 || !cur || !cur.children || idx >= cur.children.length) {
        return null;
      }
      cur = cur.children[idx];
    }
    return cur;
  }

  function rectPayload(r) {
    if (!r || !isFinite(r.left) || !isFinite(r.top) || !isFinite(r.width) || !isFinite(r.height)) {
      return null;
    }
    if (r.width < 0 || r.height < 0) return null;
    return {
      x: Math.round(r.left * 100) / 100,
      y: Math.round(r.top * 100) / 100,
      width: Math.round(r.width * 100) / 100,
      height: Math.round(r.height * 100) / 100
    };
  }

  function elementRect(el) {
    if (!el || !el.getBoundingClientRect) return null;
    return rectPayload(el.getBoundingClientRect());
  }

  function rangeRects(range) {
    var raw = range.getClientRects ? range.getClientRects() : [];
    var out = [];
    for (var i = 0; i < raw.length && out.length < MAX_RECTS; i++) {
      var p = rectPayload(raw[i]);
      if (p && (p.width > 0 || p.height > 0)) {
        out.push(p);
      }
    }
    if (out.length === 0 && range.getBoundingClientRect) {
      var fallback = rectPayload(range.getBoundingClientRect());
      if (fallback) out.push(fallback);
    }
    return out;
  }

  function relativePoint(el, clientX, clientY) {
    if (!el || !el.getBoundingClientRect || !isFinite(clientX) || !isFinite(clientY)) return undefined;
    var r = el.getBoundingClientRect();
    if (!isFinite(r.width) || !isFinite(r.height) || r.width <= 0 || r.height <= 0) return undefined;
    var x = Math.max(0, Math.min(1, (clientX - r.left) / r.width));
    var y = Math.max(0, Math.min(1, (clientY - r.top) / r.height));
    return {
      x: Math.round(x * 1000) / 1000,
      y: Math.round(y * 1000) / 1000
    };
  }

  function excerptOf(el) {
    if (!el) return "";
    var txt = (el.textContent || "").replace(/\s+/g, " ").trim();
    if (txt.length > MAX_EXCERPT) {
      txt = txt.slice(0, MAX_EXCERPT);
    }
    return txt;
  }

  function isExcludedElement(el) {
    var cur = el;
    while (cur && cur.nodeType === 1) {
      if (EXCLUDED_TAGS[cur.tagName]) return true;
      if (cur.hasAttribute("hidden") || cur.getAttribute("aria-hidden") === "true") return true;
      if (cur.isContentEditable || cur.getAttribute("contenteditable") === "true") return true;
      if (cur.tagName === "INPUT" && cur.type === "password") return true;
      try {
        var cs = window.getComputedStyle(cur);
        if (cs && (cs.display === "none" || cs.visibility === "hidden")) return true;
      } catch (_e) {
        // ignore
      }
      cur = cur.parentElement;
    }
    return false;
  }

  function containingBlock(node) {
    var cur = node && node.nodeType === 1 ? node : (node ? node.parentElement : null);
    while (cur && cur !== document.body && cur !== document.documentElement) {
      if (BLOCK_TAGS[cur.tagName]) return cur;
      try {
        var d = window.getComputedStyle(cur).display;
        if (d === "block" || d === "flex" || d === "grid" || d === "list-item" || d === "table-cell") {
          return cur;
        }
      } catch (_e) {
        // ignore
      }
      cur = cur.parentElement;
    }
    return document.body || document.documentElement;
  }

  function collectEligibleTextNodes(root) {
    var nodes = [];
    if (!root) return nodes;
    var walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
      acceptNode: function (node) {
        if (!node.nodeValue || node.nodeValue.length === 0) return NodeFilter.FILTER_REJECT;
        if (isExcludedElement(node.parentElement)) return NodeFilter.FILTER_REJECT;
        return NodeFilter.FILTER_ACCEPT;
      }
    });
    var cur;
    while ((cur = walker.nextNode())) {
      nodes.push(cur);
    }
    return nodes;
  }

  function utf16ToScalars(str, utf16Offset) {
    var limit = Math.max(0, Math.min(str.length, utf16Offset));
    var count = 0;
    for (var i = 0; i < limit; i++) {
      var code = str.charCodeAt(i);
      if (code >= 0xd800 && code <= 0xdbff && i + 1 < limit) {
        var next = str.charCodeAt(i + 1);
        if (next >= 0xdc00 && next <= 0xdfff) {
          i++;
        }
      }
      count++;
    }
    return count;
  }

  function scalarSlice(str, startScalar, endScalar) {
    var chars = Array.from(str);
    var s = Math.max(0, startScalar);
    var e = Math.min(chars.length, endScalar);
    if (e <= s) return "";
    return chars.slice(s, e).join("");
  }

  function scalarLength(str) {
    return Array.from(str).length;
  }

  function rangeFromScalarOffsets(root, startScalar, endScalar) {
    var textNodes = collectEligibleTextNodes(root);
    var acc = 0;
    var startNode = null;
    var startUtf16 = 0;
    var endNode = null;
    var endUtf16 = 0;
    var fullText = "";

    for (var i = 0; i < textNodes.length; i++) {
      var tn = textNodes[i];
      var val = tn.nodeValue || "";
      fullText += val;
      var scalars = Array.from(val);
      var nodeLen = scalars.length;
      if (startNode === null && startScalar >= acc && startScalar <= acc + nodeLen) {
        startNode = tn;
        startUtf16 = scalars.slice(0, startScalar - acc).join("").length;
      }
      if (endNode === null && endScalar >= acc && endScalar <= acc + nodeLen) {
        endNode = tn;
        endUtf16 = scalars.slice(0, endScalar - acc).join("").length;
      }
      acc += nodeLen;
    }
    if (!startNode || !endNode) {
      return { range: null, text: "" };
    }
    var range = document.createRange();
    range.setStart(startNode, startUtf16);
    range.setEnd(endNode, endUtf16);
    return { range: range, text: scalarSlice(fullText, startScalar, endScalar) };
  }

  function emitSelectionForElement(targetEl, clientX, clientY) {
    var el = targetEl && targetEl.nodeType === 1 ? targetEl : document.body;
    if (!el) return;
    var directTag = "";
    if (el.hasAttribute && el.hasAttribute("data-review-id")) {
      var candidate = el.getAttribute("data-review-id");
      if (candidate && findUniqueTaggedElement(candidate) === el) {
        directTag = candidate;
      }
    }
    var nearest = directTag ? null : nearestTaggedAncestor(el, true);
    var path = directTag ? [] : computeElementPath(el);
    var pt = directTag ? undefined : relativePoint(el, clientX, clientY);
    var r = elementRect(el);
    var payload = {
      type: "selection",
      selectionKind: "element",
      file: currentFileName(),
      tag: directTag,
      excerpt: excerptOf(el),
      rects: r ? [r] : []
    };
    if (!directTag) {
      payload.elementPath = path;
      if (pt) payload.point = pt;
      if (nearest) {
        payload.nearestTag = nearest.tag;
        payload.nearestTagExcerpt = excerptOf(nearest.el);
      }
    }
    send(payload);
  }

  function evaluateTextSelection() {
    if (!enabled) return;
    var sel = window.getSelection ? window.getSelection() : null;
    if (!sel || sel.rangeCount === 0 || sel.isCollapsed) {
      if (hasActiveTextSelection) {
        hasActiveTextSelection = false;
        send({ type: "textSelection", cleared: true });
      }
      return;
    }
    var range = sel.getRangeAt(0);
    var startEl = range.startContainer.nodeType === 1 ? range.startContainer : range.startContainer.parentElement;
    var endEl = range.endContainer.nodeType === 1 ? range.endContainer : range.endContainer.parentElement;
    if (isExcludedElement(startEl) || isExcludedElement(endEl)) {
      if (hasActiveTextSelection) {
        hasActiveTextSelection = false;
        send({ type: "textSelection", cleared: true });
      }
      return;
    }

    var rects = rangeRects(range);
    if (rects.length === 0) return;
    var lastRect = rects[rects.length - 1];
    var anchorRect = {
      x: lastRect.x,
      y: lastRect.y,
      width: lastRect.width,
      height: lastRect.height
    };
    var startBlock = containingBlock(range.startContainer);
    var endBlock = containingBlock(range.endContainer);

    if (startBlock !== endBlock) {
      var common = range.commonAncestorContainer;
      var commonEl = common && common.nodeType === 1 ? common : (common ? common.parentElement : document.body);
      var nearestMulti = nearestTaggedAncestor(commonEl, false);
      hasActiveTextSelection = true;
      var multiPayload = {
        type: "textSelection",
        multiBlock: true,
        file: currentFileName(),
        elementPath: computeElementPath(commonEl),
        excerpt: excerptOf(commonEl),
        rects: rects,
        anchorRect: anchorRect
      };
      if (nearestMulti) {
        multiPayload.nearestTag = nearestMulti.tag;
      }
      send(multiPayload);
      return;
    }

    // Build contiguous eligible text stream for startBlock with no inserted separators.
    var textNodes = collectEligibleTextNodes(startBlock);
    var fullText = "";
    var startScalar = -1;
    var endScalar = -1;
    var acc = 0;

    // Resolve container/offset when range endpoints land on element boundaries.
    var startBoundary = document.createRange();
    startBoundary.selectNodeContents(startBlock);
    startBoundary.setEnd(range.startContainer, range.startOffset);
    var endBoundary = document.createRange();
    endBoundary.selectNodeContents(startBlock);
    endBoundary.setEnd(range.endContainer, range.endOffset);

    for (var i = 0; i < textNodes.length; i++) {
      var tn = textNodes[i];
      var val = tn.nodeValue || "";
      var nodeScalars = scalarLength(val);
      if (startScalar < 0) {
        if (tn === range.startContainer) {
          startScalar = acc + utf16ToScalars(val, range.startOffset);
        } else if (range.comparePoint(tn, 0) >= 0) {
          startScalar = acc;
        }
      }
      if (endScalar < 0) {
        if (tn === range.endContainer) {
          endScalar = acc + utf16ToScalars(val, range.endOffset);
        } else if (range.comparePoint(tn, val.length) > 0) {
          endScalar = acc;
        }
      }
      fullText += val;
      acc += nodeScalars;
    }
    if (startScalar < 0) startScalar = 0;
    if (endScalar < 0) endScalar = acc;
    if (endScalar <= startScalar) {
      if (hasActiveTextSelection) {
        hasActiveTextSelection = false;
        send({ type: "textSelection", cleared: true });
      }
      return;
    }

    var quote = scalarSlice(fullText, startScalar, endScalar);
    if (!quote || !quote.trim()) {
      if (hasActiveTextSelection) {
        hasActiveTextSelection = false;
        send({ type: "textSelection", cleared: true });
      }
      return;
    }

    var qLen = endScalar - startScalar;
    if (qLen > MAX_QUOTE_SCALARS) {
      hasActiveTextSelection = true;
      send({
        type: "textSelection",
        tooLong: true,
        scalarLength: qLen,
        file: currentFileName(),
        rects: rects,
        anchorRect: anchorRect
      });
      return;
    }

    var prefixStart = Math.max(0, startScalar - MAX_CONTEXT_SCALARS);
    var suffixEnd = Math.min(acc, endScalar + MAX_CONTEXT_SCALARS);
    var prefix = scalarSlice(fullText, prefixStart, startScalar);
    var suffix = scalarSlice(fullText, endScalar, suffixEnd);
    var nearest = nearestTaggedAncestor(startBlock, false);

    hasActiveTextSelection = true;
    var msg = {
      type: "textSelection",
      file: currentFileName(),
      elementPath: computeElementPath(startBlock),
      quote: quote,
      prefix: prefix,
      suffix: suffix,
      startOffset: startScalar,
      endOffset: endScalar,
      rects: rects,
      anchorRect: anchorRect
    };
    if (nearest) {
      msg.nearestTag = nearest.tag;
    }
    send(msg);
  }

  function scheduleTextSelectionEval(immediate) {
    if (selectionTimer) {
      clearTimeout(selectionTimer);
      selectionTimer = null;
    }
    if (layoutTimer) {
      clearTimeout(layoutTimer);
      layoutTimer = null;
    }
    if (immediate) {
      evaluateTextSelection();
    } else {
      selectionTimer = setTimeout(function () {
        selectionTimer = null;
        evaluateTextSelection();
      }, 120);
    }
  }

  function emitGeometry(spec, reason) {
    var now = Date.now();
    if (reason === "layout" && now - lastGeometryAt < 34) {
      return;
    }
    lastGeometryAt = now;
    if (!spec || (!spec.tag && (!spec.elementPath || spec.elementPath.length === 0))) {
      send({ type: "geometry", tag: "", rects: [] });
      return;
    }

    var rootEl = null;
    if (spec.tag) {
      var res = countTaggedElements(spec.tag);
      if (res.count !== 1) {
        send({
          type: "geometry",
          tag: spec.tag,
          file: currentFileName(),
          rects: [],
          missing: true,
          ambiguous: res.count > 1
        });
        return;
      }
      rootEl = res.el;
    } else if (spec.elementPath && spec.elementPath.length > 0) {
      rootEl = resolveElementPath(spec.elementPath);
      if (!rootEl) {
        send({ type: "geometry", tag: "", file: currentFileName(), rects: [], missing: true });
        return;
      }
    }

    if (typeof spec.startOffset === "number" && typeof spec.endOffset === "number" && spec.endOffset > spec.startOffset) {
      var located = rangeFromScalarOffsets(rootEl, spec.startOffset, spec.endOffset);
      if (located.range) {
        var rRects = rangeRects(located.range);
        send({
          type: "geometry",
          tag: spec.tag || "",
          file: currentFileName(),
          rects: rRects,
          verifiedText: located.text,
          highlightStyle: spec.tag ? "durable" : "local"
        });
        return;
      }
    }

    var elR = elementRect(rootEl);
    send({
      type: "geometry",
      tag: spec.tag || "",
      file: currentFileName(),
      rects: elR ? [elR] : [],
      highlightStyle: spec.tag ? "durable" : "untagged"
    });
  }

  function emitBlockText(tag) {
    var res = countTaggedElements(tag);
    if (res.count !== 1) {
      send({
        type: "blockText",
        tag: tag,
        file: currentFileName(),
        missing: true,
        ambiguous: res.count > 1,
        text: "",
        rects: []
      });
      return;
    }
    var textNodes = collectEligibleTextNodes(res.el);
    var out = "";
    for (var i = 0; i < textNodes.length; i++) {
      out += textNodes[i].nodeValue || "";
      if (out.length >= MAX_BLOCK_TEXT_CHARS) {
        out = out.slice(0, MAX_BLOCK_TEXT_CHARS);
        break;
      }
    }
    var elR = elementRect(res.el);
    send({
      type: "blockText",
      tag: tag,
      file: currentFileName(),
      text: out,
      rects: elR ? [elR] : []
    });
  }

  function isRectInViewport(r, vw, vh) {
    if (!r || (r.width <= 0 && r.height <= 0)) return false;
    return (
      r.y + r.height >= -LAYOUT_VIEWPORT_MARGIN &&
      r.y <= vh + LAYOUT_VIEWPORT_MARGIN &&
      r.x + r.width >= -LAYOUT_VIEWPORT_MARGIN &&
      r.x <= vw + LAYOUT_VIEWPORT_MARGIN
    );
  }

  function scalarToUtf16Offset(scalars, scalarIdx) {
    var offsets = scalars._offsets;
    if (!offsets) {
      offsets = new Array(scalars.length + 1);
      offsets[0] = 0;
      for (var i = 0; i < scalars.length; i++) {
        offsets[i + 1] = offsets[i] + scalars[i].length;
      }
      scalars._offsets = offsets;
    }
    var limit = Math.min(scalars.length, Math.max(0, scalarIdx));
    return offsets[limit];
  }

  function collectNodeLineSegments(tn, baseScalar, vw, vh, rectBudget, out) {
    var val = tn.nodeValue || "";
    var scalars = Array.from(val);
    var len = scalars.length;
    if (len === 0 || rectBudget.remaining <= 0) return len;

    var range = document.createRange();
    range.selectNodeContents(tn);
    var fullRects = range.getClientRects ? range.getClientRects() : [];
    var visibleCount = 0;
    var singleRect = null;
    for (var k = 0; k < fullRects.length; k++) {
      var rp = rectPayload(fullRects[k]);
      if (rp && rp.width > 0 && rp.height > 0) {
        visibleCount++;
        if (visibleCount === 1) singleRect = rp;
      }
    }
    if (visibleCount === 0) return len;
    if (visibleCount === 1) {
      if (isRectInViewport(singleRect, vw, vh) && rectBudget.remaining > 0) {
        out.push({
          start: baseScalar,
          end: baseScalar + len,
          x: singleRect.x,
          y: singleRect.y,
          width: singleRect.width,
          height: singleRect.height
        });
        rectBudget.remaining--;
      }
      return len;
    }

    var start = 0;
    while (start < len && rectBudget.remaining > 0) {
      var startU16 = scalarToUtf16Offset(scalars, start);
      var firstEndU16 = scalarToUtf16Offset(scalars, start + 1);
      range.setStart(tn, startU16);
      range.setEnd(tn, firstEndU16);
      var seedRects = range.getClientRects();
      var seed = seedRects.length > 0 ? rectPayload(seedRects[0]) : null;
      if (!seed) {
        start++;
        continue;
      }
      var lo = start + 1;
      var hi = len;
      var best = start + 1;
      var bestRect = seed;
      while (lo <= hi) {
        var mid = (lo + hi) >> 1;
        range.setStart(tn, startU16);
        range.setEnd(tn, scalarToUtf16Offset(scalars, mid));
        var cr = range.getClientRects();
        var sameLine = true;
        var merged = null;
        for (var j = 0; j < cr.length; j++) {
          var p = rectPayload(cr[j]);
          if (!p || (p.width <= 0 && p.height <= 0)) continue;
          if (Math.abs(p.y - seed.y) > 4) {
            sameLine = false;
            break;
          }
          if (!merged) {
            merged = p;
          } else {
            var left = Math.min(merged.x, p.x);
            var top = Math.min(merged.y, p.y);
            var right = Math.max(merged.x + merged.width, p.x + p.width);
            var bottom = Math.max(merged.y + merged.height, p.y + p.height);
            merged = {
              x: Math.round(left * 100) / 100,
              y: Math.round(top * 100) / 100,
              width: Math.round((right - left) * 100) / 100,
              height: Math.round((bottom - top) * 100) / 100
            };
          }
        }
        if (sameLine && merged) {
          best = mid;
          bestRect = merged;
          lo = mid + 1;
        } else {
          hi = mid - 1;
        }
      }
      if (isRectInViewport(bestRect, vw, vh) && rectBudget.remaining > 0) {
        out.push({
          start: baseScalar + start,
          end: baseScalar + best,
          x: bestRect.x,
          y: bestRect.y,
          width: bestRect.width,
          height: bestRect.height
        });
        rectBudget.remaining--;
      }
      start = best;
    }
    return len;
  }

  function isBlockElement(el) {
    if (!el || el.nodeType !== 1) return false;
    if (BLOCK_TAGS[el.tagName]) return true;
    try {
      var d = window.getComputedStyle(el).display;
      return d === "block" || d === "flex" || d === "grid" || d === "list-item" || d === "table-cell";
    } catch (_e) {
      return false;
    }
  }

  function emitVisibleLayout() {
    if (!enabled || !activePort || !document.body) return;
    lastLayoutAt = Date.now();
    var vw = window.innerWidth || document.documentElement.clientWidth || 0;
    var vh = window.innerHeight || document.documentElement.clientHeight || 0;
    if (vw <= 0 || vh <= 0) return;

    var rectBudget = { remaining: MAX_RECTS };
    var textRemaining = MAX_LAYOUT_TEXT_CHARS;

    // Pass 1: Count all [data-review-id] tags across the document for uniqueness.
    var tagNodes = document.querySelectorAll("[data-review-id]");
    var tagCounts = Object.create(null);
    for (var i = 0; i < tagNodes.length; i++) {
      var tv = tagNodes[i].getAttribute("data-review-id");
      if (!tv) continue;
      tagCounts[tv] = (tagCounts[tv] || 0) + 1;
    }

    var tags = [];
    var ambiguousTags = [];
    var seenAmbiguous = Object.create(null);
    for (var t = 0; t < tagNodes.length; t++) {
      var el = tagNodes[t];
      var tag = el.getAttribute("data-review-id");
      if (!tag) continue;
      if (tagCounts[tag] > 1) {
        if (!seenAmbiguous[tag] && ambiguousTags.length < MAX_LAYOUT_AMBIGUOUS) {
          seenAmbiguous[tag] = true;
          ambiguousTags.push(tag);
        }
        continue;
      }
      if (tags.length >= MAX_LAYOUT_TAGS || rectBudget.remaining <= 0) continue;
      if (isExcludedElement(el)) continue;
      var tr = elementRect(el);
      if (!isRectInViewport(tr, vw, vh)) continue;
      tags.push({
        tag: tag,
        rect: tr,
        elementPath: computeElementPath(el)
      });
      rectBudget.remaining--;
    }

    // Pass 2: Collect visible public block elements (untagged & text-bearing).
    var blocks = [];
    var blockEls = [];
    var walker = document.createTreeWalker(document.body, NodeFilter.SHOW_ELEMENT, {
      acceptNode: function (node) {
        if (isExcludedElement(node)) return NodeFilter.FILTER_REJECT;
        return isBlockElement(node) ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_SKIP;
      }
    });
    var cur;
    while ((cur = walker.nextNode()) && blocks.length < MAX_LAYOUT_BLOCKS && rectBudget.remaining > 0) {
      var br = elementRect(cur);
      if (!isRectInViewport(br, vw, vh)) continue;
      var bPath = computeElementPath(cur);
      if (bPath.length === 0) continue;
      var directTag = "";
      if (cur.hasAttribute && cur.hasAttribute("data-review-id")) {
        var dt = cur.getAttribute("data-review-id");
        if (dt && tagCounts[dt] === 1) directTag = dt;
      }
      var nearest = directTag ? null : nearestTaggedAncestor(cur, true);
      var entry = {
        elementPath: bPath,
        rect: br
      };
      if (directTag) entry.tag = directTag;
      if (nearest) entry.nearestTag = nearest.tag;
      blocks.push(entry);
      blockEls.push(cur);
      rectBudget.remaining--;
    }

    // Pass 3: Populate eligible text and per-line rects for leaf text-bearing blocks.
    for (var b = 0; b < blockEls.length; b++) {
      if (textRemaining <= 0) break;
      var bel = blockEls[b];
      var allTextNodes = collectEligibleTextNodes(bel);
      if (allTextNodes.length === 0) continue;
      // Only attach text/lines to blocks that directly own at least one eligible text node
      // (matching evaluateTextSelection's containingBlock(node) === bel).
      var ownsText = false;
      for (var n = 0; n < allTextNodes.length; n++) {
        if (containingBlock(allTextNodes[n]) === bel) {
          ownsText = true;
          break;
        }
      }
      if (!ownsText) continue;

      var fullText = "";
      var acc = 0;
      var lines = [];
      for (var m = 0; m < allTextNodes.length; m++) {
        var tn = allTextNodes[m];
        var val = tn.nodeValue || "";
        if (fullText.length + val.length > textRemaining) {
          var allowed = Math.max(0, textRemaining - fullText.length);
          fullText += val.slice(0, allowed);
          break;
        }
        fullText += val;
        acc += collectNodeLineSegments(tn, acc, vw, vh, rectBudget, lines);
      }
      if (fullText.length > 0) {
        blocks[b].text = fullText;
        textRemaining -= fullText.length;
        if (lines.length > 0) {
          blocks[b].lines = lines;
        }
      }
    }

    send({
      type: "visibleLayout",
      file: currentFileName(),
      tags: tags,
      blocks: blocks,
      ambiguousTags: ambiguousTags
    });
  }

  function scheduleVisibleLayout(immediate) {
    if (!enabled) return;
    if (layoutTimer) {
      clearTimeout(layoutTimer);
      layoutTimer = null;
    }
    if (immediate) {
      emitVisibleLayout();
      return;
    }
    var elapsed = Date.now() - lastLayoutAt;
    var delay = elapsed >= LAYOUT_THROTTLE_MS ? 16 : LAYOUT_THROTTLE_MS - elapsed;
    layoutTimer = setTimeout(function () {
      layoutTimer = null;
      emitVisibleLayout();
    }, delay);
  }

  function setArmed(next) {
    armed = !!next;
    if (armed) {
      document.documentElement.setAttribute("data-scion-review-armed", "true");
    } else {
      document.documentElement.removeAttribute("data-scion-review-armed");
    }
  }

  function onContextMenu(e) {
    if (!enabled) return;
    e.preventDefault();
    emitSelectionForElement(e.target, e.clientX, e.clientY);
  }

  function onClick(e) {
    if (!enabled || !armed) return;
    e.preventDefault();
    e.stopPropagation();
    setArmed(false);
    emitSelectionForElement(e.target, e.clientX, e.clientY);
  }

  function onKeyDown(e) {
    if (!enabled) return;
    if (e.key === "Escape") {
      if (armed || hasActiveTextSelection) {
        setArmed(false);
        hasActiveTextSelection = false;
        send({ type: "cancelled" });
      }
      return;
    }
    if ((e.key === "F10" && e.shiftKey) || e.key === "ContextMenu") {
      var active = document.activeElement;
      if (active && active !== document.body && active !== document.documentElement) {
        e.preventDefault();
        emitSelectionForElement(active, NaN, NaN);
      }
    }
  }

  function onSelectionChange() {
    if (!enabled) return;
    scheduleTextSelectionEval(false);
  }

  function onPointerOrKeySettle() {
    if (!enabled) return;
    scheduleTextSelectionEval(true);
  }

  function onLayoutChange() {
    if (!enabled) return;
    if (locatedSpec) {
      emitGeometry(locatedSpec, "layout");
    }
    if (hasActiveTextSelection) {
      scheduleTextSelectionEval(false);
    }
    scheduleVisibleLayout(false);
  }

  function attachReviewListeners() {
    document.addEventListener("contextmenu", onContextMenu, true);
    document.addEventListener("click", onClick, true);
    document.addEventListener("keydown", onKeyDown, true);
    document.addEventListener("selectionchange", onSelectionChange);
    document.addEventListener("pointerup", onPointerOrKeySettle, true);
    document.addEventListener("touchend", onPointerOrKeySettle, true);
    document.addEventListener("keyup", onPointerOrKeySettle, true);
    window.addEventListener("scroll", onLayoutChange, true);
    window.addEventListener("resize", onLayoutChange);
    if (typeof MutationObserver !== "undefined" && document.body) {
      mutationObserver = new MutationObserver(function () {
        if (locatedSpec && locatedSpec.tag) {
          emitGeometry(locatedSpec, "layout");
        }
        scheduleVisibleLayout(false);
      });
      mutationObserver.observe(document.body, {
        childList: true,
        subtree: true,
        attributes: true,
        attributeFilter: ["data-review-id"]
      });
    }
  }

  function detachReviewListeners() {
    document.removeEventListener("contextmenu", onContextMenu, true);
    document.removeEventListener("click", onClick, true);
    document.removeEventListener("keydown", onKeyDown, true);
    document.removeEventListener("selectionchange", onSelectionChange);
    document.removeEventListener("pointerup", onPointerOrKeySettle, true);
    document.removeEventListener("touchend", onPointerOrKeySettle, true);
    document.removeEventListener("keyup", onPointerOrKeySettle, true);
    window.removeEventListener("scroll", onLayoutChange, true);
    window.removeEventListener("resize", onLayoutChange);
    if (selectionTimer) {
      clearTimeout(selectionTimer);
      selectionTimer = null;
    }
    if (layoutTimer) {
      clearTimeout(layoutTimer);
      layoutTimer = null;
    }
    if (mutationObserver) {
      mutationObserver.disconnect();
      mutationObserver = null;
    }
    setArmed(false);
    locatedSpec = null;
    hasActiveTextSelection = false;
  }

  function applyTheme(theme, tokens) {
    if (theme === "light" || theme === "dark") {
      document.documentElement.setAttribute("data-scion-theme", theme);
    } else {
      document.documentElement.removeAttribute("data-scion-theme");
    }
    var allowedKeys = Object.keys(ALLOWED_THEME_TOKENS);
    for (var i = 0; i < allowedKeys.length; i++) {
      var k = allowedKeys[i];
      var v = tokens && typeof tokens === "object" ? tokens[k] : "";
      if (typeof v === "string" && v.length > 0 && v.length <= 64) {
        document.documentElement.style.setProperty(k, v);
      } else {
        document.documentElement.style.removeProperty(k);
      }
    }
  }

  function teardownPort() {
    enabled = false;
    detachReviewListeners();
    if (activePort) {
      try {
        activePort.onmessage = null;
        activePort.close();
      } catch (_e) {
        // ignore
      }
    }
    activePort = null;
    activeMountId = null;
  }

  function handlePortMessage(e) {
    var msg = e && e.data;
    if (!msg || typeof msg !== "object") return;
    if (msg.protocol !== PROTOCOL || msg.mountId !== activeMountId || msg.generation !== activeGeneration) {
      return;
    }
    switch (msg.type) {
      case "enable":
        if (!enabled) {
          enabled = true;
          attachReviewListeners();
        }
        send({ type: "ready", file: currentFileName(), capabilities: CAPABILITIES });
        scheduleVisibleLayout(true);
        break;
      case "disable":
        enabled = false;
        detachReviewListeners();
        break;
      case "arm":
        if (enabled) setArmed(true);
        break;
      case "cancel":
        setArmed(false);
        locatedSpec = null;
        hasActiveTextSelection = false;
        emitGeometry(null, "cancel");
        break;
      case "setTheme":
        applyTheme(msg.theme, msg.tokens);
        break;
      case "locate":
        if (!enabled) break;
        locatedSpec = {
          tag: typeof msg.tag === "string" ? msg.tag : "",
          elementPath: Array.isArray(msg.elementPath) ? msg.elementPath : [],
          startOffset: typeof msg.startOffset === "number" ? msg.startOffset : undefined,
          endOffset: typeof msg.endOffset === "number" ? msg.endOffset : undefined
        };
        if (msg.scrollIntoView) {
          var scrollTarget = locatedSpec.tag
            ? findUniqueTaggedElement(locatedSpec.tag)
            : resolveElementPath(locatedSpec.elementPath);
          if (scrollTarget && scrollTarget.scrollIntoView) {
            scrollTarget.scrollIntoView({ behavior: "smooth", block: "center" });
          }
        }
        emitGeometry(locatedSpec, "locate");
        break;
      case "requestBlockText":
        if (!enabled || typeof msg.tag !== "string" || !msg.tag) break;
        emitBlockText(msg.tag);
        break;
      case "requestVisibleLayout":
        if (!enabled) break;
        scheduleVisibleLayout(true);
        break;
      default:
        break;
    }
  }

  // Only activate after a live host bootstrap transfers a MessagePort.
  window.addEventListener("message", function (e) {
    if (e.source !== window.parent) return;
    var msg = e.data;
    if (!msg || typeof msg !== "object" || msg.type !== PROTOCOL + ":bootstrap") {
      return;
    }
    if (!e.ports || e.ports.length !== 1 || typeof msg.mountId !== "string" || !msg.mountId) {
      return;
    }
    teardownPort();
    activePort = e.ports[0];
    activeMountId = msg.mountId;
    activeGeneration = typeof msg.generation === "number" ? msg.generation : 1;
    activePort.onmessage = handlePortMessage;
    activePort.start();
    if (msg.theme || msg.tokens) {
      applyTheme(msg.theme, msg.tokens);
    }
    enabled = true;
    attachReviewListeners();
    send({ type: "ready", file: currentFileName(), capabilities: CAPABILITIES });
    scheduleVisibleLayout(true);
  });
})();
