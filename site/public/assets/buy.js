// The checkout on the buy page (/buy/, /zh/buy/): Paddle's overlay checkout
// for the RemoHop Teams price. The form stays hidden, and the page shows how
// to buy by email instead, until Paddle.js has loaded.
(function () {
  "use strict";
  var form = document.getElementById("buy");
  if (!form || !window.Paddle) return;
  var d = form.dataset;
  var zh = d.locale.indexOf("zh") === 0;
  var users = document.getElementById("users");
  var teams = document.getElementById("teams");
  var total = document.getElementById("total");
  var err = document.getElementById("buy-err");
  var done = document.getElementById("buy-done");
  var unit = Number(d.unit);
  var maxTeams = Number(d.maxTeams);
  var text = zh ? {
    users: "用户数应是 1 到 " + users.max + " 之间的整数。",
    bad: "这不是团队 ID：",
    many: "最多 " + maxTeams + " 个团队。",
    failed: "结账没有打开。请稍后再试，或写信给我们。"
  } : {
    users: "The number of users is a whole number from 1 to " + users.max + ".",
    bad: "Not a team ID: ",
    many: "At most " + maxTeams + " teams.",
    failed: "The checkout did not open. Try again later, or write to us."
  };

  function count() {
    var n = Number(users.value);
    return Number.isInteger(n) && n >= 1 && n <= Number(users.max) ? n : 0;
  }
  function update() {
    var n = count();
    total.textContent = n ? "$" + (n * unit).toLocaleString("en-US") : "–";
  }
  function show(msg) {
    err.textContent = msg;
    err.hidden = !msg;
  }
  // The team IDs typed, as a list: 64 hex characters each, separated by
  // spaces, commas or new lines.
  function teamIDs() {
    var seen = {}, out = [];
    var parts = teams.value.toLowerCase().split(/[\s,;]+/);
    for (var i = 0; i < parts.length; i++) {
      var p = parts[i];
      if (!p || seen[p]) continue;
      if (!/^[0-9a-f]{64}$/.test(p)) throw new Error(text.bad + (p.length > 20 ? p.slice(0, 20) + "…" : p));
      seen[p] = true;
      out.push(p);
    }
    if (out.length > maxTeams) throw new Error(text.many);
    return out;
  }

  try {
    Paddle.Initialize({
      token: d.token,
      eventCallback: function (e) {
        if (e && e.name === "checkout.completed") {
          form.hidden = true;
          done.hidden = false;
          done.focus();
        }
      }
    });
  } catch (e) {
    return;
  }
  document.getElementById("buy-fallback").hidden = true;
  form.hidden = false;
  users.addEventListener("input", function () { show(""); update(); });
  teams.addEventListener("input", function () { show(""); });
  update();

  form.addEventListener("submit", function (ev) {
    ev.preventDefault();
    show("");
    var n = count();
    if (!n) { show(text.users); users.focus(); return; }
    var ids;
    try { ids = teamIDs(); } catch (e) { show(e.message); teams.focus(); return; }
    var opts = {
      items: [{ priceId: d.price, quantity: n }],
      settings: {
        displayMode: "overlay",
        variant: "one-page",
        locale: d.locale,
        theme: window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light"
      }
    };
    if (ids.length) opts.customData = { team_ids: ids };
    try {
      Paddle.Checkout.open(opts);
    } catch (e) {
      show(text.failed);
    }
  });
})();
