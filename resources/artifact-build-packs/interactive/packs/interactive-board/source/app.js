/* Tic-Tac-Toe domain logic wired onto shared scion-app-helper.js, scion-optimistic-helper.js,
 * and board-grid.js.
 * - Starts optimistic pending marks ONLY in the play click handler (via board-grid.js onActivate),
 *   so armed Review gestures never emit proposals or flash .is-pending.
 * - Keeps turn, move counter, and scores strictly derived from saved state until matching state arrives.
 * - Uses scion-optimistic-helper.js for late-failure rollback after accepted (via onSettlement),
 *   decline/conflict handling, and non-replay timeout recheck.
 */
(function () {
  "use strict";

  var COORDS = ["A1", "B1", "C1", "A2", "B2", "C2", "A3", "B3", "C3"];
  var WIN_LINES = {
    r0: [0, 1, 2],
    r1: [3, 4, 5],
    r2: [6, 7, 8],
    c0: [0, 3, 6],
    c1: [1, 4, 7],
    c2: [2, 5, 8],
    d0: [0, 4, 8],
    d1: [2, 4, 6]
  };

  var DEFAULT_STATE = {
    c0: "_", c1: "_", c2: "_",
    c3: "_", c4: "_", c5: "_",
    c6: "_", c7: "_", c8: "_",
    turn: "X",
    status: "playing",
    win_line: "none",
    move_count: 0,
    history: "",
    x_wins: 0,
    o_wins: 0,
    draws: 0,
    game_number: 1
  };

  var currentState = cloneState(DEFAULT_STATE);
  var currentRevision = 0;
  var optimistic = null;

  var connBadge = document.getElementById("conn-badge");
  var gameBadge = document.getElementById("game-badge");
  var turnBanner = document.getElementById("turn-banner");
  var turnIndicator = document.getElementById("turn-indicator");
  var turnText = document.getElementById("turn-text");
  var moveCounter = document.getElementById("move-counter");
  var feedbackEl = document.getElementById("feedback");
  var btnNewGame = document.getElementById("btn-new-game");
  var btnResetAll = document.getElementById("btn-reset-all");
  var scoreX = document.getElementById("score-x");
  var scoreD = document.getElementById("score-d");
  var scoreO = document.getElementById("score-o");
  var stateRev = document.getElementById("state-rev");
  var historyList = document.getElementById("history-list");
  var boardEl = document.getElementById("board");

  function cloneState(src) {
    var out = {};
    var keys = Object.keys(DEFAULT_STATE);
    for (var i = 0; i < keys.length; i++) {
      var k = keys[i];
      out[k] = src && src[k] !== undefined ? src[k] : DEFAULT_STATE[k];
    }
    return out;
  }

  function setFeedback(msg, isError) {
    feedbackEl.textContent = msg || "";
    feedbackEl.classList.toggle("is-error", Boolean(isError));
  }

  function isAppInteractive() {
    return Boolean(window.scionApp && window.scionApp.isReady());
  }

  function isReviewArmed() {
    return Boolean(window.scionApp && window.scionApp.isReviewArmed());
  }

  var grid = window.ScionBoardGrid.create({
    boardEl: boardEl,
    cols: 3,
    rows: 3,
    isInteractive: isAppInteractive,
    isReviewArmed: isReviewArmed,
    onActivate: function (cellIdx) {
      handleCellActivate(cellIdx);
    }
  });

  function syncGridPending(pendingList) {
    var list = Array.isArray(pendingList)
      ? pendingList
      : (optimistic ? optimistic.getAllPending() : []);
    var nextIdx = -1;
    for (var i = 0; i < list.length; i++) {
      var entry = list[i];
      if (entry && entry.preview && typeof entry.preview.cell === "number") {
        nextIdx = entry.preview.cell;
        break;
      }
    }
    if (nextIdx >= 0) {
      grid.setPending(nextIdx);
    } else {
      grid.clearPending();
    }
  }

  function handleOptimisticEvent(ev) {
    if (!ev || !ev.entry) return;
    var preview = ev.entry.preview || {};
    var coord = preview.coord || "";

    switch (ev.type) {
      case "accepted":
        setFeedback(
          "Playing " + (preview.mark || "") + " at " + coord + " — waiting for saved board…",
          false
        );
        break;
      case "confirmed":
        setFeedback("", false);
        break;
      case "declined":
        if (ev.reason === "busy") {
          setFeedback("Finish or cancel the open action first.", true);
        } else if (ev.reason === "review_active") {
          setFeedback("Exit Review selection to play.", false);
        } else {
          setFeedback("Move cancelled.", false);
        }
        break;
      case "failed":
        if (ev.late) {
          setFeedback(
            "Move at " + coord + " failed after acceptance (" + (ev.reason || "failed") + ") — restored saved board.",
            true
          );
        } else {
          setFeedback("Move failed: " + (ev.reason || "unknown"), true);
        }
        break;
      case "conflict":
        setFeedback(
          ev.message || "Board changed while your move was pending — showing saved board.",
          true
        );
        break;
      case "uncertain":
        setFeedback(
          "Outcome for " + coord + " is unconfirmed (" + (ev.reason || "timeout") + ") — showing saved board.",
          true
        );
        break;
      default:
        break;
    }
  }

  function matchMoveState(state, revision, entry) {
    var preview = entry.preview;
    var cellKey = "c" + preview.cell;
    var savedVal = state[cellKey];

    if (state.game_number !== preview.gameNumber) {
      return {
        status: "conflict",
        message: "Board moved to Game #" + state.game_number + " — showing saved board."
      };
    }
    if (
      savedVal === preview.mark &&
      (revision > entry.baseRevision || state.move_count > preview.baseMoveCount)
    ) {
      return "matched";
    }
    if (savedVal === "X" || savedVal === "O") {
      return {
        status: "conflict",
        message: "Square " + preview.coord + " was already taken by " + savedVal + " — showing saved board."
      };
    }
    if (state.status !== "playing") {
      return {
        status: "conflict",
        message: "Game #" + state.game_number + " already ended — showing saved board."
      };
    }
    if (revision > entry.baseRevision && state.turn !== preview.mark) {
      return {
        status: "conflict",
        message: "Board updated while your move was pending — it is now " + state.turn + "'s turn."
      };
    }
    return "pending";
  }

  function render() {
    var st = currentState;
    var winCells = WIN_LINES[st.win_line] || [];
    var ready = isAppInteractive();
    var pendingIdx = grid.getPending();

    // Turn, move count, game badge, and scores ALWAYS reflect saved state only.
    gameBadge.textContent = "Game #" + st.game_number;
    moveCounter.textContent = st.move_count + " / 9";
    scoreX.textContent = String(st.x_wins);
    scoreD.textContent = String(st.draws);
    scoreO.textContent = String(st.o_wins);
    stateRev.textContent = "rev " + currentRevision;

    turnBanner.classList.toggle("is-highlighted", st.status === "x_wins" || st.status === "o_wins");
    turnIndicator.classList.remove("mark-x", "mark-o");

    if (st.status === "playing") {
      turnIndicator.textContent = st.turn;
      turnIndicator.classList.add(st.turn === "X" ? "mark-x" : "mark-o");
      turnText.textContent = st.turn + "'s turn — tap any open square";
    } else if (st.status === "x_wins") {
      turnIndicator.textContent = "X";
      turnIndicator.classList.add("mark-x");
      turnText.textContent = "X wins! Tap New Game to play again.";
    } else if (st.status === "o_wins") {
      turnIndicator.textContent = "O";
      turnIndicator.classList.add("mark-o");
      turnText.textContent = "O wins! Tap New Game to play again.";
    } else {
      turnIndicator.textContent = "=";
      turnText.textContent = "It's a draw! Tap New Game to play again.";
    }

    var cellButtons = grid.getCells();
    for (var i = 0; i < cellButtons.length; i++) {
      var btn = cellButtons[i];
      var savedVal = st["c" + i];
      var isSavedOccupied = savedVal === "X" || savedVal === "O";
      var pending = !isSavedOccupied && optimistic ? optimistic.getPending("cell:" + i) : null;
      var pendingMark = pending && pending.preview ? pending.preview.mark : "";
      var displayMark = isSavedOccupied ? savedVal : pendingMark;
      var isPending = pendingIdx === i || Boolean(pending && pendingMark);
      var isWin = winCells.indexOf(i) !== -1;

      var markEl = btn.querySelector(".mark");
      markEl.textContent = displayMark;
      markEl.classList.toggle("mark-x", displayMark === "X");
      markEl.classList.toggle("mark-o", displayMark === "O");
      btn.classList.toggle("is-occupied", isSavedOccupied);
      btn.classList.toggle("is-win", isWin);
      btn.disabled = !ready;
      btn.setAttribute(
        "aria-label",
        "Cell " + COORDS[i] + ", " +
          (isSavedOccupied ? "occupied by " + savedVal : (isPending ? "pending " + pendingMark : "empty"))
      );
    }

    btnNewGame.disabled = !ready;
    btnResetAll.disabled = !ready;

    while (historyList.firstChild) {
      historyList.removeChild(historyList.firstChild);
    }
    var entries = st.history
      ? st.history.split(",").map(function (s) { return s.trim(); }).filter(Boolean)
      : [];
    if (entries.length === 0) {
      var emptyLi = document.createElement("li");
      emptyLi.className = "log-empty";
      emptyLi.textContent = "No moves yet.";
      historyList.appendChild(emptyLi);
    } else {
      for (var j = 0; j < entries.length; j++) {
        var li = document.createElement("li");
        li.className = "log-pill";
        var item = entries[j];
        var parts = item.split(":");
        if (parts.length === 2) {
          var numSpan = document.createElement("span");
          numSpan.textContent = (j + 1) + ". ";
          var pSpan = document.createElement("span");
          pSpan.textContent = parts[0];
          pSpan.className = parts[0] === "X" ? "mark-x" : "mark-o";
          var cSpan = document.createElement("span");
          cSpan.textContent = " " + parts[1];
          li.appendChild(numSpan);
          li.appendChild(pSpan);
          li.appendChild(cSpan);
        } else {
          li.textContent = (j + 1) + ". " + item;
        }
        historyList.appendChild(li);
      }
    }
  }

  async function invokeSimpleAction(action, input, pendingLabel) {
    if (!isAppInteractive()) {
      setFeedback("Waiting for Scion app connection…", true);
      return;
    }
    if (isReviewArmed()) {
      return;
    }
    setFeedback(pendingLabel, false);
    var res = await window.scionApp.propose(action, input);
    if (res.status === "accepted") {
      setFeedback(pendingLabel + " — waiting for saved board…", false);
    } else if (res.status === "declined") {
      if (res.reason === "busy") {
        setFeedback("Finish or cancel the open action first.", true);
      } else if (res.reason === "review_active") {
        setFeedback("Exit Review selection to play.", false);
      } else {
        setFeedback("Action cancelled.", false);
      }
    } else if (res.status === "failed") {
      setFeedback("Action failed: " + (res.reason || "unknown"), true);
    }
  }

  function handleCellActivate(cellIdx) {
    if (currentState.status !== "playing") {
      setFeedback("Game #" + currentState.game_number + " is finished. Tap New Game to start another.", true);
      return;
    }
    var existing = currentState["c" + cellIdx];
    if (existing === "X" || existing === "O") {
      setFeedback("Cell " + COORDS[cellIdx] + " is already taken by " + existing + ".", true);
      return;
    }
    if (optimistic) {
      if (optimistic.hasPending()) {
        setFeedback("Finish waiting for the current move first.", true);
        return;
      }
      var mark = currentState.turn;
      setFeedback("Playing " + mark + " at " + COORDS[cellIdx] + "…", false);
      optimistic.submit({
        key: "cell:" + cellIdx,
        action: "make_move",
        input: { cell: cellIdx },
        preview: {
          cell: cellIdx,
          mark: mark,
          coord: COORDS[cellIdx],
          gameNumber: currentState.game_number,
          baseMoveCount: currentState.move_count
        },
        matchesState: matchMoveState
      });
    } else {
      invokeSimpleAction(
        "make_move",
        { cell: cellIdx },
        "Playing " + currentState.turn + " at " + COORDS[cellIdx]
      );
    }
  }

  btnNewGame.addEventListener("click", function () {
    invokeSimpleAction("new_game", {}, "Starting a new game");
  });

  btnResetAll.addEventListener("click", function () {
    invokeSimpleAction("reset_scores", {}, "Resetting board and scores");
  });

  if (window.scionApp) {
    window.scionApp.onReady(function () {
      connBadge.textContent = "Live";
      connBadge.classList.remove("conn-pending");
      connBadge.classList.add("conn-ready");
      setFeedback("", false);
      render();
    });

    // Subscribe to saved state BEFORE creating the optimistic tracker so
    // currentState is always up to date when the tracker reconciles and renders.
    window.scionApp.onState(function (state, revision) {
      currentState = cloneState(state);
      currentRevision = typeof revision === "number" ? revision : currentRevision;
      render();
    });
  } else {
    connBadge.textContent = "Offline";
  }

  if (window.scionOptimistic && typeof window.scionOptimistic.createTracker === "function") {
    optimistic = window.scionOptimistic.createTracker({
      app: window.scionApp,
      onChange: function (pendingList) {
        syncGridPending(pendingList);
        render();
      },
      onEvent: function (ev) {
        handleOptimisticEvent(ev);
      }
    });
  }

  render();
})();
