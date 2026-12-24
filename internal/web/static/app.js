// Live updates without polling: the page listens to the event stream and, when something concerns it, re-reads
// itself and changes what differs in the live region. Nothing navigates and nothing that stayed the same is rebuilt, so
// scroll position, focus, open sections and tooltips survive.
(function () {
  "use strict";
  var live = document.querySelector("[data-live]");
  var badge = document.getElementById("live");
  var tip = document.getElementById("tip");

  function fmt(ms) {
    var s = Math.max(0, Math.floor(ms / 1000));
    if (s < 60) return s + " s";
    if (s < 3600) return Math.floor(s / 60) + " m " + ("0" + (s % 60)).slice(-2) + " s";
    return Math.floor(s / 3600) + " h " + ("0" + Math.floor(s / 60) % 60).slice(-2) + " m";
  }
  function put(el, text) { if (el.textContent !== text) el.textContent = text; }
  // Counters tick on the client from the moments the server rendered: up from data-since, down to data-eta (the end of
  // a run) and data-in (its start).
  function tick() {
    var now = Date.now();
    document.querySelectorAll("time[data-since]").forEach(function (el) { put(el, fmt(now - Number(el.dataset.since))); });
    document.querySelectorAll("time[data-eta]").forEach(function (el) {
      var ms = Number(el.dataset.eta) - now;
      put(el, ms < 1500 ? "almost done" : "~" + fmt(ms + 500) + " left");
    });
    document.querySelectorAll("time[data-in]").forEach(function (el) {
      put(el, "~" + fmt(Math.max(Number(el.dataset.in) - now + 500, 1000)));
    });
  }
  setInterval(tick, 1000);
  tick();

  // Tooltips: one element, positioned next to the pointer.
  document.addEventListener("pointermove", function (e) {
    var t = e.target.closest ? e.target.closest("[data-tip]") : null;
    if (!t) { tip.hidden = true; return; }
    var inner = e.target.closest(".step[data-tip]");
    tip.textContent = (inner || t).dataset.tip;
    tip.hidden = false;
    var w = tip.offsetWidth;
    tip.style.left = Math.min(e.clientX + 12, window.innerWidth - w - 8) + "px";
    tip.style.top = e.clientY + 16 + "px";
  });
  document.addEventListener("click", function (e) {
    var b = e.target.closest("[data-copy]");
    if (!b || !navigator.clipboard) return;
    navigator.clipboard.writeText(b.dataset.copy).then(function () {
      b.textContent = "Copied";
      setTimeout(function () { b.textContent = "Copy"; }, 1500);
    });
  });

  function follow() {
    var el = document.querySelector("[data-follow-end]");
    if (el) el.scrollTop = el.scrollHeight;
  }
  follow();

  // The offer of a new version. "Later" is remembered for that version only, by this browser.
  function offer() {
    var box = document.querySelector("[data-update]");
    if (!box) return;
    var latest = box.dataset.latest, later = null;
    try { later = localStorage.getItem("localci-later"); } catch (_) {}
    box.hidden = !latest || (box.dataset.phase === "available" && later === latest);
  }
  offer();
  document.addEventListener("click", function (e) {
    var box = document.querySelector("[data-update]");
    if (!box || !e.target.closest) return;
    if (e.target.closest("[data-update-later]")) {
      try { localStorage.setItem("localci-later", box.dataset.latest); } catch (_) {}
      box.hidden = true;
      return;
    }
    var go = e.target.closest("[data-update-go]");
    if (!go || go.disabled) return;
    go.disabled = true;
    fetch("/update", { method: "POST", headers: { "X-Localci-Key": document.body.dataset.key } }).then(function (res) {
      if (res.ok) return refresh();
      return res.json().then(function (b) { throw new Error(b.error); });
    }).catch(function (err) {
      go.disabled = false;
      box.querySelector("p").textContent = (err && err.message) || "The update could not be started.";
    });
  });

  // The buttons of a run: data-post is where they go, data-ask what to confirm first. Repeating a run opens the new one.
  document.addEventListener("click", function (e) {
    var b = e.target.closest ? e.target.closest("[data-post]") : null;
    if (!b || b.disabled || (b.dataset.ask && !window.confirm(b.dataset.ask))) return;
    b.disabled = true;
    fetch(b.dataset.post, { method: "POST", headers: { "X-Localci-Key": document.body.dataset.key } }).then(function (res) {
      return res.json().then(function (out) {
        if (!res.ok) throw new Error(out.error);
        if (out.runs && out.runs.length) location.href = "/runs/" + encodeURIComponent(out.runs[0].id); else soon();
      });
    }).catch(function (err) {
      b.disabled = false;
      window.alert((err && err.message) || "localci did not answer.");
    });
  });
  // A filter applies as soon as a value is picked; typed text waits for Enter.
  document.addEventListener("change", function (e) {
    if (e.target.matches && e.target.matches("[data-filter] select")) e.target.form.requestSubmit();
  });

  // morph makes the children of a the children of b, touching only what differs. Children with a data-k are the same
  // thing wherever they moved to; the others are matched by position.
  function morph(a, b) {
    var keyed = {}, at = a.firstChild, n, next;
    for (n = a.firstChild; n; n = n.nextSibling) if (n.dataset && n.dataset.k) keyed[n.dataset.k] = n;
    for (n = b.firstChild; n; n = next) {
      next = n.nextSibling;
      var key = n.dataset && n.dataset.k, same = key ? keyed[key] : at;
      if (same && !key && (same.nodeName !== n.nodeName || (same.dataset && same.dataset.k))) same = null;
      if (!same) { a.insertBefore(document.importNode(n, true), at); continue; }
      if (same === at) at = at.nextSibling; else a.insertBefore(same, at);
      if (n.nodeType !== 1) { if (same.nodeValue !== n.nodeValue) same.nodeValue = n.nodeValue; continue; }
      attributes(same, n);
      morph(same, n);
    }
    while (at) { n = at.nextSibling; a.removeChild(at); at = n; }
  }
  function attributes(a, b) {
    var i, name;
    for (i = a.attributes.length - 1; i >= 0; i--) {
      name = a.attributes[i].name;
      if (name !== "open" && !b.hasAttribute(name)) a.removeAttribute(name); // whether a section is open is the reader's
    }
    for (i = 0; i < b.attributes.length; i++) {
      name = b.attributes[i].name;
      if (name !== "open" && a.getAttribute(name) !== b.attributes[i].value) a.setAttribute(name, b.attributes[i].value);
    }
  }

  if (!live || !window.ReadableStream) return;
  var run = live.dataset.run;
  var seq = Number(live.dataset.seq) || 0;
  var follows = live.dataset.follow === "true";
  var version = document.documentElement.dataset.version;
  var pending = null, busy = false, stale = false, gap = 250;

  // Events come in bursts of hundreds. The first one of a burst refreshes the page soon and the rest share a refresh every
  // gap, which grows with what a refresh costs: a page with thousands of steps never spends its time re-reading itself. In a
  // tab nobody looks at only the title is seen, so there it is enough now and then.
  function soon() {
    stale = true;
    if (pending || busy) return;
    pending = setTimeout(function () { pending = null; refresh(); }, document.hidden ? Math.max(gap, 10000) : gap);
  }
  document.addEventListener("visibilitychange", function () {
    if (document.hidden || !stale) return;
    clearTimeout(pending);
    pending = null;
    soon();
  });

  async function refresh() {
    if (busy) { stale = true; return; }
    busy = true;
    stale = false;
    var began = performance.now();
    try {
      var res = await fetch(location.href, { headers: { Accept: "text/html" }, cache: "no-store" });
      if (!res.ok) return;
      var doc = new DOMParser().parseFromString(await res.text(), "text/html");
      var next = doc.querySelector("[data-live]");
      if (!next) return;
      if (doc.documentElement.dataset.version !== version) { location.reload(); return; } // a new localci: its scripts too
      var logs = document.querySelector("[data-follow-end]");
      var atEnd = logs && logs.scrollHeight - logs.scrollTop - logs.clientHeight < 40;
      morph(live, next);
      document.title = doc.title;
      var box = document.querySelector("[data-update]"), offered = doc.querySelector("[data-update]");
      if (box && offered) { attributes(box, offered); morph(box, offered); offer(); }
      live.dataset.follow = next.dataset.follow;
      follows = next.dataset.follow === "true";
      tick();
      if (atEnd) follow();
      live.dispatchEvent(new Event("localci:refreshed"));
    } catch (_) { /* the next event retries */ } finally {
      busy = false;
      gap = Math.min(Math.max((performance.now() - began) * 5, 250), 3000);
      if (stale) soon();
    }
  }

  // What a run waits for (load, memory) changes without an event, so a page that says it looks again now and then.
  setInterval(function () { if (!document.hidden && live.querySelector("[data-waits]")) soon(); }, 5000);

  // The stream names every event by its kind, so it is read as plain text: each "data:" line is an event.
  function handle(data) {
    if (data.kind === "update.state") { soon(); return; }
    if (run && (data.run !== run || !follows)) return; // a finished run's page no longer changes
    soon();
  }

  var lost = false;
  async function connect() {
    try {
      // A page about one run needs everything of that run; the others only that something moved, not every step.
      var res = await fetch("/live?since=" + seq + (run ? "&run=" + encodeURIComponent(run) : "&brief=1"), { headers: { Accept: "text/event-stream" }, cache: "no-store" });
      if (!res.ok || !res.body) throw new Error("stream " + res.status);
      if (badge) badge.dataset.state = "on";
      if (lost) { lost = false; soon(); }
      var reader = res.body.getReader(), dec = new TextDecoder(), buf = "";
      for (;;) {
        var chunk = await reader.read();
        if (chunk.done) break;
        buf += dec.decode(chunk.value, { stream: true });
        var parts = buf.split("\n\n");
        buf = parts.pop();
        parts.forEach(function (block) {
          var data = null, id = null;
          block.split("\n").forEach(function (line) {
            if (line.indexOf("id: ") === 0) id = Number(line.slice(4));
            else if (line.indexOf("data: ") === 0) data = line.slice(6);
          });
          if (id) seq = id;
          if (data) { try { handle(JSON.parse(data)); } catch (_) {} }
        });
      }
    } catch (_) { /* reconnect below */ }
    if (badge) badge.dataset.state = "off";
    lost = true;
    setTimeout(connect, 1000);
  }
  connect();
})();
