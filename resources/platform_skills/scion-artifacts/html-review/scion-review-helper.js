/* Scion HTML Review Helper (scion.review.v1)
 * Inert until a live parent host establishes a MessageChannel handshake.
 * Classic script, zero network calls, zero storage access.
 */
(function () {
  "use strict";

  var PROTOCOL = "scion.review.v1";
  var MAX_EXCERPT = 240;
  var activePort = null;
  var activeMountId = null;
  var activeGeneration = 0;
  var enabled = false;
  var armed = false;
  var locatedTag = null;
  var lastGeometryAt = 0;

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

  function findUniqueTaggedElement(tag) {
    if (!tag || typeof tag !== "string") return null;
    var nodes = document.querySelectorAll("[data-review-id]");
    var match = null;
    var count = 0;
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].getAttribute("data-review-id") === tag) {
        match = nodes[i];
        count++;
        if (count > 1) return null;
      }
    }
    return count === 1 ? match : null;
  }

  function nearestTaggedElement(el) {
    var cur = el;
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

  function rectPayload(el) {
    var r = el.getBoundingClientRect();
    if (!isFinite(r.left) || !isFinite(r.top) || !isFinite(r.width) || !isFinite(r.height)) {
      return null;
    }
    return {
      x: Math.round(r.left * 100) / 100,
      y: Math.round(r.top * 100) / 100,
      width: Math.round(r.width * 100) / 100,
      height: Math.round(r.height * 100) / 100
    };
  }

  function excerptOf(el) {
    var txt = (el.textContent || "").replace(/\s+/g, " ").trim();
    if (txt.length > MAX_EXCERPT) {
      txt = txt.slice(0, MAX_EXCERPT);
    }
    return txt;
  }

  function emitGeometry(tag, reason) {
    var now = Date.now();
    if (reason === "layout" && now - lastGeometryAt < 34) {
      return;
    }
    lastGeometryAt = now;
    if (!tag) {
      send({ type: "geometry", tag: "", rects: [] });
      return;
    }
    var el = findUniqueTaggedElement(tag);
    if (!el) {
      send({ type: "geometry", tag: tag, rects: [], missing: true });
      return;
    }
    var r = rectPayload(el);
    send({
      type: "geometry",
      tag: tag,
      file: currentFileName(),
      rects: r ? [r] : []
    });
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
    var hit = nearestTaggedElement(e.target);
    if (!hit) return;
    e.preventDefault();
    var r = rectPayload(hit.el);
    send({
      type: "selection",
      selectionKind: "element",
      file: currentFileName(),
      tag: hit.tag,
      excerpt: excerptOf(hit.el),
      rects: r ? [r] : []
    });
  }

  function onClick(e) {
    if (!enabled || !armed) return;
    var hit = nearestTaggedElement(e.target);
    if (!hit) return;
    e.preventDefault();
    e.stopPropagation();
    setArmed(false);
    var r = rectPayload(hit.el);
    send({
      type: "selection",
      selectionKind: "element",
      file: currentFileName(),
      tag: hit.tag,
      excerpt: excerptOf(hit.el),
      rects: r ? [r] : []
    });
  }

  function onKeyDown(e) {
    if (!enabled) return;
    if (e.key === "Escape" && armed) {
      setArmed(false);
      send({ type: "cancelled" });
    }
  }

  function onLayoutChange() {
    if (!enabled || !locatedTag) return;
    emitGeometry(locatedTag, "layout");
  }

  function attachReviewListeners() {
    document.addEventListener("contextmenu", onContextMenu, true);
    document.addEventListener("click", onClick, true);
    document.addEventListener("keydown", onKeyDown, true);
    window.addEventListener("scroll", onLayoutChange, true);
    window.addEventListener("resize", onLayoutChange);
  }

  function detachReviewListeners() {
    document.removeEventListener("contextmenu", onContextMenu, true);
    document.removeEventListener("click", onClick, true);
    document.removeEventListener("keydown", onKeyDown, true);
    window.removeEventListener("scroll", onLayoutChange, true);
    window.removeEventListener("resize", onLayoutChange);
    setArmed(false);
    locatedTag = null;
  }

  function applyTheme(theme) {
    if (theme === "light" || theme === "dark") {
      document.documentElement.setAttribute("data-scion-theme", theme);
    } else {
      document.documentElement.removeAttribute("data-scion-theme");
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
        send({ type: "ready", file: currentFileName(), capabilities: ["element-tag"] });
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
        locatedTag = null;
        emitGeometry("", "cancel");
        break;
      case "setTheme":
        applyTheme(msg.theme);
        break;
      case "locate":
        if (!enabled) break;
        locatedTag = typeof msg.tag === "string" ? msg.tag : null;
        if (locatedTag && msg.scrollIntoView) {
          var el = findUniqueTaggedElement(locatedTag);
          if (el && el.scrollIntoView) {
            el.scrollIntoView({ behavior: "smooth", block: "center" });
          }
        }
        emitGeometry(locatedTag, "locate");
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
    if (msg.theme) {
      applyTheme(msg.theme);
    }
    enabled = true;
    attachReviewListeners();
    send({ type: "ready", file: currentFileName(), capabilities: ["element-tag"] });
  });
})();
