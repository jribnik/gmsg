"use strict";
// gmsg web client. All text is inserted as text nodes / textContent, never parsed as markup. The token comes from the
// URL fragment printed by `gmsg web`, is kept for this tab only, and is sent as a header on every API call.
(function () {
  var token = location.hash.slice(1);
  if (token) {
    history.replaceState(null, "", location.pathname);
    try { sessionStorage.setItem("gmsg-token", token); } catch (e) { /* storage blocked: a reload needs the URL again */ }
  } else {
    try { token = sessionStorage.getItem("gmsg-token") || ""; } catch (e) { token = ""; }
  }

  var $ = function (id) { return document.getElementById(id); };
  var convsEl = $("convs"), msgsEl = $("msgs"), textEl = $("text"), toEl = $("to"), sendEl = $("send");
  var statusEl = $("status"), errEl = $("err"), titleEl = $("thread-title"), headAvatar = $("thread-avatar");
  var convs = [], thread = [], current = null, newMode = false, refreshTimer = null;
  var GROUP_GAP_MS = 5 * 60 * 1000, STAMP_GAP_MS = 60 * 60 * 1000;
  var cfg = { auto_previews: false };

  function showErr(msg) { errEl.textContent = msg || ""; errEl.hidden = !msg; }
  function setStatus(text, cls) { statusEl.textContent = text; statusEl.className = "status " + (cls || ""); }
  function el(tag, cls, text) {
    var n = document.createElement(tag);
    if (cls) { n.className = cls; }
    if (text !== undefined) { n.textContent = text; }
    return n;
  }

  function api(path, opts) {
    opts = opts || {};
    opts.headers = Object.assign({ "X-Gmsg-Token": token }, opts.headers || {});
    return fetch(path, opts).then(function (r) {
      return r.json().catch(function () { return {}; }).then(function (body) {
        if (!r.ok) { var err = new Error(body.error || ("HTTP " + r.status)); err.body = body; throw err; }
        return body;
      });
    });
  }

  // ---- formatting ----------------------------------------------------------------------------------------------
  function sameDay(a, b) { return a.toDateString() === b.toDateString(); }
  function clock(ms) { return new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }); }
  function listTime(ms) {
    if (!ms) { return ""; }
    var d = new Date(ms), now = new Date();
    if (sameDay(d, now)) { return clock(ms); }
    var diff = (now - d) / 864e5;
    if (diff < 6) { return d.toLocaleDateString([], { weekday: "short" }); }
    return d.toLocaleDateString([], { month: "short", day: "numeric" });
  }
  function dayLabel(ms) {
    var d = new Date(ms), now = new Date(), y = new Date(now.getTime() - 864e5);
    if (sameDay(d, now)) { return "Today"; }
    if (sameDay(d, y)) { return "Yesterday"; }
    return d.toLocaleDateString([], { weekday: "long", month: "long", day: "numeric", year: d.getFullYear() === now.getFullYear() ? undefined : "numeric" });
  }
  function stampLabel(ms) {
    var d = new Date(ms), now = new Date(), y = new Date(now.getTime() - 864e5);
    if (sameDay(d, now)) { return clock(ms); }
    if (sameDay(d, y)) { return "Yesterday · " + clock(ms); }
    var diff = (now - d) / 864e5;
    var day = diff < 6 ? d.toLocaleDateString([], { weekday: "short" }) : d.toLocaleDateString([], { month: "short", day: "numeric", year: d.getFullYear() === now.getFullYear() ? undefined : "numeric" });
    return day + " · " + clock(ms);
  }
  function outStatus(st) {
    st = st || "";
    if (/FAIL/.test(st)) { return "Not sent"; }
    if (/DISPLAYED/.test(st)) { return "Read"; }
    if (/DELIVERED/.test(st)) { return "Delivered"; }
    if (/SENDING|SENT_PENDING|PENDING/.test(st)) { return "Sending…"; }
    return "";
  }
  function initials(name) {
    var words = (name || "").replace(/[^\p{L}\p{N}\s]/gu, " ").trim().split(/\s+/).filter(Boolean);
    if (!words.length || /^\d/.test(words[0])) { return "#"; }
    return (words[0][0] + (words.length > 1 ? words[words.length - 1][0] : "")).toUpperCase();
  }
  function hue(name) {
    var h = 0, s = name || "";
    for (var i = 0; i < s.length; i++) { h = (h * 31 + s.charCodeAt(i)) >>> 0; }
    h ^= h >>> 15; h = Math.imul(h, 2246822519) >>> 0; h ^= h >>> 13; h = Math.imul(h, 3266489917) >>> 0; h ^= h >>> 16; // spread similar numbers apart
    return "a" + ((h >>> 0) % 12);
  }
  // Contact photos: fetched with the token header (an <img src> could not send it), shown via blob: URLs, cached per
  // participant. A 404 (no photo) is remembered, and the initials tile simply stays.
  var photos = {};
  function photoURL(pid) {
    if (!photos[pid]) {
      // "no photo" (404) is final; a failure (the phone or network hiccuped) is forgotten after a minute so a later render retries
      var forget = function () { setTimeout(function () { delete photos[pid]; }, 60000); };
      photos[pid] = fetch("/api/avatar?p=" + encodeURIComponent(pid), { headers: { "X-Gmsg-Token": token } })
        .then(function (r) { if (!r.ok && r.status !== 404) { forget(); } return r.ok ? r.blob() : null; })
        .then(function (b) { return b && b.size ? URL.createObjectURL(b) : null; })
        .catch(function () { forget(); return null; });
    }
    return photos[pid];
  }
  var photoUrls = {}; // pid -> blob url once known, so a re-rendered tile shows its photo at once (no letter flash)
  function applyPhoto(tile, pid) {
    tile.dataset.pid = pid || "";
    if (!pid) { return; }
    function put(url) {
      var img = document.createElement("img");
      img.alt = ""; img.src = url;
      tile.textContent = ""; tile.classList.add("photo"); tile.classList.remove("generic"); tile.appendChild(img);
    }
    if (photoUrls[pid]) { put(photoUrls[pid]); return; }
    photoURL(pid).then(function (url) {
      if (!url || tile.dataset.pid !== pid) { return; }
      photoUrls[pid] = url;
      put(url);
    });
  }
  function personIcon() {
    var ns = "http://www.w3.org/2000/svg", svg = document.createElementNS(ns, "svg"), p = document.createElementNS(ns, "path");
    svg.setAttribute("viewBox", "0 0 24 24"); svg.setAttribute("aria-hidden", "true");
    p.setAttribute("fill", "currentColor");
    p.setAttribute("d", "M12 12a4.5 4.5 0 1 0 0-9 4.5 4.5 0 0 0 0 9zm0 2.2c-3 0-9 1.5-9 4.5V21h18v-2.3c0-3-6-4.5-9-4.5z");
    svg.appendChild(p);
    return svg;
  }
  // Like Google's: one letter on a solid colour, or a person glyph for numbers and unknown senders.
  function avatar(name, small, pid) {
    var letter = (name || "").trim().charAt(0), named = /\p{L}/u.test(letter);
    var t = el("div", "avatar " + hue(name) + (small ? " small" : ""));
    if (named) { t.textContent = letter.toUpperCase(); } else { t.classList.add("generic"); t.appendChild(personIcon()); }
    applyPhoto(t, pid);
    return t;
  }
  // Group threads get a cluster of the members' photos (up to four) instead of one tile.
  function groupAvatar(members) {
    var box = el("div", "avatar-cluster n" + Math.min(members.length, 4));
    members.slice(0, 4).forEach(function (m) {
      var a = avatar(m.name, false, m.avatar);
      a.classList.add("mini");
      box.appendChild(a);
    });
    return box;
  }
  // Sender-name colours in group threads (one stable colour per person).
  var WHO_COLORS = ["#a50e0e", "#6a1b9a", "#0b6e4f", "#1a5fb4", "#8a4b00", "#006a6a", "#9c1a6a", "#4a5568"];
  var WHO_COLORS_DARK = ["#ff9b8f", "#d7a6f2", "#7fd8b4", "#8ab4f8", "#f0b86a", "#6fd6d6", "#f48fb1", "#aab4c3"];
  function whoColor(name) {
    var h = 0, s = name || "";
    for (var i = 0; i < s.length; i++) { h = (h * 31 + s.charCodeAt(i)) >>> 0; }
    var pal = isDark() ? WHO_COLORS_DARK : WHO_COLORS;
    return pal[h % pal.length];
  }

  // A message made only of 1-3 emoji is shown large, with no bubble.
  var EMOJI_ONLY = /^(?:\p{Extended_Pictographic}|\p{Emoji_Modifier}|\p{Regional_Indicator}|‍|️|⃣|\s)+$/u;
  function isBigEmoji(text) {
    var t = (text || "").trim();
    if (!t || t.length > 24 || !EMOJI_ONLY.test(t)) { return false; }
    var pict = (t.match(/\p{Extended_Pictographic}/gu) || []).length;
    var flags = Math.floor((t.match(/\p{Regional_Indicator}/gu) || []).length / 2);
    var n = pict + flags;
    return n >= 1 && n <= 3;
  }

  // ---- conversation list ---------------------------------------------------------------------------------------
  // Unread/reaction marks the phone may not report (a reaction does not always flip its unread flag) are also kept
  // here from live events, until that thread is opened.
  var liveUnread = {}, liveReact = {}, reactSig = {};
  // The phone's unread flag stays set until the phone itself marks the thread read, so remember locally how far each
  // thread has been looked at here (last-message time) and ignore the phone's flag up to that point.
  var seen = {};
  try { seen = JSON.parse(localStorage.getItem("gmsg.seen") || "{}") || {}; } catch (e) { seen = {}; }
  function markSeen(c) {
    if (!c || !c.last_ms || (seen[c.id] || 0) >= c.last_ms) { return; }
    seen[c.id] = c.last_ms;
    try { localStorage.setItem("gmsg.seen", JSON.stringify(seen)); } catch (e) { /* storage is optional */ }
  }
  function isUnread(c) { return !!((c.unread && c.last_ms > (seen[c.id] || 0)) || liveUnread[c.id]); }
  function reactOf(c) { return liveReact[c.id] || c.react || ""; }
  function updateTitle() {
    var n = convs.filter(isUnread).length;
    document.title = (n ? "(" + n + ") " : "") + "Messages";
    var fav = document.getElementById("favicon"), want = n ? "/favicon-unread.png" : "/favicon.png";
    if (fav && fav.getAttribute("href") !== want) { fav.setAttribute("href", want); } // red dot while anything is unread
  }

  function renderConvs() {
    convsEl.textContent = "";
    updateTitle();
    if (current) { markSeen(convs.find(function (x) { return x.id === current.id; })); } // open thread = looked at
    convs.forEach(function (c) {
      var unread = isUnread(c), react = reactOf(c);
      var li = el("li", (unread ? "unread " : "") + (react ? "has-react " : "") + (current && current.id === c.id ? "active" : ""));
      li.appendChild(c.group && c.members && c.members.length ? groupAvatar(c.members) : avatar(c.name, false, c.avatar));
      var body = el("div", "body"), top = el("div", "top");
      top.appendChild(el("span", "name", c.name || "(unknown)"));
      top.appendChild(el("span", "when", listTime(c.last_ms)));
      body.appendChild(top);
      if (typing[c.id]) { body.appendChild(el("div", "preview typing-now", "typing…")); }
      else { body.appendChild(el("div", "preview", (react ? react + " " : "") + (c.preview || ""))); }
      li.appendChild(body);
      if (unread && react) { li.appendChild(el("span", "badge", react)); }
      li.title = unread ? (react ? "New reaction" : "Unread") : "";
      li.tabIndex = 0; li.setAttribute("role", "button"); if (current && current.id === c.id) { li.setAttribute("aria-current", "true"); }
      li.addEventListener("click", function () { openConv(c); });
      li.addEventListener("keydown", function (ev) { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); openConv(c); } });
      convsEl.appendChild(li);
    });
  }

  function loadConvs() {
    return api("/api/conversations?n=40").then(function (b) {
      convs = b.conversations || [];
      renderConvs();
      setStatus("connected", "ok");
    }).catch(function (e) { setStatus("error", "bad"); showErr(e.message); });
  }

  // ---- thread --------------------------------------------------------------------------------------------------
  function reactionsNode(list, m) {
    var box = el("div", "reactions");
    list.forEach(function (r) {
      var chip = el("span", "chip" + (r.mine ? " mine" : ""));
      chip.setAttribute("role", "button");
      chip.tabIndex = 0;
      var who = (r.by && r.by.length ? r.by.join(", ") : "") + (r.mine ? "\nClick to remove" : "\nClick to add " + r.emoji);
      chip.setAttribute("data-who", who.trim());
      chip.setAttribute("aria-label", r.emoji + " " + who.replace("\n", ". "));
      chip.appendChild(document.createTextNode(r.emoji));
      if (r.count > 1) { chip.appendChild(el("span", "n", String(r.count))); }
      var act = function (ev) { ev.stopPropagation(); react(m, r.emoji); };
      chip.addEventListener("click", act);
      chip.addEventListener("keydown", function (ev) { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); act(ev); } });
      box.appendChild(chip);
    });
    return box;
  }

  // ---- links, previews and attachments ------------------------------------------------------------------------
  var URL_RE = /https?:\/\/[^\s<>"']+/g;
  function trimURL(u) { // strip trailing punctuation with a loop: a regex on a long run of dots is quadratic
    var end = u.length;
    while (end > 0 && ".,;:!?)]}".indexOf(u.charAt(end - 1)) >= 0) { end--; }
    return u.slice(0, end);
  }
  function firstURL(text) { var m = (text || "").match(URL_RE); return m ? trimURL(m[0]) : ""; }
  function linkified(text) {
    var frag = document.createDocumentFragment(), last = 0, m;
    URL_RE.lastIndex = 0;
    while ((m = URL_RE.exec(text)) !== null) {
      var u = trimURL(m[0]);
      if (m.index > last) { frag.appendChild(document.createTextNode(text.slice(last, m.index))); }
      var a = el("a", "lnk", u);
      a.href = u; a.target = "_blank"; a.rel = "noopener noreferrer"; a.referrerPolicy = "no-referrer";
      a.addEventListener("click", function (ev) { ev.stopPropagation(); });
      frag.appendChild(a);
      last = m.index + u.length;
      URL_RE.lastIndex = last;
    }
    if (last < text.length) { frag.appendChild(document.createTextNode(text.slice(last))); }
    return frag;
  }

  var blobs = {}; // url -> Promise<object URL or null>; kept for the session so re-renders are instant
  function blobURL(path) {
    if (!blobs[path]) {
      blobs[path] = fetch(path, { headers: { "X-Gmsg-Token": token } })
        .then(function (r) { return r.ok ? r.blob() : null; })
        .then(function (b) { return b && b.size ? URL.createObjectURL(b) : null; })
        .catch(function () { return null; });
    }
    return blobs[path];
  }
  // v= keeps the cached preview blob apart from the full-size one once the phone has delivered it.
  function mediaPath(m, md, i, thumb) { return "/api/media?m=" + encodeURIComponent(m.id) + "&i=" + i + (thumb ? "&t=1" : "") + "&v=" + (md.full ? "f" : "p"); }

  // Some MMS arrive with only a tiny preview; the phone must be asked for the real file, and answers with a message
  // update (handled like any new message). Asked once per attachment per minute; a reload is the fallback if the
  // update is missed.
  var fullAsked = {}, reloadTimers = [];
  // One set of follow-up reloads however many attachments were asked for (they used to stack per attachment).
  function reloadSoon() {
    reloadTimers.forEach(clearTimeout);
    reloadTimers = [5000, 15000, 40000].map(function (ms) { return setTimeout(loadThread, ms); });
  }
  function requestFull(m, i) {
    var k = m.id + "#" + i, now = Date.now();
    if (fullAsked[k] && now - fullAsked[k] < 60000) { return Promise.resolve(true); }
    fullAsked[k] = now;
    return api("/api/fullsize", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ message_id: m.id, index: i }) })
      .then(function () { reloadSoon(); return true; })
      .catch(function () { delete fullAsked[k]; return false; });
  }
  function pendingPill(box, m, i, auto) {
    var pill = el("button", "pill", "Fetching full size…");
    pill.type = "button";
    function go() {
      pill.disabled = true; pill.textContent = "Fetching full size…";
      requestFull(m, i).then(function (ok) {
        if (!ok) { pill.disabled = false; pill.textContent = "Load full size"; return; }
        // If the phone never delivers it (it often does not for a message it holds only a stub of), say so.
        setTimeout(function () {
          if (pill.isConnected) { pill.disabled = false; pill.textContent = "Preview only · retry"; }
        }, 45000);
      });
    }
    pill.addEventListener("click", function (ev) { ev.stopPropagation(); delete fullAsked[m.id + "#" + i]; go(); });
    box.appendChild(pill);
    if (auto) { go(); } else { pill.textContent = "Load full size"; }
  }
  function fmtSize(n) {
    if (!n) { return ""; }
    return n >= 1048576 ? (n / 1048576).toFixed(1) + " MB" : Math.max(1, Math.round(n / 1024)) + " KB";
  }

  var visObs = ("IntersectionObserver" in window) ? new IntersectionObserver(function (es) {
    es.forEach(function (e) { if (e.isIntersecting) { visObs.unobserve(e.target); e.target._load && e.target._load(); } });
  }, { root: msgsEl, rootMargin: "300px" }) : null;
  function whenVisible(node, fn) { node._load = fn; if (visObs) { visObs.observe(node); } else { fn(); } }

  var lightbox = null;
  function closeLightbox() { if (lightbox) { lightbox.remove(); lightbox = null; } }
  function openLightbox(child) {
    closeLightbox();
    lightbox = el("div", "lightbox");
    lightbox.appendChild(child);
    lightbox.addEventListener("click", function (ev) { if (ev.target === lightbox) { closeLightbox(); } });
    document.body.appendChild(lightbox);
  }

  function shape(box, md) {
    if (md.w > 0 && md.h > 0) { box.style.aspectRatio = md.w + " / " + md.h; }
  }

  function mediaNode(m, md, i) {
    var box = el("div", "media " + md.kind);
    if (md.kind === "image") {
      shape(box, md);
      box.classList.add("loading");
      whenVisible(box, function () {
        blobURL(mediaPath(m, md, i, false)).then(function (url) {
          box.classList.remove("loading");
          if (!url) { box.classList.add("broken"); box.textContent = "Image unavailable"; return; }
          var img = document.createElement("img");
          img.alt = md.name || "picture"; img.decoding = "async";
          img.addEventListener("click", function () {
            var big = document.createElement("img"); big.src = url; big.alt = img.alt; openLightbox(big);
          });
          box.textContent = ""; box.appendChild(img); img.src = url;
          if (!md.full) { box.classList.add("preview-only"); pendingPill(box, m, i, true); }
        });
      });
    } else if (md.kind === "video") {
      shape(box, md);
      box.classList.add("loading");
      var play = el("button", "play", "▶");
      play.type = "button"; play.setAttribute("aria-label", "Play video");
      var sz = el("span", "size", fmtSize(md.size));
      function mount(autoplay) {
        if (!md.full) {
          play.disabled = true; play.textContent = "…"; sz.textContent = "fetching from phone…";
          requestFull(m, i).then(function (ok) { if (!ok) { play.disabled = false; play.textContent = "▶"; sz.textContent = "phone did not respond"; } });
          return;
        }
        play.disabled = true; play.textContent = "…";
        blobURL(mediaPath(m, md, i, false)).then(function (url) {
          if (!url) { play.disabled = false; play.textContent = "▶"; sz.textContent = "unavailable"; return; }
          var v = document.createElement("video");
          v.controls = true; v.preload = "metadata"; v.playsInline = true; v.src = url;
          box.textContent = ""; box.classList.remove("loading"); box.appendChild(v);
          if (autoplay) { v.play().catch(function () {}); }
        });
      }
      play.addEventListener("click", function () { mount(true); });
      box.appendChild(play); box.appendChild(sz);
      if (md.thumb) {
        whenVisible(box, function () {
          blobURL(mediaPath(m, md, i, true)).then(function (url) {
            if (!url || box.querySelector("video")) { return; }
            var img = document.createElement("img"); img.alt = ""; img.src = url; box.insertBefore(img, box.firstChild);
            box.classList.remove("loading");
          });
        });
      } else { box.classList.remove("loading"); box.classList.add("nothumb"); }
    } else if (md.kind === "audio") {
      var ab = el("button", "file", "🎵 " + (md.name || "Audio") + (md.size ? " · " + fmtSize(md.size) : ""));
      ab.type = "button";
      ab.addEventListener("click", function () {
        if (!md.full) { ab.textContent = "Fetching from phone…"; requestFull(m, i); return; }
        ab.disabled = true;
        blobURL(mediaPath(m, md, i, false)).then(function (url) {
          if (!url) { ab.disabled = false; ab.textContent = "Audio unavailable"; return; }
          var a = document.createElement("audio"); a.controls = true; a.src = url;
          box.textContent = ""; box.appendChild(a); a.play().catch(function () {});
        });
      });
      box.appendChild(ab);
    } else {
      var fb = el("button", "file", "📎 " + (md.name || "Attachment") + (md.size ? " · " + fmtSize(md.size) : ""));
      fb.type = "button";
      fb.addEventListener("click", function () {
        if (!md.full) { fb.textContent = "Fetching from phone…"; requestFull(m, i); return; }
        fb.disabled = true;
        blobURL(mediaPath(m, md, i, false)).then(function (url) {
          fb.disabled = false;
          if (!url) { fb.textContent = "Attachment unavailable"; return; }
          var a = document.createElement("a"); a.href = url; a.download = md.name || "attachment";
          document.body.appendChild(a); a.click(); a.remove();
        });
      });
      box.appendChild(fb);
    }
    return box;
  }

  var previewCache = {}; // url -> Promise<preview or null>
  function loadPreview(url) {
    if (!previewCache[url]) {
      previewCache[url] = api("/api/preview?u=" + encodeURIComponent(url)).catch(function () { return null; });
    }
    return previewCache[url];
  }
  function previewCard(p, imageOK) {
    var a = el("a", "card");
    a.href = p.url; a.target = "_blank"; a.rel = "noopener noreferrer"; a.referrerPolicy = "no-referrer";
    a.addEventListener("click", function (ev) { ev.stopPropagation(); });
    if (p.image && imageOK) {
      var th = el("div", "thumb");
      a.appendChild(th);
      whenVisible(th, function () {
        blobURL("/api/preview/image?u=" + encodeURIComponent(p.url)).then(function (u) {
          if (!u) { th.remove(); return; }
          var img = document.createElement("img"); img.alt = ""; img.src = u; th.appendChild(img);
        });
      });
    }
    var body = el("div", "cbody");
    if (p.site) { body.appendChild(el("div", "site", p.site)); }
    if (p.title) { body.appendChild(el("div", "ctitle", p.title)); }
    if (p.desc) { body.appendChild(el("div", "cdesc", p.desc)); }
    a.appendChild(body);
    return a;
  }
  function previewNode(url, given) {
    var slot = el("div", "preview-slot");
    // The phone made this preview itself: show it at once. Its image comes from the linked site, so it is only fetched
    // (through the server's guarded proxy) when automatic previews are on.
    if (given && sameOrigin(given.url, url)) { slot.appendChild(previewCard(given, !!cfg.auto_previews)); return slot; }
    function run() {
      slot.textContent = "";
      slot.appendChild(el("div", "pv-loading", "Loading preview…"));
      loadPreview(url).then(function (p) { slot.textContent = ""; if (p) { slot.appendChild(previewCard(p, true)); } });
    }
    if (cfg.auto_previews || previewCache[url]) { whenVisible(slot, run); }
    else {
      var b = el("button", "ghost pv-btn", "Preview link");
      b.type = "button"; b.title = "Fetches this page from your computer (the site will see your IP address)";
      b.addEventListener("click", function (ev) { ev.stopPropagation(); run(); });
      slot.appendChild(b);
    }
    return slot;
  }

  // The message a reply answers, shown above the reply. A native RCS reply names its target (reply_to). An iPhone's text-form
  // reply does not, so its target is the nearest earlier message from someone else: a best guess, marked as such.
  var quotes = {};
  function quoteText(t) {
    var s = (t.text || "").replace(/\s+/g, " ").trim();
    if (!s && t.media && t.media.length) { s = t.media[0].kind === "video" ? "Video" : t.media[0].kind === "audio" ? "Audio" : t.media[0].kind === "image" ? "Photo" : "Attachment"; }
    return s.length > 140 ? s.slice(0, 139) + "…" : s;
  }
  function attachQuotes() {
    quotes = {};
    thread.forEach(function (m, i) {
      if (!m.reply) { return; }
      var t = null, guess = false;
      if (m.reply_to) { t = thread.find(function (x) { return x.id === m.reply_to; }); }
      else {
        guess = true;
        for (var j = i - 1; j >= 0 && !t; j--) {
          var x = thread[j];
          if (x.system || x.tapback) { continue; }
          if (x.dir !== m.dir || (x.sender_id || "") !== (m.sender_id || "")) { t = x; }
        }
      }
      quotes[m.id] = t ? { id: t.id, who: t.dir === "out" ? "You" : (t.sender || "them"), text: quoteText(t), guess: guess } : { missing: true };
    });
  }
  function quoteNode(m) {
    var q = quotes[m.id], box = el("div", "reply-quote");
    if (!q) { return el("div", "reply-tag", "↩ Replied to a message"); }
    if (q.missing) { box.appendChild(el("div", "rq-who", "↩ Replied to an earlier message")); return box; }
    box.appendChild(el("div", "rq-who", "↩ Replied to " + (q.who === "You" ? "yourself" : q.who)));
    box.appendChild(el("div", "rq-text", q.text || "(no text)"));
    if (q.guess) { box.title = "iPhone replies don't say which message they answer: this is the most likely one"; }
    box.tabIndex = 0; box.setAttribute("role", "button");
    function jump() {
      var n = msgsEl.querySelector('[data-id="' + (window.CSS && CSS.escape ? CSS.escape(q.id) : q.id) + '"]');
      if (n) { n.scrollIntoView({ block: "center", behavior: "smooth" }); n.classList.add("flash"); setTimeout(function () { n.classList.remove("flash"); }, 1400); }
    }
    box.addEventListener("click", jump);
    box.addEventListener("keydown", function (ev) { if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); jump(); } });
    return box;
  }

  function bubble(m) {
    var media = m.media || [];
    var big = !media.length && isBigEmoji(m.text);
    var hasR = m.reactions && m.reactions.length;
    var d = el("div", "msg " + (m.dir === "out" ? "out" : "in") + (big ? " big" : "") + (hasR ? " has-reactions" : "") +
      (media.length ? " has-media" : "") + (media.length && !m.text ? " media-only" : "") + (/FAIL/.test(m.status || "") ? " failed" : "") + (m.tapback ? " tapback" : ""));
    d.dataset.id = m.id;
    if (m.reply) { d.appendChild(quoteNode(m)); }
    media.forEach(function (md, i) { d.appendChild(mediaNode(m, md, i)); });
    if (m.text || (!media.length && !m.reply)) {
      var t = el("div", "txt");
      // a text reaction whose message is not in this thread: still her message, in her place, but visibly a reaction
      t.appendChild(linkified(m.tapback ? m.text.replace(/[\u200a\u200b\u200c\u200d\u2009\u202f\ufeff]/g, "").replace(/“\s+/g, "“").replace(/\s+”/g, "”").trim() : (m.text || "(no text)")));
      d.appendChild(t);
    }
    var first = m.text && !m.tapback ? firstURL(m.text) : "";
    if (first) { d.appendChild(previewNode(first, m.link)); }
    d.appendChild(el("span", "time", clock(m.time_ms)));
    var rb = el("button", "react-btn", "☺");
    rb.type = "button"; rb.title = "React"; rb.setAttribute("aria-label", "React to this message");
    rb.addEventListener("click", function (ev) { ev.stopPropagation(); openPicker(m, rb); });
    d.appendChild(rb);
    if (hasR) { d.appendChild(reactionsNode(m.reactions, m)); }
    return d;
  }

  // Rebuilding every bubble on each update made pictures flash (new <img>, "loading" state, decode again). A bubble whose
  // message is unchanged is reused as-is, already-loaded media included.
  var bubbleNodes = {}, bubbleCount = 0;
  function cachedBubble(m) {
    var sig = JSON.stringify(m) + (quotes[m.id] ? JSON.stringify(quotes[m.id]) : ""), hit = bubbleNodes[m.id];
    if (hit && hit.sig === sig) { return hit.node; }
    if (!hit) {
      if (++bubbleCount > 800) { // evict what is not on screen; never the bubbles about to be reused
        var keepIds = {}; thread.forEach(function (x) { keepIds[x.id] = 1; });
        var next = {}; bubbleCount = 1;
        Object.keys(bubbleNodes).forEach(function (k) { if (keepIds[k]) { next[k] = bubbleNodes[k]; bubbleCount++; } });
        bubbleNodes = next;
      }
    }
    var node = bubble(m);
    bubbleNodes[m.id] = { sig: sig, node: node };
    return node;
  }

  // Scrolling rule: only the first paint of a thread (and your own send) moves the view. After that it stays put; at the
  // bottom you follow new messages, scrolled up you get a "N new" button instead.
  var loaded = {}; // conversation id -> its first fetch has finished
  var stickUntil = 0, openedStick = null, unseen = 0, jumpEl = null;
  function atBottom() { return msgsEl.scrollHeight - msgsEl.scrollTop - msgsEl.clientHeight < 80; }
  function updateJump() {
    if (!jumpEl) {
      jumpEl = el("button", "", "");
      jumpEl.id = "jump"; jumpEl.type = "button"; jumpEl.hidden = true;
      jumpEl.addEventListener("click", function () { msgsEl.scrollTop = msgsEl.scrollHeight; unseen = 0; updateJump(); });
      $("main").appendChild(jumpEl);
    }
    if (atBottom()) { unseen = 0; }
    jumpEl.hidden = !current || newMode || (unseen === 0 && atBottom()); // never over the New conversation view
    jumpEl.textContent = unseen > 0 ? "↓ " + unseen + " new message" + (unseen > 1 ? "s" : "") : "↓ Latest";
  }
  msgsEl.addEventListener("scroll", updateJump);

  // Phone notices (tombstones). "RCS chat with Sam" is shown as Google does: "Chat with Sam." (their "Details" link is
  // left out: it explains nothing useful).
  function noticeText(m) {
    var t = (m.text || "").replace(/[\u200a\u200b\u200c\u200d\u2009\u202f\ufeff]/g, "").trim();
    if (/^RCS chat with /i.test(t)) { t = "Chat with " + t.replace(/^RCS chat with /i, ""); }
    if (t && !/[.!?]$/.test(t)) { t += "."; }
    return t;
  }
  function noticeNode(m) {
    var box = el("div", "notice");
    box.appendChild(el("div", "notice-line", noticeText(m) || "Conversation updated."));
    return box;
  }

  function renderThread(stick) {
    stick = stick || Date.now() < stickUntil;
    closePicker();
    var nearBottom = msgsEl.scrollHeight - msgsEl.scrollTop - msgsEl.clientHeight < 80;
    var fromBottom = msgsEl.scrollHeight - msgsEl.scrollTop; // keeps a reader who scrolled up exactly where they were
    msgsEl.textContent = "";
    attachQuotes();
    if (!thread.length) {
      // "No messages" only once the first fetch for this thread has actually come back empty
      msgsEl.appendChild(el("div", "empty", newMode ? "No messages yet." : current ? (loaded[current.id] ? "No messages yet." : "Loading…") : "Pick a conversation on the left, or start a new one."));
      return;
    }
    if (current && moreOlder[current.id]) {
      var busy = !!loadingOlder[current.id];
      var older = el("button", "older", busy ? "Loading older messages…" : "Load older messages");
      older.type = "button"; older.disabled = busy;
      older.addEventListener("click", loadOlder);
      msgsEl.appendChild(older);
    }
    var group = null, last = null, lastT = 0, isGroupChat = !!(current && current.group);
    thread.forEach(function (m) {
      // a centred time stamp whenever there is a long pause or a new day (like Google's "3:47 PM"); notices count as events too
      if (m.time_ms && (!lastT || !sameDay(new Date(m.time_ms), new Date(lastT)) || (m.time_ms - lastT) > STAMP_GAP_MS)) {
        msgsEl.appendChild(el("div", "day", stampLabel(m.time_ms)));
        group = null;
      }
      if (m.time_ms) { lastT = m.time_ms; }
      if (m.system) { // "RCS chat with Sam", "X joined": a centred notice, not a message
        msgsEl.appendChild(noticeNode(m)); group = null;
        return;
      }
      var startNew = !group || !last || last.dir !== m.dir || last.sender !== m.sender || (m.time_ms - last.time_ms) > GROUP_GAP_MS;
      if (startNew) {
        group = el("div", "group " + (m.dir === "out" ? "out" : "in"));
        if (m.dir === "in") {
          group.classList.add("with-avatar");
          if (isGroupChat && m.sender) { // names only in groups; a 1:1 chat has just the one other person
            var who = el("div", "who", m.sender);
            who.style.color = whoColor(m.sender);
            group.appendChild(who);
          }
          // the sender's photo sits at the bottom of the run (CSS); in a 1:1 chat it is the chat's own contact photo
          group.appendChild(isGroupChat ? avatar(m.sender, false, m.sender_id) : avatar((current && current.name) || m.sender, false, m.sender_id || (current && current.avatar)));
        }
        msgsEl.appendChild(group);
      }
      group.appendChild(cachedBubble(m));
      last = m;
    });
    // the newest message you sent is highlighted and carries its time and delivery state
    Array.prototype.forEach.call(msgsEl.querySelectorAll(".msg.latest"), function (n) { n.classList.remove("latest"); });
    if (last && last.dir === "out" && group) {
      group.lastChild.classList.add("latest");
      var st = outStatus(last.status);
      group.appendChild(el("div", "stamp", clock(last.time_ms) + (st ? " · " + st : "")));
    }
    if (stick || nearBottom) { msgsEl.scrollTop = msgsEl.scrollHeight; }
    else { msgsEl.scrollTop = msgsEl.scrollHeight - fromBottom; }
    updateJump();
  }

  // ---- reactions -----------------------------------------------------------------------------------------------
  var QUICK = ["❤️", "👍", "👎", "😂", "😮", "😢", "😡", "🙏"];
  var picker = null;

  function myEmoji(m) {
    var r = (m.reactions || []).find(function (x) { return x.mine; });
    return r ? r.emoji : null;
  }

  // Optimistic local update, mirrored from what the phone will report back.
  function applyLocal(m, emoji, action) {
    var list = (m.reactions || []).map(function (r) { return { emoji: r.emoji, count: r.count, mine: r.mine, by: (r.by || []).slice() }; });
    function dropMine() {
      list = list.map(function (r) {
        if (r.mine) { r.mine = false; r.count -= 1; r.by = r.by.filter(function (n) { return n !== "You"; }); }
        return r;
      })
                 .filter(function (r) { return r.count > 0; });
    }
    if (action === "remove") { dropMine(); }
    else {
      dropMine();
      var hit = list.find(function (r) { return r.emoji === emoji; });
      if (hit) { hit.count += 1; hit.mine = true; hit.by.push("You"); } else { list.push({ emoji: emoji, count: 1, mine: true, by: ["You"] }); }
    }
    m.reactions = list;
  }

  function react(m, emoji) {
    if (!current) { return; }
    m = thread.find(function (x) { return x.id === m.id; }) || m; // a reused bubble may hold an older copy of the message
    var mine = myEmoji(m);
    var action = mine === emoji ? "remove" : (mine ? "switch" : "add");
    var before = JSON.stringify(m.reactions || []);
    showErr("");
    applyLocal(m, emoji, action);
    renderThread(false);
    api("/api/react", {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ conversation_id: current.id, message_id: m.id, emoji: emoji, action: action })
    }).then(function () { setTimeout(loadThread, 1500); })
      .catch(function (e) { m.reactions = JSON.parse(before); renderThread(false); showErr(e.message); });
  }

  function closePicker() { if (picker) { picker.remove(); picker = null; } }

  function openPicker(m, anchor) {
    closePicker();
    var mine = myEmoji(m);
    picker = el("div", "picker");
    picker.setAttribute("role", "menu");
    QUICK.forEach(function (e) {
      var b = el("button", "pick" + (mine === e ? " on" : ""), e);
      b.type = "button"; b.setAttribute("role", "menuitem"); b.setAttribute("aria-label", "React with " + e);
      b.addEventListener("click", function (ev) { ev.stopPropagation(); closePicker(); react(m, e); });
      picker.appendChild(b);
    });
    document.body.appendChild(picker);
    var r = anchor.getBoundingClientRect(), w = picker.offsetWidth, h = picker.offsetHeight;
    var left = Math.max(8, Math.min(window.innerWidth - w - 8, r.left + r.width / 2 - w / 2));
    var top = r.top - h - 6;
    if (top < 8) { top = r.bottom + 6; }
    picker.style.left = left + "px";
    picker.style.top = top + "px";
    picker.firstChild.focus();
  }
  document.addEventListener("click", closePicker);
  document.addEventListener("keydown", function (ev) { if (ev.key === "Escape") { closePicker(); closeLightbox(); } });
  msgsEl.addEventListener("scroll", closePicker);

  // Per-conversation message cache (stale-while-revalidate): opening a thread paints the cached messages at once and
  // refetches quietly behind them. Live events keep cached threads current; a dropped event stream empties the cache.
  var cache = {}, cacheOrder = [], CACHE_MAX = 30;
  function cacheSet(id, msgs) {
    if (!cache[id]) { cacheOrder.push(id); }
    cache[id] = msgs;
    while (cacheOrder.length > CACHE_MAX) { delete cache[cacheOrder.shift()]; }
  }
  function cacheDrop(id) { delete cache[id]; cacheOrder = cacheOrder.filter(function (x) { return x !== id; }); }
  function cacheClear() { cache = {}; cacheOrder = []; }
  function mergeInto(list, m) {
    var i = list.findIndex(function (x) { return x.id === m.id; });
    if (i >= 0) { list[i] = m; } else { list.push(m); list.sort(function (a, b) { return a.time_ms - b.time_ms; }); }
  }
  function sameThread(a, b) { return JSON.stringify(a) === JSON.stringify(b); }

  var liveDuringLoad = {}; // conversation id -> messages that arrived while its history was being fetched
  function upsertMsg(m) {
    var old = thread.find(function (x) { return x.id === m.id; }), isNew = !old, wasBottom = atBottom();
    if (old && old.reactions) { // a live update is an unfolded view: keep the text-style reactions folded onto it earlier
      var have = {};
      (m.reactions || []).forEach(function (r) { have[r.emoji] = true; });
      var keep = old.reactions.filter(function (r) { return r.text && !have[r.emoji]; });
      if (keep.length) { m = Object.assign({}, m, { reactions: (m.reactions || []).concat(keep) }); }
    }
    mergeInto(thread, m);
    if (current && liveDuringLoad[current.id]) { liveDuringLoad[current.id].push(m); }
    if (current) { cacheSet(current.id, thread.slice()); }
    if (isNew && !wasBottom && m.dir === "in") { unseen++; }
    renderThread(false);
  }

  // History is read from the phone newest-first. A thread opens with the latest 80 messages; reaching the top asks for
  // 100 more (the server re-reads and re-folds the whole window, so reactions meet their messages across the old edge).
  var wantN = {}, moreOlder = {}, loadingOlder = {}, loadSeq = {};
  function loadOlder() {
    if (!current || !moreOlder[current.id] || loadingOlder[current.id]) { return Promise.resolve(); }
    var id = current.id;
    loadingOlder[id] = true; wantN[id] = (wantN[id] || 80) + 100;
    renderThread(false);
    return loadThread().then(function () { loadingOlder[id] = false; if (current && current.id === id) { renderThread(false); } },
      function () { loadingOlder[id] = false; });
  }
  msgsEl.addEventListener("scroll", function () { if (msgsEl.scrollTop < 80) { loadOlder(); } });

  function loadThread() {
    if (!current) { return Promise.resolve(); }
    var id = current.id, seq = loadSeq[id] = (loadSeq[id] || 0) + 1;
    liveDuringLoad[id] = [];
    return api("/api/messages?n=" + (wantN[id] || 80) + "&c=" + encodeURIComponent(id)).then(function (b) {
      if (!current || current.id !== id || loadSeq[id] !== seq) { return; } // not this thread any more, or a newer load superseded this one
      moreOlder[id] = !!b.more && (wantN[id] || 80) < 1000; // the server never returns more than 1000: stop offering older history there
      var fresh = b.messages || [];
      (liveDuringLoad[id] || []).forEach(function (m) { // the reply was read before these arrived: keep them
        if (!fresh.some(function (x) { return x.id === m.id; })) { mergeInto(fresh, m); }
      });
      liveDuringLoad[id] = null;
      fresh.forEach(function (x) { reactSig[x.id] = sigOf(x); });
      var had = cache[id] !== undefined;
      var first = !loaded[id]; loaded[id] = true;
      var stick = openedStick === id; if (stick) { openedStick = null; }
      if (!stick && !atBottom()) {
        var known = {}, newest = 0;
        thread.forEach(function (x) { known[x.id] = 1; newest = Math.max(newest, x.time_ms || 0); });
        fresh.forEach(function (x) { if (!known[x.id] && x.dir === "in" && (x.time_ms || 0) > newest) { unseen++; } }); // older history is not "new"
      }
      cacheSet(id, fresh.slice());
      // already showing exactly this (the cached copy was current): leave the DOM, and the reader's scroll, alone
      if (had && sameThread(thread, fresh) && !(first && !thread.length)) { return; }
      thread = fresh;
      renderThread(stick);
    }).catch(function (e) { showErr(e.message); });
  }

  function setCompose(enabled) { textEl.disabled = !enabled; sendEl.disabled = !enabled; $("attach").disabled = !enabled; $("emoji-btn").disabled = !enabled; $("gif-btn").disabled = !enabled; if (!enabled && typeof closePanel === "function") { closePanel(); } }
  function setHead(name) { titleEl.textContent = name; } // Google's header is just the name (no photo)
  function setPlaceholder() { textEl.placeholder = current && current.type === "RCS" ? "RCS message" : "Text message"; }

  var drafts = {}; // conversation id -> text typed but not sent (so it never follows you into another thread)
  function openConv(c) {
    if (current && !newMode) { drafts[current.id] = textEl.value; }
    textEl.value = drafts[c.id] || ""; grow();
    delete liveUnread[c.id]; delete liveReact[c.id]; markSeen(c);
    leaveNewConv(); current = c; thread = cache[c.id] ? cache[c.id].slice() : []; showErr(""); clearStaged(); closePanel(); unseen = 0; openedStick = c.id; stickUntil = 0;
    setHead(c.name || "(unknown)");
    setPlaceholder();
    setCompose(true); renderConvs(); renderThread(true); loadThread(); showTyping(); textEl.focus();
  }

  // ---- "Start chat": pick a contact, a group chat, or type a number --------------------------------------------
  var newconvEl = $("newconv"), chipsEl = $("chips"), listEl = $("nc-list"), backEl = $("back");
  var recipients = [], groupMode = false, contactsData = null, contactsAt = 0, contactsLoading = false, prevConv = null;

  function sameOrigin(a, b) { // the phone's preview card must be for the very site named in the text, not a look-alike prefix
    try { var x = new URL(a), y = new URL(b); return x.origin === y.origin && (x.pathname === y.pathname || x.pathname.replace(/\/$/, "") === y.pathname.replace(/\/$/, "")); } catch (e) { return false; }
  }
  function digits(s) { return (s || "").replace(/\D/g, ""); }
  function looksLikeNumber(q) { return /^\+?[\d\s().-]{3,}$/.test(q) && digits(q).length >= 3; }
  // "+<digits>" as typed; 10 digits are taken as a US number and 11 starting with 1 as US with the country code. Anything
  // else without a "+" is ambiguous (a 7-digit local number would otherwise become a bogus country code), so it is refused.
  function normNumber(q) {
    var d = digits(q), plus = q.trim().charAt(0) === "+";
    if (plus && d.length >= 7) { return "+" + d; }
    if (d.length === 10 && /^[2-9]\d\d[2-9]/.test(d)) { return "+1" + d; } // a valid NANP number only: other 10-digit numbers need their +country
    if (d.length === 11 && d.charAt(0) === "1") { return "+" + d; }
    return "";
  }
  // Two numbers are the same person when their full international forms match; only when one side has no "+" (a locally
  // formatted number) are the last ten digits compared. +44 20 7946 0000 and +1 207 946 0000 must never collide.
  function sameNumber(a, b) {
    var x = digits(a), y = digits(b);
    if (!x || !y) { return false; }
    var xi = (a || "").trim().charAt(0) === "+", yi = (b || "").trim().charAt(0) === "+";
    if (xi && yi) { return x === y; }
    return x.slice(-10) === y.slice(-10);
  }
  function existingChat(number) {
    var hits = convs.filter(function (c) { return !c.group && c.number && sameNumber(c.number, number); });
    return hits.length === 1 ? hits[0] : null; // an ambiguous match opens nothing rather than the wrong chat
  }

  function enterNewConv() {
    if (current && !newMode) { drafts[current.id] = textEl.value; }
    textEl.value = ""; grow();
    prevConv = current;
    newMode = true; current = null; thread = []; showTyping(); clearStaged(); closePanel(); showErr("");
    recipients = []; groupMode = false; toEl.value = "";
    msgsEl.hidden = true; newconvEl.hidden = false; backEl.hidden = false;
    unseen = 0; updateJump();
    titleEl.textContent = "New conversation"; textEl.placeholder = "Text message";
    setCompose(true); renderConvs(); renderChips(); renderNewConv(); toEl.focus();
    if (!contactsData || Date.now() - contactsAt > 300000) { loadContacts(); }
  }
  function leaveNewConv() {
    if (!newMode && newconvEl.hidden) { return; }
    newMode = false; groupMode = false; recipients = []; toEl.value = "";
    newconvEl.hidden = true; msgsEl.hidden = false; backEl.hidden = true;
  }
  function loadContacts() {
    if (contactsLoading) { return; }
    contactsLoading = true;
    api("/api/contacts").then(function (d) { contactsData = d; contactsAt = Date.now(); }).catch(function (e) { showErr(e.message); })
      .then(function () { contactsLoading = false; if (newMode) { renderNewConv(); } });
  }
  backEl.addEventListener("click", function () {
    var back = prevConv;
    leaveNewConv();
    if (back) { openConv(back); } else { current = null; thread = []; titleEl.textContent = "Select a conversation"; setCompose(false); renderConvs(); renderThread(true); }
  });
  $("new").addEventListener("click", enterNewConv);

  function renderChips() {
    chipsEl.textContent = "";
    recipients.forEach(function (r, i) {
      var c = el("span", "chip-r"); c.appendChild(el("span", "", r.name || r.display || r.number));
      var x = el("button", "chip-x", "×"); x.type = "button"; x.setAttribute("aria-label", "Remove " + (r.name || r.number));
      x.addEventListener("click", function () { recipients.splice(i, 1); renderChips(); renderNewConv(); toEl.focus(); });
      c.appendChild(x); chipsEl.appendChild(c);
    });
    toEl.placeholder = recipients.length ? "" : "Type a name, phone number, or email";
    titleEl.textContent = groupMode ? "New group conversation" : "New conversation";
  }
  function addRecipient(r) {
    if (recipients.some(function (x) { return sameNumber(x.number, r.number); })) { return; }
    recipients.push(r); toEl.value = ""; renderChips(); renderNewConv();
  }
  function pickContact(c) {
    if (!groupMode && !recipients.length) {
      var chat = existingChat(c.number);
      if (chat) { leaveNewConv(); openConv(chat); return; }
    }
    var already = recipients.findIndex(function (x) { return sameNumber(x.number, c.number); });
    if (already >= 0) { recipients.splice(already, 1); toEl.value = ""; renderChips(); renderNewConv(); return; }
    addRecipient({ name: c.name, number: c.number, display: c.display });
    if (!groupMode) { textEl.focus(); }
  }
  toEl.addEventListener("input", renderNewConv);
  toEl.addEventListener("keydown", function (ev) {
    if (ev.key === "Backspace" && !toEl.value && recipients.length) { recipients.pop(); renderChips(); renderNewConv(); }
    else if (ev.key === "Enter" || ev.key === ",") {
      var q = toEl.value.trim();
      if (!q) { return; }
      ev.preventDefault();
      if (looksLikeNumber(q)) {
        if (!normNumber(q)) { showErr("Enter the full number with its area code, or start it with + and the country code."); return; }
        addRecipient({ name: "", number: normNumber(q), display: q }); textEl.focus(); return;
      }
      var hits = matchContacts(q);
      if (hits.length === 1) { pickContact(hits[0]); }
    }
  });

  function matchContacts(q) {
    var lq = q.toLowerCase(), dq = digits(q);
    return ((contactsData && contactsData.all) || []).filter(function (c) {
      return c.name.toLowerCase().indexOf(lq) >= 0 || (dq.length >= 3 && digits(c.number).indexOf(dq) >= 0);
    });
  }
  function highlighted(text, q) {
    var span = el("span", ""), i = q ? text.toLowerCase().indexOf(q.toLowerCase()) : -1;
    if (i < 0) { span.textContent = text; return span; }
    span.appendChild(document.createTextNode(text.slice(0, i)));
    span.appendChild(el("span", "hl", text.slice(i, i + q.length)));
    span.appendChild(document.createTextNode(text.slice(i + q.length)));
    return span;
  }
  function contactRow(c, q, showName) {
    var chosen = recipients.some(function (x) { return sameNumber(x.number, c.number); });
    var row = el("button", "nc-row" + (chosen ? " chosen" : "")); row.type = "button";
    row.appendChild(showName ? avatar(c.name, false, c.pid) : el("div", "avatar-space"));
    var body = el("div", "nc-body");
    if (showName) { var nm = el("div", "nc-name"); nm.appendChild(highlighted(c.name, q)); body.appendChild(nm); }
    body.appendChild(el("div", "nc-sub", c.display || c.number));
    row.appendChild(body);
    row.addEventListener("click", function () { pickContact(c); });
    return row;
  }
  // a contact with several numbers is listed once by name, with each number under it
  function contactGroups(list) {
    var out = [], byKey = {};
    list.forEach(function (c) {
      var k = c.id || (c.name + "|" + c.number);
      if (!byKey[k]) { byKey[k] = { first: c, rest: [] }; out.push(byKey[k]); } else { byKey[k].rest.push(c); }
    });
    return out;
  }
  function section(title) { return el("div", "nc-head", title); }

  function renderNewConv() {
    if (!newMode) { return; }
    var q = toEl.value.trim();
    listEl.textContent = "";
    if (!contactsData) { listEl.appendChild(el("div", "nc-note", contactsLoading ? "Loading contacts…" : "")); }
    if (!q) {
      if (!groupMode) {
        var g = el("button", "nc-row nc-group"); g.type = "button";
        var ic = el("div", "nc-icon"); ic.appendChild(groupIcon()); g.appendChild(ic);
        g.appendChild(el("div", "nc-name", "Start group conversation"));
        g.addEventListener("click", function () { groupMode = true; renderChips(); renderNewConv(); toEl.focus(); });
        listEl.appendChild(g);
      }
      if (contactsData) {
        if (contactsData.top.length) {
          listEl.appendChild(section("Top contacts"));
          contactGroups(contactsData.top).forEach(function (grp) { listEl.appendChild(contactRow(grp.first, "", true)); grp.rest.forEach(function (c) { listEl.appendChild(contactRow(c, "", false)); }); });
        }
        var letter = null;
        contactGroups(contactsData.all).forEach(function (grp) {
          var L = (grp.first.name.charAt(0) || "#").toUpperCase(); if (!/\p{L}/u.test(L)) { L = "#"; }
          if (L !== letter) { letter = L; listEl.appendChild(el("div", "nc-letter", L)); }
          listEl.appendChild(contactRow(grp.first, "", true));
          grp.rest.forEach(function (c) { listEl.appendChild(contactRow(c, "", false)); });
        });
      }
      return;
    }
    if (looksLikeNumber(q)) {
      var send = el("button", "nc-row"); send.type = "button";
      var ic2 = el("div", "nc-icon"); ic2.appendChild(personIcon()); send.appendChild(ic2);
      var b2 = el("div", "nc-body"); b2.appendChild(el("div", "nc-name", "Send to " + q)); send.appendChild(b2);
      send.addEventListener("click", function () {
        if (!normNumber(q)) { showErr("Enter the full number with its area code, or start it with + and the country code."); return; }
        addRecipient({ name: "", number: normNumber(q), display: q }); textEl.focus();
      });
      listEl.appendChild(send);
    }
    var hits = matchContacts(q);
    contactGroups(hits).forEach(function (grp) { listEl.appendChild(contactRow(grp.first, q, true)); grp.rest.forEach(function (c) { listEl.appendChild(contactRow(c, q, false)); }); });
    var chats = convs.filter(function (c) { return c.group && (c.name || "").toLowerCase().indexOf(q.toLowerCase()) >= 0; }).slice(0, 8);
    if (chats.length) {
      listEl.appendChild(section("Group chats"));
      chats.forEach(function (c) {
        var row = el("button", "nc-row"); row.type = "button";
        row.appendChild(c.members && c.members.length ? groupAvatar(c.members) : avatar(c.name, false));
        var body = el("div", "nc-body"), nm = el("div", "nc-name"); nm.appendChild(highlighted(c.name || "(group)", q));
        body.appendChild(nm); body.appendChild(el("div", "nc-sub", c.preview || ""));
        row.appendChild(body);
        row.addEventListener("click", function () { leaveNewConv(); openConv(c); });
        listEl.appendChild(row);
      });
    }
    if (!hits.length && !chats.length && !looksLikeNumber(q)) { listEl.appendChild(el("div", "nc-note", contactsData ? "No contacts match." : "")); }
  }
  function groupIcon() {
    var ns = "http://www.w3.org/2000/svg", svg = document.createElementNS(ns, "svg"), p = document.createElementNS(ns, "path");
    svg.setAttribute("viewBox", "0 0 24 24"); svg.setAttribute("aria-hidden", "true"); svg.setAttribute("width", "24"); svg.setAttribute("height", "24");
    p.setAttribute("fill", "currentColor");
    p.setAttribute("d", "M15 12a4 4 0 1 0 0-8 4 4 0 0 0 0 8zM6 10V7H4v3H1v2h3v3h2v-3h3v-2H6zm9 4c-2.7 0-8 1.3-8 4v2h16v-2c0-2.7-5.3-4-8-4z");
    svg.appendChild(p);
    return svg;
  }


  function scheduleRefresh() {
    clearTimeout(refreshTimer);
    refreshTimer = setTimeout(loadConvs, 800);
  }

  function grow() {
    textEl.style.height = "auto";
    textEl.style.height = Math.min(textEl.scrollHeight, 140) + "px";
  }
  textEl.addEventListener("input", grow);

  // ---- attachments: staged in a tray, sent as one multipart upload ---------------------------------------------
  var MAX_FILES = 10, MAX_FILE = 100 * 1048576;
  var OK_EXT = /\.(jpe?g|png|gif|webp|bmp|heic|heif|mp4|m4v|mov|webm|3gp|3g2|mkv|mp3|m4a|aac|amr|ogg|oga|wav|pdf|txt|vcf|ics|docx?|pptx?|xlsx?|zip)$/i;
  var staged = [], trayEl = $("tray"), fileEl = $("file"), attachEl = $("attach");
  fileEl.accept = "image/*,video/*,audio/*,.pdf,.txt,.vcf,.ics,.doc,.docx,.ppt,.pptx,.xls,.xlsx,.zip,.heic,.heif";

  function renderTray() {
    trayEl.textContent = "";
    trayEl.hidden = !staged.length;
    staged.forEach(function (s, i) {
      var chip = el("div", "tray-item");
      var t = s.file.type || "";
      if (/^image\//.test(t) && t !== "image/heic") {
        var im = document.createElement("img"); im.alt = ""; im.src = s.url; chip.appendChild(im);
      } else if (/^video\//.test(t)) {
        var v = document.createElement("video"); v.muted = true; v.preload = "metadata"; v.src = s.url + "#t=0.1"; chip.appendChild(v);
      } else {
        chip.appendChild(el("div", "file-ico", "📄"));
      }
      var nm = el("div", "tray-name", s.file.name); nm.title = s.file.name + " · " + fmtSize(s.file.size); chip.appendChild(nm);
      var x = el("button", "tray-x", "×"); x.type = "button"; x.setAttribute("aria-label", "Remove " + s.file.name);
      x.addEventListener("click", function () { if (sending) { return; } URL.revokeObjectURL(s.url); staged.splice(i, 1); renderTray(); });
      chip.appendChild(x);
      trayEl.appendChild(chip);
    });
  }
  function clearStaged() { staged.forEach(function (s) { URL.revokeObjectURL(s.url); }); staged = []; renderTray(); }
  function addFiles(list) {
    var problems = [];
    Array.prototype.forEach.call(list || [], function (f) {
      if (staged.length >= MAX_FILES) { problems.push("at most " + MAX_FILES + " files per message"); return; }
      if (!OK_EXT.test(f.name || "")) { problems.push((f.name || "file") + ": that file type can't be sent"); return; }
      if (f.size > MAX_FILE) { problems.push(f.name + " is larger than 100 MB"); return; }
      if (!f.size) { problems.push(f.name + " is empty"); return; }
      if (staged.some(function (s) { return s.file.name === f.name && s.file.size === f.size && s.file.lastModified === f.lastModified; })) { return; }
      staged.push({ file: f, url: URL.createObjectURL(f) });
    });
    showErr(problems.length ? Array.from(new Set(problems)).join("; ") : "");
    renderTray();
  }
  attachEl.addEventListener("click", function () { fileEl.click(); });
  fileEl.addEventListener("change", function () { addFiles(fileEl.files); fileEl.value = ""; });
  textEl.addEventListener("paste", function (ev) {
    var files = ev.clipboardData && ev.clipboardData.files;
    if (files && files.length) { ev.preventDefault(); addFiles(files); }
  });
  var mainEl = $("main"), dragDepth = 0;
  function hasFiles(ev) { return ev.dataTransfer && Array.prototype.indexOf.call(ev.dataTransfer.types || [], "Files") >= 0; }
  mainEl.addEventListener("dragenter", function (ev) { if (hasFiles(ev) && !textEl.disabled) { ev.preventDefault(); dragDepth++; mainEl.classList.add("drop"); } });
  mainEl.addEventListener("dragover", function (ev) { if (hasFiles(ev)) { ev.preventDefault(); } });
  mainEl.addEventListener("dragleave", function () { dragDepth = Math.max(0, dragDepth - 1); if (!dragDepth) { mainEl.classList.remove("drop"); } });
  mainEl.addEventListener("drop", function (ev) {
    if (!hasFiles(ev)) { return; }
    ev.preventDefault(); dragDepth = 0; mainEl.classList.remove("drop");
    if (!textEl.disabled) { addFiles(ev.dataTransfer.files); }
  });
  // a file dropped anywhere else must not navigate the page away
  window.addEventListener("dragover", function (ev) { if (hasFiles(ev)) { ev.preventDefault(); } });
  window.addEventListener("drop", function (ev) { if (hasFiles(ev)) { ev.preventDefault(); } });

  // ---- Options menu (the three dots): settings. First setting: dark mode ------------------------------------------
  var optsEl = $("opts"), menuEl = $("menu");
  function savedTheme() { try { var t = localStorage.getItem("gmsg.theme"); return t === "dark" || t === "light" ? t : ""; } catch (e) { return ""; } }
  function systemDark() { return !!(window.matchMedia && matchMedia("(prefers-color-scheme: dark)").matches); }
  function isDark() { var t = savedTheme(); return t ? t === "dark" : systemDark(); }
  function setTheme(t) { // "dark", "light", or "" to follow the system again
    try { if (t) { localStorage.setItem("gmsg.theme", t); } else { localStorage.removeItem("gmsg.theme"); } } catch (e) { /* optional */ }
    if (t) { document.documentElement.setAttribute("data-theme", t); } else { document.documentElement.removeAttribute("data-theme"); }
    renderThread(false); // sender-name colours depend on the theme
  }
  function closeMenu() { menuEl.hidden = true; optsEl.setAttribute("aria-expanded", "false"); }
  function buildMenu() {
    menuEl.textContent = "";
    var dark = el("button", "menu-item"); dark.type = "button"; dark.setAttribute("role", "menuitemcheckbox");
    dark.setAttribute("aria-checked", isDark() ? "true" : "false");
    dark.appendChild(el("span", "", "Dark mode")); dark.appendChild(el("span", "switch"));
    dark.addEventListener("click", function () { setTheme(isDark() ? "light" : "dark"); buildMenu(); dark2focus(); });
    menuEl.appendChild(dark);
    if (savedTheme()) {
      var sys = el("button", "menu-item"); sys.type = "button"; sys.setAttribute("role", "menuitem");
      sys.appendChild(el("span", "", "Use system setting"));
      sys.addEventListener("click", function () { setTheme(""); buildMenu(); dark2focus(); });
      menuEl.appendChild(sys);
    }
    menuEl.appendChild(el("div", "menu-sub", savedTheme() ? "Saved in this browser." : "Following your system setting."));
  }
  function dark2focus() { var f = menuEl.querySelector(".menu-item"); if (f) { f.focus(); } }
  optsEl.addEventListener("click", function (ev) {
    ev.stopPropagation();
    if (!menuEl.hidden) { closeMenu(); return; }
    buildMenu(); menuEl.hidden = false; optsEl.setAttribute("aria-expanded", "true"); dark2focus();
  });
  menuEl.addEventListener("click", function (ev) { ev.stopPropagation(); });
  document.addEventListener("click", closeMenu);
  document.addEventListener("keydown", function (ev) { if (ev.key === "Escape" && !menuEl.hidden) { closeMenu(); optsEl.focus(); } });

  // ---- emoji and GIF pickers (one panel above the composer) ----------------------------------------------------
  var panelEl = $("panel"), emojiBtn = $("emoji-btn"), gifBtn = $("gif-btn"), panelKind = "";
  var EMOJI = [
    ["😀", "Smileys", "😀😃😄😁😆😅🤣😂🙂🙃😉😊😇🥰😍🤩😘😗😚😙🥲😋😛😜🤪😝🤑🤗🤭🤫🤔🤐🤨😐😑😶😏😒🙄😬😌😔😪🤤😴😷🤒🤕🤢🤮🤧🥵🥶🥴😵🤯🤠🥳😎🤓🧐😕😟🙁😮😯😲😳🥺😦😧😨😰😥😢😭😱😖😣😞😓😩😫🥱😤😡😠🤬😈👿💀💩🤡👹👺👻👽👾🤖"],
    ["👋", "People", "👋🤚🖐✋🖖👌🤌🤏✌🤞🤟🤘🤙👈👉👆👇☝👍👎✊👊🤛🤜👏🙌👐🤲🤝🙏✍💅🤳💪🦾👂👃🧠👀👅👄🙋🙆🙅🤷🤦🙇💁🙎🙍👶🧒👦👧🧑👨👩🧓👴👵"],
    ["❤️", "Hearts & symbols", "❤🧡💛💚💙💜🖤🤍🤎💔💕💞💓💗💖💘💝✨🎉🎊🔥💯💥⭐🌟💫✅❌❓❗‼💤💢💬🗯💭🕳"],
    ["🐶", "Animals & nature", "🐶🐱🐭🐹🐰🦊🐻🐼🐨🐯🦁🐮🐷🐸🐵🙈🙉🙊🐔🐧🐦🐤🦆🦅🦉🦇🐺🐗🐴🦄🐝🐛🦋🐌🐞🐜🐢🐍🦎🐙🦑🦀🐠🐟🐬🐳🐋🦈🐊🐘🦒🐕🐈🐓🌵🌲🌳🌴🌱🌿🍀🍁🌸🌹🌻🌼"],
    ["🍔", "Food & drink", "🍏🍎🍐🍊🍋🍌🍉🍇🍓🫐🍒🍑🥭🍍🥥🥝🍅🥑🌽🥕🥔🍞🧀🍳🥓🍔🍟🍕🌭🥪🌮🌯🍝🍜🍲🍣🍤🍦🍩🍪🎂🍰🍫🍬🍭☕🍵🍺🍻🥂🍷🍸🍹🍾"],
    ["⚽", "Activities", "⚽🏀🏈⚾🎾🏐🏉🎱🏓🏸🥊🎯⛳🎣🎮🕹🎲🎸🎹🥁🎤🎧🎬🎨🎭🏆🥇🥈🥉"],
    ["🚗", "Travel & weather", "🚗🚕🚙🚌🚎🏎🚓🚑🚒🚚🚜🏍🚲✈🚀🛸🚁⛵🚢⚓🏠🏡🏢🏥🏫⛪🗽🗼🏖🏝🌋🏔⛺🌅🌃🌈☀🌤⛅🌧⛈❄☃🌊"],
    ["💡", "Objects", "⌚📱💻⌨🖥🖨📷📹🎥📞☎📺⏰💡🔦💰💳💎🔧🔨🔑🔒🔓📦📧📝📌📎✂📚🎁🎈🔔"]
  ];
  var seg = (window.Intl && Intl.Segmenter) ? new Intl.Segmenter(undefined, { granularity: "grapheme" }) : null;
  // single symbols that default to text style (❤ ✌ ☀ ...) get the emoji variation selector so they draw as emoji
  function asEmoji(g) { return /^\p{Emoji}$/u.test(g) && !/^\p{Emoji_Presentation}$/u.test(g) && !/^[0-9#*]$/.test(g) ? g + "\uFE0F" : g; }
  function graphemes(s) { return (seg ? Array.from(seg.segment(s), function (x) { return x.segment; }) : Array.from(s)).map(asEmoji); }
  var recents = [];
  try { recents = JSON.parse(localStorage.getItem("gmsg.recentEmoji") || "[]").filter(function (x) { return typeof x === "string"; }).slice(0, 24); } catch (e) { recents = []; }

  function closePanel() { clearTimeout(gifTimer); gifQuery = null; panelKind = ""; panelEl.hidden = true; panelEl.textContent = ""; emojiBtn.classList.remove("on"); gifBtn.classList.remove("on"); }
  function insertEmoji(e) {
    textEl.focus();
    var s = textEl.selectionStart == null ? textEl.value.length : textEl.selectionStart, t = textEl.selectionEnd == null ? s : textEl.selectionEnd;
    textEl.setRangeText(e, s, t, "end");
    textEl.dispatchEvent(new Event("input"));
    recents = [e].concat(recents.filter(function (x) { return x !== e; })).slice(0, 24);
    try { localStorage.setItem("gmsg.recentEmoji", JSON.stringify(recents)); } catch (err) { /* optional */ }
  }
  function openEmoji() {
    panelEl.textContent = ""; panelEl.className = "emoji-panel";
    var tabs = el("div", "ptabs"), grid = el("div", "egrid"), title = el("div", "ptitle");
    function show(i) {
      Array.prototype.forEach.call(tabs.children, function (b, k) { b.classList.toggle("on", k === i); });
      var list = i === 0 ? recents : graphemes(EMOJI[i - 1][2]);
      title.textContent = i === 0 ? "Recent" : EMOJI[i - 1][1];
      grid.textContent = "";
      if (!list.length) { grid.appendChild(el("div", "pnote", "Emoji you use show up here.")); }
      list.forEach(function (e) {
        var b = el("button", "emo", e); b.type = "button"; b.setAttribute("aria-label", e);
        b.addEventListener("click", function () { insertEmoji(e); });
        grid.appendChild(b);
      });
    }
    [["🕘", "Recent"]].concat(EMOJI.map(function (c) { return [c[0], c[1]]; })).forEach(function (c, i) {
      var b = el("button", "ptab", c[0]); b.type = "button"; b.title = c[1]; b.setAttribute("aria-label", c[1]);
      b.addEventListener("click", function () { show(i); });
      tabs.appendChild(b);
    });
    panelEl.appendChild(tabs); panelEl.appendChild(title); panelEl.appendChild(grid);
    show(recents.length ? 0 : 1);
  }

  var gifTimer = null, gifQuery = null, gifNext = "";
  function openGif() {
    panelEl.textContent = ""; panelEl.className = "gif-panel";
    var box = el("input", "gif-search"); box.type = "search"; box.placeholder = "Search GIFs"; box.setAttribute("aria-label", "Search GIFs");
    var grid = el("div", "ggrid"), note = el("div", "pnote"), more = el("button", "gif-more", "Load more"); more.type = "button"; more.hidden = true;
    var credit = el("div", "gif-credit", "Powered by GIPHY");
    panelEl.appendChild(box); panelEl.appendChild(grid); panelEl.appendChild(note); panelEl.appendChild(more); panelEl.appendChild(credit);
    function run(q, pos) {
      gifQuery = q;
      note.textContent = "Loading…"; more.hidden = true;
      if (!pos) { grid.textContent = ""; }
      api("/api/gifs?q=" + encodeURIComponent(q) + (pos ? "&pos=" + encodeURIComponent(pos) : "")).then(function (r) {
        if (gifQuery !== q || panelKind !== "gif") { return; }
        if (!r.configured) {
          note.textContent = "GIF search needs a free GIPHY API key (developers.giphy.com). In a terminal run:  gmsg set-giphy-key  (paste the key, then restart gmsg web).";
          credit.hidden = true; return;
        }
        gifNext = r.next || "";
        (r.results || []).forEach(function (g) { grid.appendChild(gifTile(g)); });
        note.textContent = (r.results || []).length || pos ? "" : "No GIFs found.";
        more.hidden = !gifNext;
      }).catch(function (e) { note.textContent = e.message; });
    }
    box.addEventListener("input", function () { clearTimeout(gifTimer); gifTimer = setTimeout(function () { run(box.value.trim()); }, 350); });
    more.addEventListener("click", function () { run(gifQuery || "", gifNext); });
    run("");
    box.focus();
  }
  function gifTile(g) {
    var b = el("button", "gtile"); b.type = "button"; b.title = g.desc || "GIF"; b.setAttribute("aria-label", g.desc || "GIF");
    // the tile's height comes from the picture's shape (the padding-bottom trick: aspect-ratio on a grid button let tiles overlap)
    if (g.w > 0 && g.h > 0) { b.style.height = "0"; b.style.paddingBottom = Math.min(250, g.h / g.w * 100) + "%"; b.style.minHeight = "0"; }
    else { b.style.height = "90px"; }
    blobURL("/api/gifimg?u=" + encodeURIComponent(g.preview)).then(function (url) {
      if (!url) { return; }
      var im = document.createElement("img"); im.alt = ""; im.src = url; b.appendChild(im);
    });
    b.addEventListener("click", function () {
      b.disabled = true;
      var cid = current ? current.id : null, nm = newMode; // the GIF belongs to the thread it was picked in
      fetch("/api/gifimg?full=1&u=" + encodeURIComponent(g.full), { headers: { "X-Gmsg-Token": token } })
        .then(function (r) { if (!r.ok) { throw new Error("could not get that GIF"); } return r.blob(); })
        .then(function (blob) {
          closePanel();
          if (nm ? !newMode : (!current || current.id !== cid)) { return; }
          addFiles([new File([blob], "giphy-" + String(g.id).replace(/[^A-Za-z0-9]/g, "") + ".gif", { type: "image/gif", lastModified: Date.now() })]);
        })
        .catch(function (e) { b.disabled = false; showErr(e.message); });
    });
    return b;
  }
  // The panel sits right above the composer pill with its right edge on the pill's right edge, which is where the emoji, GIF and
  // attach buttons are.
  function placePanel() {
    var pill = document.querySelector("#compose .pill"), main = $("main");
    if (!pill || !main) { return; }
    var p = pill.getBoundingClientRect(), m = main.getBoundingClientRect();
    panelEl.style.left = "auto";
    panelEl.style.right = Math.max(8, Math.round(m.right - p.right)) + "px";
    panelEl.style.bottom = Math.max(8, Math.round(m.bottom - p.top + 8)) + "px";
  }
  window.addEventListener("resize", function () { if (panelKind) { placePanel(); } });

  function togglePanel(kind) {
    if (panelKind === kind) { closePanel(); return; }
    closePanel();
    panelKind = kind; panelEl.hidden = false;
    placePanel();
    (kind === "emoji" ? emojiBtn : gifBtn).classList.add("on");
    if (kind === "emoji") { openEmoji(); } else { openGif(); }
  }
  emojiBtn.addEventListener("click", function (ev) { ev.stopPropagation(); togglePanel("emoji"); });
  gifBtn.addEventListener("click", function (ev) { ev.stopPropagation(); togglePanel("gif"); });
  panelEl.addEventListener("click", function (ev) { ev.stopPropagation(); });
  document.addEventListener("click", function () { if (panelKind) { closePanel(); } });
  document.addEventListener("keydown", function (ev) { if (ev.key === "Escape" && panelKind) { closePanel(); } });

  // Send. One send at a time (Enter twice must not send twice); everything the request needs is captured here, so a reply
  // that arrives after you moved to another thread, or kept typing, never touches the composer of the thread you are in now.
  var sending = false;
  function removeStaged(list) {
    list.forEach(function (s) {
      var i = staged.indexOf(s);
      if (i >= 0) { URL.revokeObjectURL(s.url); staged.splice(i, 1); }
    });
    renderTray();
  }
  $("compose").addEventListener("submit", function (ev) {
    ev.preventDefault();
    if (sending) { return; }
    var text = textEl.value.trim();
    if (!text && !staged.length) { return; }
    var wasNew = newMode, convId = current ? current.id : null, group = false, label = "";
    var sentStaged = staged.slice(), dest = {};
    if (wasNew) {
      var nums = recipients.map(function (r) { return r.number; });
      var pending = toEl.value.trim();
      if (pending && looksLikeNumber(pending)) {
        if (!normNumber(pending)) { showErr("Enter the full number with its area code, or start it with + and the country code."); return; }
        nums.push(normNumber(pending));
      }
      if (!nums.length) { showErr("Add at least one recipient first."); toEl.focus(); return; }
      if (groupMode && nums.length < 2) { showErr("A group needs at least two people."); return; }
      dest.number = nums.join(",");
      group = nums.length > 1;
      label = recipients.length ? recipients.map(function (x) { return x.name || x.display || x.number; }).join(", ") : dest.number;
    } else if (current) { dest.conversation_id = current.id; }
    else { return; }
    var body = Object.assign({ text: text }, dest);
    var inHere = function () { return wasNew ? newMode : !!(current && current.id === convId); };
    sending = true; sendEl.disabled = true; showErr("");
    var req;
    if (sentStaged.length) {
      var fd = new FormData();
      Object.keys(dest).forEach(function (k) { fd.append(k, dest[k]); });
      if (text) { fd.append("text", text); }
      sentStaged.forEach(function (s) { fd.append("file", s.file, s.file.name); });
      attachEl.disabled = true;
      sendEl.classList.add("busy");
      req = api("/api/send-media", { method: "POST", body: fd }); // the browser sets the multipart boundary
    } else {
      req = api("/api/send", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
    }
    req
      .then(function (r) {
        delete drafts[convId];
        if (inHere()) {
          if (textEl.value.trim() === text) { textEl.value = ""; grow(); } // keep anything typed since
          removeStaged(sentStaged);
          stickUntil = Date.now() + 5000; msgsEl.scrollTop = msgsEl.scrollHeight;
          if (wasNew) {
            leaveNewConv(); current = { id: r.conversation_id, name: label, group: group }; setHead(label); setPlaceholder();
            renderThread(true);
          }
        }
        setTimeout(loadThread, 1200); scheduleRefresh();
      })
      .catch(function (e) {
        var n = (e.body && e.body.sent) || 0; // an attachment send can fail part way: those already went out must not be sent again
        if (n > 0 && inHere()) {
          removeStaged(sentStaged.slice(0, n));
          if (textEl.value.trim() === text) { textEl.value = ""; grow(); } // the caption went with the first file
          showErr("Sent " + n + " of " + sentStaged.length + " attachments; the rest failed: " + e.message);
          setTimeout(loadThread, 1200); scheduleRefresh();
        } else { if (n > 0) { delete drafts[convId]; } showErr("Send to " + (label || "another chat") + " failed: " + e.message); }
      })
      .then(function () { sending = false; sendEl.disabled = textEl.disabled; sendEl.classList.remove("busy"); attachEl.disabled = textEl.disabled; });
  });

  textEl.addEventListener("keydown", function (ev) {
    if (ev.key === "Enter" && !ev.shiftKey && !ev.isComposing) { ev.preventDefault(); $("compose").requestSubmit(); }
  });

  // ---- live events: fetch + stream reader, because EventSource cannot send the token header ----------------------
  var resync = false;
  function listen() {
    fetch("/api/events", { headers: { "X-Gmsg-Token": token } }).then(function (r) {
      if (!r.ok || !r.body) { throw new Error("events HTTP " + r.status); }
      setStatus("live", "ok");
      if (resync) { resync = false; loadConvs(); loadThread(); } // whatever arrived while the stream was down
      var reader = r.body.getReader(), dec = new TextDecoder(), buf = "";
      function pump() {
        return reader.read().then(function (res) {
          if (res.done) { throw new Error("stream closed"); }
          buf += dec.decode(res.value, { stream: true });
          var i;
          while ((i = buf.indexOf("\n\n")) >= 0) {
            var chunk = buf.slice(0, i); buf = buf.slice(i + 2);
            var name = "message", data = "";
            chunk.split("\n").forEach(function (line) {
              if (line.indexOf("event: ") === 0) { name = line.slice(7); }
              else if (line.indexOf("data: ") === 0) { data += line.slice(6); }
            });
            if (data) {
              var obj = JSON.parse(data);
              if (name === "typing") { onTyping(obj); } else { onEvent(obj); }
            }
          }
          return pump();
        });
      }
      return pump();
    }).catch(function () {
      cacheClear(); resync = true; // events may have been missed while disconnected
      setStatus("reconnecting…", "bad");
      setTimeout(listen, 3000);
    });
  }

  function sigOf(m) { return (m.reactions || []).map(function (r) { return r.emoji + ":" + r.count + (r.mine ? "m" : ""); }).join("|"); }
  var TAP_VERB = { "Loved": "❤️", "Liked": "👍", "Disliked": "👎", "Laughed at": "😂", "Emphasized": "‼️", "Questioned": "❓" };
  function tapbackEmoji(text) { // the emoji of a text-style reaction: "Loved “…”", "Reacted 😂 to …", "😂 to “…”"
    var t = (text || "").replace(/[\u200a\u200b\u200c\u200d\u2009\u202f\ufeff]/g, "").replace(/^Replied to a message:\s*/, "").trim();
    var v = /^(Loved|Liked|Disliked|Laughed at|Emphasized|Questioned) /.exec(t);
    if (v) { return TAP_VERB[v[1]]; }
    var e = /\p{Extended_Pictographic}\uFE0F?|\u203C\uFE0F?/u.exec(t);
    return e ? e[0] : "";
  }
  function noteLive(m) {
    if (current && m.conversation_id === current.id) { reactSig[m.id] = sigOf(m); return; }
    var c = convs.find(function (x) { return x.id === m.conversation_id; });
    if (m.dir === "in") {
      liveUnread[m.conversation_id] = true;
      if (m.tapback) {
        liveReact[m.conversation_id] = tapbackEmoji(m.text) || (c && c.react) || "💬";
      } else { delete liveReact[m.conversation_id]; }
    } else {
      // Someone reacted to one of my messages: a changed reaction set on an outgoing message (or a first sighting of a
      // reacted message from the last week) in a thread that is not open.
      var others = (m.reactions || []).filter(function (r) { return r.count > (r.mine ? 1 : 0); });
      var old = reactSig[m.id], sig = sigOf(m);
      if (others.length && (old === undefined ? Date.now() - m.time_ms < 7 * 864e5 : old !== sig)) {
        liveUnread[m.conversation_id] = true;
        liveReact[m.conversation_id] = others[others.length - 1].emoji;
      }
    }
    reactSig[m.id] = sigOf(m);
  }

  // ---- "is typing" -----------------------------------------------------------------------------------------------
  var typing = {}; // conversation id -> { who, timer }
  var typingEl = $("typing"), typingText = $("typing-text");
  function typingLabel(id) {
    var t = typing[id];
    if (!t) { return ""; }
    var c = convs.find(function (x) { return x.id === id; });
    var who = t.who || (c && !c.group ? c.name : "") || "Someone";
    return who + " is typing…";
  }
  function showTyping() {
    var label = current ? typingLabel(current.id) : "";
    typingEl.hidden = !label;
    typingText.textContent = label;
    if (label && msgsEl.scrollHeight - msgsEl.scrollTop - msgsEl.clientHeight < 120) { msgsEl.scrollTop = msgsEl.scrollHeight; }
  }
  function clearTyping(id) { if (typing[id]) { clearTimeout(typing[id].timer); delete typing[id]; } }
  function onTyping(t) {
    clearTyping(t.conversation_id);
    if (t.typing) {
      // the phone sends "stopped" itself, but if that is lost, expire after 12 s
      typing[t.conversation_id] = { who: t.who, timer: setTimeout(function () { delete typing[t.conversation_id]; showTyping(); renderConvs(); }, 12000) };
    }
    showTyping(); renderConvs();
  }

  function onEvent(m) {
    if (m.dir === "in" && typing[m.conversation_id]) { clearTyping(m.conversation_id); showTyping(); }
    noteLive(m);
    if (current && m.conversation_id === current.id) {
      // A text-style reaction ("Loved “…”") has to be folded onto its target by the server, so reload the thread.
      if (m.tapback) { loadThread(); } else { upsertMsg(m); }
    } else if (cache[m.conversation_id]) {
      // keep other cached threads current; a tapback needs the server to fold it, so just refetch that one next time
      if (m.tapback) { cacheDrop(m.conversation_id); }
      else { mergeInto(cache[m.conversation_id], m); }
    }
    scheduleRefresh();
  }

  if (!token) {
    setStatus("no token", "bad");
    showErr("Open the full URL printed by `gmsg web` (it ends with #<token>).");
    return;
  }
  api("/api/config").then(function (c) { cfg = c || cfg; }).catch(function () {}).then(function () { return loadConvs(); }).then(listen);
})();
