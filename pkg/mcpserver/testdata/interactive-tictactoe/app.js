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
  var cellButtons = Array.prototype.slice.call(document.querySelectorAll(".cell"));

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

  function render() {
    var st = currentState;
    var winCells = WIN_LINES[st.win_line] || [];
    var ready = isAppInteractive();

    gameBadge.textContent = "Game #" + st.game_number;
    moveCounter.textContent = st.move_count + " / 9";
    scoreX.textContent = String(st.x_wins);
    scoreD.textContent = String(st.draws);
    scoreO.textContent = String(st.o_wins);
    stateRev.textContent = "rev " + currentRevision;

    turnBanner.classList.toggle("is-win", st.status === "x_wins" || st.status === "o_wins");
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

    for (var i = 0; i < cellButtons.length; i++) {
      var btn = cellButtons[i];
      var val = st["c" + i];
      var markEl = btn.querySelector(".mark");
      var isOccupied = val === "X" || val === "O";
      var isWin = winCells.indexOf(i) !== -1;

      markEl.textContent = isOccupied ? val : "";
      markEl.classList.toggle("mark-x", val === "X");
      markEl.classList.toggle("mark-o", val === "O");
      btn.classList.toggle("is-occupied", isOccupied);
      btn.classList.toggle("is-win", isWin);
      btn.disabled = !ready;
      btn.setAttribute(
        "aria-label",
        "Cell " + COORDS[i] + ", " + (isOccupied ? "occupied by " + val : "empty")
      );
    }

    btnNewGame.disabled = !ready;
    btnResetAll.disabled = !ready;

    while (historyList.firstChild) {
      historyList.removeChild(historyList.firstChild);
    }
    var entries = st.history ? st.history.split(",").map(function (s) { return s.trim(); }).filter(Boolean) : [];
    if (entries.length === 0) {
      var emptyLi = document.createElement("li");
      emptyLi.className = "history-empty";
      emptyLi.textContent = "No moves yet.";
      historyList.appendChild(emptyLi);
    } else {
      for (var j = 0; j < entries.length; j++) {
        var li = document.createElement("li");
        li.className = "history-pill";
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

  async function invokeAction(action, input, pendingLabel) {
    if (!window.scionApp || !window.scionApp.isReady()) {
      setFeedback("Waiting for Scion app connection…", true);
      return;
    }
    if (window.scionApp.isReviewArmed()) {
      return;
    }
    setFeedback(pendingLabel, false);
    var res = await window.scionApp.propose(action, input);
    if (res.status === "accepted") {
      setFeedback(pendingLabel + " — waiting for handler…", false);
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

  for (var idx = 0; idx < cellButtons.length; idx++) {
    (function (cellIdx) {
      cellButtons[cellIdx].addEventListener("click", function () {
        if (!window.scionApp || !window.scionApp.isReady() || window.scionApp.isReviewArmed()) {
          return;
        }
        if (currentState.status !== "playing") {
          setFeedback("Game #" + currentState.game_number + " is finished. Tap New Game to start another.", true);
          return;
        }
        var existing = currentState["c" + cellIdx];
        if (existing === "X" || existing === "O") {
          setFeedback("Cell " + COORDS[cellIdx] + " is already taken by " + existing + ".", true);
          return;
        }
        invokeAction(
          "make_move",
          { cell: cellIdx },
          "Playing " + currentState.turn + " at " + COORDS[cellIdx]
        );
      });
    })(idx);
  }

  btnNewGame.addEventListener("click", function () {
    invokeAction("new_game", {}, "Starting a new game");
  });

  btnResetAll.addEventListener("click", function () {
    invokeAction("reset_scores", {}, "Resetting board and scores");
  });

  if (window.scionApp) {
    window.scionApp.onReady(function () {
      connBadge.textContent = "Live";
      connBadge.classList.remove("conn-pending");
      connBadge.classList.add("conn-ready");
      setFeedback("", false);
      render();
    });

    window.scionApp.onState(function (state, revision) {
      currentState = cloneState(state);
      currentRevision = typeof revision === "number" ? revision : currentRevision;
      setFeedback("", false);
      render();
    });
  } else {
    connBadge.textContent = "Offline";
  }

  render();
})();
