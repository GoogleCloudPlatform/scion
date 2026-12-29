/* Scion Interactive App Helper (scion.app.v1 + flat scion.review.v1 multiplexing)
 * Inert until a live parent host establishes a MessageChannel handshake.
 * Classic script, zero network calls, zero storage access.
 */
(function () {
  "use strict";

  var APP_PROTOCOL = "scion.app.v1";
  var APP_BOOTSTRAP_TYPE = "scion.app.v1:bootstrap";
  var REVIEW_PROTOCOL = "scion.review.v1";

  var ALLOWED_THEME_TOKENS = {
    "--scion-surface": true,
    "--scion-surface-subtle": true,
    "--scion-text": true,
    "--scion-text-secondary": true,
    "--scion-divider": true,
    "--scion-accent": true,
    "--scion-selection-fill": true
  };

  var REVIEW_CAPABILITIES = ["element-tag", "page", "theme-tokens", "visible-layout"];

  var activePort = null;
  var activeMountId = "";
  var activeGeneration = 0;
  var offeredChannels = [];
  var readySent = false;
  var readyListeners = [];
  var lastReadyDetail = null;
  var reviewEnabled = false;
  var reviewArmed = false;
  var correlationSeq = 0;
  var pendingProposals = {};
  var acceptedProposals = {};
  var settlementListeners = [];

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

  function applyTheme(theme, tokens) {
    var root = document.documentElement;
    if (!root) return;
    if (theme === "light" || theme === "dark") {
      root.setAttribute("data-scion-theme", theme);
    }
    if (tokens && typeof tokens === "object") {
      var keys = Object.keys(tokens);
      for (var i = 0; i < keys.length; i++) {
        var k = keys[i];
        if (ALLOWED_THEME_TOKENS[k] && typeof tokens[k] === "string") {
          root.style.setProperty(k, tokens[k]);
        }
      }
    }
  }

  function postApp(type, correlationId, payload) {
    if (!activePort || !activeMountId) return;
    try {
      activePort.postMessage({
        protocol: APP_PROTOCOL,
        mountId: activeMountId,
        generation: activeGeneration,
        type: type,
        correlationId: correlationId,
        payload: payload
      });
    } catch (_e) {
      // ignore closed port
    }
  }

  function postReview(msg) {
    if (!activePort || !activeMountId || !reviewEnabled) return;
    msg.protocol = REVIEW_PROTOCOL;
    msg.mountId = activeMountId;
    msg.generation = activeGeneration;
    try {
      activePort.postMessage(msg);
    } catch (_e) {
      // ignore closed port
    }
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

  function emitVisibleLayout() {
    if (!reviewEnabled) return;
    var nodes = document.querySelectorAll("[data-review-id]");
    var counts = {};
    for (var i = 0; i < nodes.length; i++) {
      var t = nodes[i].getAttribute("data-review-id");
      if (t) counts[t] = (counts[t] || 0) + 1;
    }
    var tags = [];
    var ambiguousTags = [];
    for (var j = 0; j < nodes.length; j++) {
      var tag = nodes[j].getAttribute("data-review-id");
      if (!tag) continue;
      if (counts[tag] > 1) {
        if (ambiguousTags.indexOf(tag) === -1) ambiguousTags.push(tag);
        continue;
      }
      var r = rectPayload(nodes[j].getBoundingClientRect());
      if (r) {
        tags.push({ tag: tag, rect: r });
      }
    }
    postReview({
      type: "visibleLayout",
      file: currentFileName(),
      tags: tags,
      blocks: [],
      ambiguousTags: ambiguousTags
    });
  }

  function handleReviewMessage(msg) {
    if (offeredChannels.indexOf("review") === -1) return;
    switch (msg.type) {
      case "enable":
        reviewEnabled = true;
        postReview({
          type: "ready",
          file: currentFileName(),
          capabilities: REVIEW_CAPABILITIES.slice()
        });
        emitVisibleLayout();
        break;
      case "disable":
        reviewArmed = false;
        reviewEnabled = false;
        break;
      case "arm":
        if (reviewEnabled) reviewArmed = true;
        break;
      case "cancel":
        reviewArmed = false;
        break;
      case "setTheme":
        applyTheme(msg.theme, msg.tokens);
        break;
      case "locate": {
        if (!reviewEnabled) return;
        var el = msg.tag ? findUniqueTaggedElement(msg.tag) : null;
        if (!el) {
          postReview({
            type: "geometry",
            tag: msg.tag || "",
            file: currentFileName(),
            rects: [],
            missing: Boolean(msg.tag)
          });
          return;
        }
        if (msg.scrollIntoView && el.scrollIntoView) {
          el.scrollIntoView({ block: "center", behavior: "smooth" });
        }
        var r = rectPayload(el.getBoundingClientRect());
        postReview({
          type: "geometry",
          tag: msg.tag,
          file: currentFileName(),
          rects: r ? [r] : [],
          highlightStyle: "durable"
        });
        break;
      }
      case "requestVisibleLayout":
        emitVisibleLayout();
        break;
      default:
        break;
    }
  }

  function cloneShallowState(obj) {
    if (!obj || typeof obj !== "object" || Array.isArray(obj)) return null;
    var copy = {};
    var keys = Object.keys(obj);
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      if (k === "__proto__" || k === "constructor" || k === "prototype") continue;
      copy[k] = obj[k];
    }
    return copy;
  }

  var latestState = null;
  var latestStateRevision = 0;
  var stateListeners = [];

  function handleAppMessage(msg) {
    if (msg.type === "setTheme" && msg.payload && typeof msg.payload === "object") {
      applyTheme(msg.payload.theme, msg.payload.tokens);
      return;
    }
    if (msg.type === "state" && msg.payload && typeof msg.payload === "object") {
      var st = cloneShallowState(msg.payload.state);
      var rev = typeof msg.payload.revision === "number" ? msg.payload.revision : 0;
      if (st !== null) {
        latestState = st;
        latestStateRevision = rev;
        var listeners = stateListeners.slice();
        for (var i = 0; i < listeners.length; i++) {
          try {
            listeners[i](cloneShallowState(latestState), latestStateRevision);
          } catch (_err) {
            // ignore listener errors
          }
        }
      }
      return;
    }
    var corr = typeof msg.correlationId === "string" ? msg.correlationId : "";
    var resolver = corr ? pendingProposals[corr] : null;
    if (resolver) {
      if (msg.type === "declined" || msg.type === "failed" || msg.type === "completed") {
        delete pendingProposals[corr];
        resolver({
          status: msg.type,
          reason: msg.payload && typeof msg.payload.reason === "string" ? msg.payload.reason : undefined,
          correlationId: corr
        });
      } else if (msg.type === "accepted") {
        // Resolve caller with accepted receipt; keep correlationId tracked so
        // late completed/failed settlements reach onSettlement subscribers.
        delete pendingProposals[corr];
        acceptedProposals[corr] = true;
        resolver({ status: "accepted", correlationId: corr });
      }
      return;
    }
    if (corr && acceptedProposals[corr] && (msg.type === "completed" || msg.type === "failed")) {
      delete acceptedProposals[corr];
      var settlement = {
        correlationId: corr,
        status: msg.type,
        reason: msg.payload && typeof msg.payload.reason === "string" ? msg.payload.reason : undefined
      };
      var sListeners = settlementListeners.slice();
      for (var j = 0; j < sListeners.length; j++) {
        try {
          sListeners[j](settlement);
        } catch (_sErr) {
          // isolate listener errors
        }
      }
    }
  }

  function onPortMessage(e) {
    var msg = e && e.data;
    if (!msg || typeof msg !== "object") return;
    if (msg.mountId !== activeMountId || msg.generation !== activeGeneration) return;
    if (msg.protocol === REVIEW_PROTOCOL) {
      handleReviewMessage(msg);
      return;
    }
    if (msg.protocol === APP_PROTOCOL) {
      handleAppMessage(msg);
    }
  }

  document.addEventListener(
    "click",
    function (e) {
      if (!reviewEnabled || !reviewArmed) return;
      e.preventDefault();
      e.stopPropagation();
      reviewArmed = false;
      var target = e.target && e.target.closest ? e.target.closest("[data-review-id]") : null;
      var el = target || e.target;
      var tag = target ? target.getAttribute("data-review-id") || "" : "";
      var r = el && el.getBoundingClientRect ? rectPayload(el.getBoundingClientRect()) : null;
      postReview({
        type: "selection",
        selectionKind: "element",
        file: currentFileName(),
        tag: tag,
        excerpt: "",
        rects: r ? [r] : []
      });
    },
    true
  );

  document.addEventListener(
    "contextmenu",
    function (e) {
      if (!reviewEnabled) return;
      var target = e.target && e.target.closest ? e.target.closest("[data-review-id]") : null;
      if (!target) return;
      e.preventDefault();
      var tag = target.getAttribute("data-review-id") || "";
      var r = rectPayload(target.getBoundingClientRect());
      postReview({
        type: "selection",
        selectionKind: "element",
        file: currentFileName(),
        tag: tag,
        excerpt: "",
        rects: r ? [r] : []
      });
    },
    true
  );

  document.addEventListener(
    "keydown",
    function (e) {
      if (!reviewEnabled) return;
      if (!(e.shiftKey && e.key === "F10")) return;
      var active = document.activeElement;
      var target = active && active.closest ? active.closest("[data-review-id]") : null;
      if (!target) return;
      e.preventDefault();
      var tag = target.getAttribute("data-review-id") || "";
      var r = rectPayload(target.getBoundingClientRect());
      postReview({
        type: "selection",
        selectionKind: "element",
        file: currentFileName(),
        tag: tag,
        excerpt: "",
        rects: r ? [r] : []
      });
    },
    true
  );

  function cloneReadyDetail() {
    if (!lastReadyDetail) return null;
    return {
      channels: lastReadyDetail.channels.slice(),
      file: lastReadyDetail.file
    };
  }

  function dispatchReadyEvent(detail) {
    try {
      if (typeof window.dispatchEvent !== "function") return;
      var ev;
      if (typeof CustomEvent === "function") {
        ev = new CustomEvent("scion:app-ready", { detail: detail });
      } else if (document && typeof document.createEvent === "function") {
        ev = document.createEvent("CustomEvent");
        ev.initCustomEvent("scion:app-ready", false, false, detail);
      }
      if (ev) {
        window.dispatchEvent(ev);
      }
    } catch (_err) {
      // ignore
    }
  }

  function notifyReady(detail) {
    lastReadyDetail = {
      channels: detail.channels.slice(),
      file: detail.file
    };
    var listeners = readyListeners.slice();
    readyListeners = [];
    for (var i = 0; i < listeners.length; i++) {
      try {
        listeners[i](cloneReadyDetail());
      } catch (_err) {
        // isolate listener errors
      }
    }
    dispatchReadyEvent(cloneReadyDetail());
  }

  window.addEventListener("message", function (e) {
    var data = e && e.data;
    if (!data || typeof data !== "object" || data.type !== APP_BOOTSTRAP_TYPE) return;
    if (!e.ports || !e.ports[0]) return;
    if (typeof data.mountId !== "string" || !data.mountId || typeof data.generation !== "number") {
      return;
    }
    if (data.generation <= activeGeneration) return;

    if (activePort) {
      try {
        activePort.onmessage = null;
        activePort.close();
      } catch (_err) {
        // ignore
      }
    }

    activePort = e.ports[0];
    activeMountId = data.mountId;
    activeGeneration = data.generation;
    offeredChannels = Array.isArray(data.channels) ? data.channels.slice() : ["app"];
    readySent = false;
    reviewEnabled = false;
    reviewArmed = false;
    pendingProposals = {};
    acceptedProposals = {};
    latestState = null;
    latestStateRevision = 0;

    applyTheme(data.theme, data.tokens);

    activePort.onmessage = onPortMessage;
    activePort.start();

    var supported = [];
    if (offeredChannels.indexOf("app") !== -1) supported.push("app");
    if (offeredChannels.indexOf("review") !== -1) supported.push("review");

    var readyPayload = {
      channels: supported,
      file: currentFileName()
    };

    readySent = true;
    postApp("ready", "frame:ready", readyPayload);
    notifyReady(readyPayload);
  });

  window.scionApp = {
    isReady: function () {
      return Boolean(activePort && readySent);
    },
    onReady: function (fn) {
      if (typeof fn !== "function") {
        return function () {};
      }
      if (activePort && readySent) {
        try {
          fn(cloneReadyDetail());
        } catch (_err) {
          // isolate listener errors
        }
        return function () {};
      }
      readyListeners.push(fn);
      return function () {
        var idx = readyListeners.indexOf(fn);
        if (idx !== -1) {
          readyListeners.splice(idx, 1);
        }
      };
    },
    isReviewArmed: function () {
      return Boolean(reviewEnabled && reviewArmed);
    },
    getState: function () {
      return cloneShallowState(latestState);
    },
    getStateRevision: function () {
      return latestStateRevision;
    },
    onState: function (fn) {
      if (typeof fn !== "function") {
        return function () {};
      }
      stateListeners.push(fn);
      if (latestState !== null) {
        try {
          fn(cloneShallowState(latestState), latestStateRevision);
        } catch (_err) {
          // ignore listener errors
        }
      }
      return function () {
        var idx = stateListeners.indexOf(fn);
        if (idx !== -1) stateListeners.splice(idx, 1);
      };
    },
    onSettlement: function (fn) {
      if (typeof fn !== "function") {
        return function () {};
      }
      settlementListeners.push(fn);
      return function () {
        var idx = settlementListeners.indexOf(fn);
        if (idx !== -1) settlementListeners.splice(idx, 1);
      };
    },
    propose: function (action, input) {
      if (!activePort || !readySent) {
        return Promise.resolve({ status: "failed", reason: "not_ready" });
      }
      correlationSeq += 1;
      var corrId = "req-" + correlationSeq;
      return new Promise(function (resolve) {
        pendingProposals[corrId] = resolve;
        postApp("propose", corrId, {
          action: action,
          input: input || {}
        });
      });
    }
  };
})();
