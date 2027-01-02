"use strict";

// One server: console, players, plugins or mods, files, performance and settings.

// What each server kind calls its add-ons, matching addonKinds in addons.go.
const addonWord = { paper: "plugin", purpur: "plugin", fabric: "mod", quilt: "mod", neoforge: "mod", forge: "mod" };
const serverPath = id => "/servers/" + encodeURIComponent(id);
const cap = s => s[0].toUpperCase() + s.slice(1);

async function serverPage(id, tab, rest) {
  const me = visit;
  let first;
  try { first = (await api("GET", "/overview")).servers.find(s => s.id === id); } catch (e) { toast(e.message); return; }
  if (me !== visit) return;
  if (!first) { location.hash = "#/"; return; }

  const word = addonWord[first.kind];
  // Each tab with the function that draws it. The name in the address bar
  // only ever picks one of these by comparison.
  // Moderators get the console, players and graphs; the rest is for admins.
  const admin = atLeast("admin");
  const tabs = [["console", "Console", consoleTab], ["players", "Players", playersTab], admin && word && ["addons", cap(word) + "s", addonsTab],
    admin && ["files", "Files", filesTab], ["performance", "Performance", performanceTab], admin && ["settings", "Settings", settingsTab]].filter(Boolean);
  const page = tabs.find(t => t[0] === tab) || tabs[0];
  tab = page[0];

  const kind = h("p.hint"), state = h("p.state"), notice = h("p.notice", { role: "alert", hidden: true });
  const act = (path, label, cls, msg) => h("button" + cls, {
    onclick: async () => { toast(msg); try { await api("POST", serverPath(id) + "/" + path); } catch (e) { toast(e.message); } },
  }, label);
  const startB = act("start", "Start", ".primary", "Starting"), stopB = act("stop", "Stop", "", "Saving the world and stopping"),
    againB = act("restart", "Restart", "", "Saving the world and restarting");
  // The web map opens on the address this page was opened on, at its own port.
  const mapB = h("a.button", { target: "_blank", rel: "noopener", hidden: true }, "Map");
  const changed = h("p.changed", { hidden: true }, "Restart the server to use your changes.");
  const body = h("div.tabbody");

  shell(first.name, h("a.back", { href: "#/" }, "Back to servers"),
    h("div.serverhead", {}, h("div", {}, h("h1", {}, first.name), kind, state), h("div.actions", {}, mapB, startB, againB, stopB)),
    notice, changed,
    h("nav.tabs", { ariaLabel: "Server pages" }, tabs.map(([t, label]) => h("a", { href: "#/server/" + id + "/" + t, "aria-current": t === tab ? "page" : null }, label))),
    body);

  const onState = page[2](body, first, rest) || (() => {});

  poll((o, e) => {
    if (!o) { notice.hidden = false; setText(notice, e.message); return; }
    const s = o.servers.find(x => x.id === id);
    if (!s) { mayLeave = async () => true; location.hash = "#/"; return; }
    setText(kind, kinds[s.kind] + " " + s.version + ", " + s.build + (["alpha", "beta"].includes(s.channel) ? " (" + s.channel + ")" : ""));
    setText(state, stateText(s) + (s.status === "running" && s.players && s.players.names.length ? ": " + s.players.names.join(", ") : "") + (s.sleeping ? ". It wakes when someone joins." : ""));
    state.className = "state " + (s.sleeping ? "sleeping" : s.status);
    notice.hidden = !s.message;
    setText(notice, s.message || "");
    changed.hidden = !s.changed;
    startB.hidden = !["stopped", "crashed"].includes(s.status);
    setText(startB, s.sleeping ? "Wake" : "Start");
    // Stop on a sleeping server stops it answering too.
    stopB.hidden = !["running", "starting"].includes(s.status) && !s.sleeping;
    againB.hidden = s.status !== "running";
    mapB.hidden = !(s.map && s.mapReady && s.status === "running");
    if (s.map) mapB.href = "http://" + location.hostname + ":" + s.map.port + "/";
    onState(s, o.system);
  });
}

// ---- Console --------------------------------------------------------------

function consoleTab(body, server) {
  const id = server.id;
  const addr = h("code"), join = h("div.join", { hidden: true }, h("span", {}, "Players join at"), addr,
    h("button", { onclick: () => copyText(addr) }, "Copy"));
  // Bedrock asks for the address and the port in two boxes.
  const bedHost = h("code"), bedPort = h("code");
  const bedrock = h("div.join", { hidden: true }, h("span", {}, "Bedrock players add a server with address"), bedHost, h("span", {}, "and port"), bedPort);
  const outAddr = h("code"), outText = h("span"), outCopy = h("button", { onclick: () => copyText(outAddr) }, "Copy");
  const outside = h("div.join.outside", { hidden: true }, outText, outAddr, outCopy);
  const bedOutHost = h("code"), bedOutPort = h("code");
  const bedrockOut = h("div.join.outside", { hidden: true }, h("span", {}, "From outside your home, Bedrock players use address"), bedOutHost, h("span", {}, "and port"), bedOutPort);
  const log = h("div.log", { tabIndex: 0, role: "log", ariaLabel: "Server console" });
  const line = h("input", { ariaLabel: "Server command", autocomplete: "off", spellcheck: false, disabled: true });
  const send = h("button", { type: "submit", disabled: true }, "Send");
  const history = [];
  let at = 0;
  line.addEventListener("keydown", e => {
    if (e.key !== "ArrowUp" && e.key !== "ArrowDown") return;
    e.preventDefault();
    at = Math.min(history.length, Math.max(0, at + (e.key === "ArrowUp" ? -1 : 1)));
    line.value = history[at] || "";
  });
  body.append(join, bedrock, outside, bedrockOut, log, h("form.cmd", {
    onsubmit: async e => {
      e.preventDefault();
      const text = line.value.trim();
      if (!text) return;
      history.push(text);
      at = history.length;
      line.value = "";
      try { await api("POST", serverPath(id) + "/command", { line: text }); } catch (x) { toast(x.message); }
    },
  }, line, send));

  const addLine = t => {
    const c = t.startsWith("[BasaltOS]") ? "sys" : t.startsWith("> ") ? "you" : /[\s/]WARN\]?/.test(t) ? "warn" : /[\s/](ERROR|FATAL)\]?/.test(t) ? "err" : "";
    log.append(h(c ? "div." + c : "div", {}, t || " "));
    while (log.childElementCount > 1000) log.firstChild.remove();
  };
  const es = new EventSource("/api" + serverPath(id) + "/console");
  es.addEventListener("backlog", e => { log.replaceChildren(); JSON.parse(e.data).forEach(addLine); log.scrollTop = log.scrollHeight; });
  es.addEventListener("line", e => {
    const pinned = log.scrollHeight - log.scrollTop - log.clientHeight < 40;
    addLine(JSON.parse(e.data));
    if (pinned) log.scrollTop = log.scrollHeight;
  });
  const before = leave;
  leave = () => { es.close(); before(); };

  return s => {
    const up = s.status === "running";
    join.hidden = !up;
    setText(addr, joinAddress(s.port));
    bedrock.hidden = !up || !s.bedrock;
    setText(bedHost, joinHost());
    setText(bedPort, String(s.port));
    const n = internetText(s);
    outside.hidden = !up || !n;
    if (n) {
      setText(outText, n.address ? "Friends outside your home join at" : n.text);
      outside.title = n.notice || "";
      setText(outAddr, n.address || "");
      outAddr.hidden = outCopy.hidden = !n.address;
      outside.classList.toggle("problem", !n.address && !!s.internet.problem);
    }
    // Through the router Bedrock players use the same port; through the
    // relay, the port the relay gave this server.
    const outPort = s.relay ? s.internet?.bedrockPort : s.port;
    bedrockOut.hidden = !up || !s.bedrock || !n?.address || !outPort;
    if (n?.address) setText(bedOutHost, n.address.replace(/:\d+$/, ""));
    setText(bedOutPort, String(outPort || ""));
    line.disabled = send.disabled = !up;
    line.placeholder = up ? "Type a command, like: whitelist add Alex" : "Commands work once the server is running";
  };
}

// ---- Plugins and mods -----------------------------------------------------

function addonsTab(body, server) {
  const path = serverPath(server.id) + "/addons", word = addonWord[server.kind];
  const list = h("div"), results = h("div"), err = h("p.error", { role: "alert" });
  const pick = h("input", { type: "file", accept: ".jar", multiple: true, hidden: true });
  const query = h("input", { type: "search", placeholder: "Search " + word + "s, or leave empty for the most popular", ariaLabel: "Search " + word + "s" });

  // Updates come from a separate check, so the list shows at once and a
  // slow or unreachable Modrinth only leaves the update line waiting.
  const status = h("div.updates", { ariaLive: "polite" });
  let all = [], upd = null, updErr = "", checking = false;
  const andList = l => l.length > 1 ? l.slice(0, -1).join(", ") + " and " + l[l.length - 1] : l.join("");
  const plural = (n, one) => n + " " + (n === 1 ? one : one + "s");
  const nameOf = file => (all.find(a => a.file === file) || { name: file }).name;

  const update = (files, title, what) => confirmBox(title,
    "BasaltOS backs up the server first. Then it puts in " + what + " from Modrinth, with anything " + (files.length === 1 ? "it needs" : "they need") +
    ". To go back, restore that backup on the Backups page. A running server keeps the old " + (files.length === 1 ? "version" : "versions") + " until it restarts.",
    "Back up and update", false, async () => {
      // A failure partway leaves some updated, so the list is redrawn either way.
      let r;
      try { r = await api("POST", path + "/update", { files }); } catch (e) { load(); throw e; }
      const n = r.updated.length, extra = r.added.length;
      toast((n === 1 ? "Updated " + nameOf(files[0]) : "Updated " + plural(n, word)) +
        (extra ? ", and added " + plural(extra, word) + (n === 1 ? " it needs" : " they need") : "") + "." +
        (r.restart ? " Restart the server to use " + (n + extra === 1 ? "it" : "them") + "." : ""));
      load();
    });

  const check = async again => {
    checking = true;
    draw();
    try { upd = await api("GET", path + "/updates" + (again ? "?again=1" : "")); updErr = ""; } catch (e) { updErr = e.message; }
    checking = false;
    draw();
  };

  function draw() {
    const byFile = {};
    for (const u of (upd && upd.addons) || []) byFile[u.file] = u;
    const waiting = all.filter(a => byFile[a.file] && byFile[a.file].latest);
    const fromModrinth = all.some(a => byFile[a.file] && byFile[a.file].from === "modrinth");
    const again = h("button.small", { disabled: checking, onclick: () => check(true) }, "Check again");
    if (checking) status.replaceChildren(h("p.hint", {}, "Checking Modrinth for updates..."));
    else if (updErr) status.replaceChildren(h("p.hint", {}, updErr), again);
    else if (!upd || !all.length) status.replaceChildren();
    else {
      const when = Math.max(0, (Date.now() - upd.checked) / 1000);
      const ago = when < 60 ? "just now" : duration(when) + " ago";
      const line = waiting.length ? plural(waiting.length, "update") + " waiting." : fromModrinth ? "Everything from Modrinth is up to date." : "None of these came from Modrinth, so there are no updates to check.";
      status.replaceChildren(h("p", {}, h("b", {}, line), " ", h("span.hint", {}, "Checked " + ago + ".")),
        h("div.row", {}, waiting.length > 1 && h("button.small.primary", {
          onclick: () => update(waiting.map(a => a.file), "Update " + plural(waiting.length, word) + "?", "the newest versions of " + andList(waiting.map(a => a.name))),
        }, "Update all"), again));
    }

    const change = (a, action) => async () => {
      try { await api("POST", path + "/" + action, { file: a.file }); } catch (e) { toast(e.message); }
      load();
    };
    list.replaceChildren(!all.length ? h("p.empty", {}, "No " + word + "s yet. Find one below, or upload a .jar file.") : h("ul.rows", {}, all.map(a => {
      const u = byFile[a.file];
      return h("li", {},
        h("div.grow", {}, h("b", {}, a.name), " ", h("span.hint", {}, a.version), !a.enabled && h("span.off", {}, "Off"), h("div.hint", {}, a.file),
          u && u.latest && h("div.newer", {}, "Version " + u.latest + " is out for " + kinds[server.kind] + " " + server.version + "."),
          u && u.from === "other" && h("div.hint", {}, "Not from Modrinth, so it isn't checked for updates.")),
        u && u.latest && h("button.small.primary", { onclick: () => update([a.file], "Update " + a.name + "?", "version " + u.latest) }, "Update"),
        h("button.small", { onclick: change(a, a.enabled ? "disable" : "enable") }, a.enabled ? "Turn off" : "Turn on"),
        h("button.small.danger", {
          onclick: () => confirmBox("Delete " + a.name + "?", "Its .jar is deleted. Settings it saved stay in the server's files.", "Delete", false, async () => { await change(a, "delete")(); }),
        }, "Delete"));
    })));
  }

  const load = async () => {
    try { all = await api("GET", path); } catch (e) { setText(err, e.message); return; }
    draw();
    if (all.length) check(false);
  };

  const search = async () => {
    const q = query.value.trim();
    results.replaceChildren(h("p.hint", {}, "Searching..."));
    let hits;
    try { hits = await api("GET", path + "/search?q=" + encodeURIComponent(q)); } catch (e) { results.replaceChildren(h("p.error", {}, e.message)); return; }
    if (q !== query.value.trim()) return;
    if (!hits.length) { results.replaceChildren(h("p", {}, "Nothing on Modrinth matches that and works with " + kinds[server.kind] + " " + server.version + ".")); return; }
    results.replaceChildren(h("ul.rows", {}, hits.map(x => {
      const b = h("button.small", {
        disabled: x.installed,
        onclick: async () => {
          b.disabled = true;
          setText(b, "Installing");
          try {
            const r = await api("POST", path + "/install", { project: x.id });
            setText(b, "Installed");
            const extra = r.installed.length - 1;
            toast(x.title + " installed" + (extra ? ", with " + extra + (extra === 1 ? " other " + word + " it needs" : " other " + word + "s it needs") : ""));
            load();
          } catch (e) { toast(e.message); setText(b, "Install"); b.disabled = false; }
        },
      }, x.installed ? "Installed" : "Install");
      return h("li", {}, h("div.grow", {}, h("a", { href: "https://modrinth.com/project/" + encodeURIComponent(x.slug), target: "_blank", rel: "noopener" }, h("b", {}, x.title)), " ",
        h("span.hint", {}, "by " + x.author + ", " + x.downloads.toLocaleString() + " downloads"), h("div", {}, x.description)), b);
    })));
  };

  pick.addEventListener("change", async () => {
    for (const f of pick.files) {
      try { await upload("POST", path + "/upload?name=" + encodeURIComponent(f.name), f, () => {}); toast(f.name + " added"); }
      catch (e) { toast(e.message); break; }
    }
    pick.value = "";
    load();
  });

  body.append(h("div.listhead", {}, h("h2", {}, "Installed"), h("button", { onclick: () => pick.click() }, "Upload .jar"), pick), err, status, list,
    h("div.listhead", {}, h("h2", {}, "Find " + word + "s")),
    h("form.search", { onsubmit: e => { e.preventDefault(); search(); } }, query, h("button", { type: "submit" }, "Search")),
    h("p.hint", {}, "From Modrinth, limited to what works with " + kinds[server.kind] + " " + server.version + ". Anyone can publish there, and a " + word + " can change anything in this server's world, so prefer well-known ones."),
    results);
  load();
  search();
}

// ---- Players --------------------------------------------------------------

// playersTab edits the whitelist, operators and bans. A running server gets the
// commands an operator would type; a stopped one has its files changed.
function playersTab(body, server) {
  const path = serverPath(server.id) + "/players";
  const how = h("p.hint"), offline = h("p.notice", { hidden: true }), err = h("p.error", { role: "alert" });
  const online = h("div"), wl = h("div"), ops = h("div"), bans = h("div"), ipBans = h("div");
  const wlOn = h("input", { type: "checkbox" });
  let last = "", busy = false;

  const byName = list => [...list].sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: "base" }));
  const when = s => {
    const d = new Date(String(s).replace(/^(\S+) (\S+) ([+-]\d\d)(\d\d)$/, "$1T$2$3:$4"));
    return isNaN(d) ? s : d.toLocaleDateString([], { year: "numeric", month: "short", day: "numeric" });
  };

  // send makes one change; a failure is thrown for the caller to show.
  async function send(change, said) {
    if (busy) throw new Error("Wait a moment for the last change to finish.");
    busy = true;
    try { draw(await api("POST", path, change)); if (said) toast(said); }
    finally { busy = false; }
  }
  const tap = (change, said) => () => send(change, said).catch(e => toast(e.message));
  const rows = (list, empty, extra) => list.length ? h("ul.rows", {}, byName(list).map(p => h("li", {}, ...extra(p)))) : h("p.empty", {}, empty);

  function draw(v) {
    const text = JSON.stringify(v);
    if (text === last) return;
    last = text;
    const up = v.status === "running";
    setText(how, up ? "Changes apply straight away." : "The server isn't running, so changes are saved to its files and apply when it starts.");
    offline.hidden = !v.offline;
    wlOn.checked = v.whitelistOn;
    const more = v.onlineCount - v.online.length;
    online.replaceChildren(!up ? h("p.empty", {}, "Nobody can play while the server is stopped.")
      : !v.onlineCount ? h("p.empty", {}, "Nobody is playing right now.")
      : h("div", {}, rows(v.online.map(name => ({ name, ip: (v.relayAddrs || {})[name], since: (v.since || {})[name] })), "", p => [
        h("div.grow", {}, h("b", {}, p.name), p.since && h("span.hint", {}, " on since " + clock(p.since)),
          p.ip && h("span.hint", {}, " through BasaltOS Relay from " + p.ip)),
        h("button.small", { onclick: tap({ action: "kick", name: p.name }, p.name + " was removed from the game") }, "Remove from game"),
        h("button.small.danger", {
          onclick: () => confirmBox("Ban " + p.name + "?", "They're removed from the game and can't join again until you unban them.", "Ban", false,
            () => send({ action: "ban", name: p.name }, p.name + " is banned")),
        }, "Ban"),
        p.ip && h("button.small.danger", {
          onclick: () => confirmBox("Ban the address " + p.ip + "?", "Nobody can join from " + p.ip + " until you unban it, under any name. " +
            "Others in the same home or on the same phone network may share it.", "Ban address", false,
            () => send({ action: "ban-ip", name: p.name }, p.ip + " is banned")),
        }, "Ban address"),
      ]), more > 0 && h("p.hint", {}, "And " + more + " more. The game only lists some of the names.")));
    wl.replaceChildren(rows(v.whitelist, v.whitelistOn ? "Nobody is on the whitelist, so nobody can join. Add players below." : "Nobody is on the whitelist yet.", p => [
      h("div.grow", {}, h("b", {}, p.name)),
      h("button.small", { onclick: tap({ action: "whitelist-remove", name: p.name }, p.name + " was taken off the whitelist") }, "Remove"),
    ]));
    ops.replaceChildren(rows(v.ops, "No operators yet.", p => [
      h("div.grow", {}, h("b", {}, p.name)),
      h("button.small", { onclick: tap({ action: "deop", name: p.name }, p.name + " is no longer an operator") }, "Remove"),
    ]));
    bans.replaceChildren(rows(v.banned, "Nobody is banned.", p => [
      h("div.grow", {}, h("b", {}, p.name), p.since && h("span.hint", {}, " since " + when(p.since)), p.reason && h("div.hint", {}, p.reason)),
      h("button.small", { onclick: tap({ action: "pardon", name: p.name }, p.name + " is unbanned") }, "Unban"),
    ]));
    const own = ip => ip === "::1" || /^127\./.test(ip);
    ipBans.replaceChildren(v.bannedIPs.length ? h("ul.rows", {}, v.bannedIPs.map(p => h("li", {},
      h("div.grow", {}, h("b", {}, p.ip), p.since && h("span.hint", {}, " since " + when(p.since)), p.reason && h("div.hint", {}, p.reason),
        own(p.ip) && h("div.error", {}, "This is this machine's own address. Everyone who joins through BasaltOS Relay or from Bedrock comes from it, so none of them can join. Unban it.")),
      h("button.small", { onclick: tap({ action: "pardon-ip", name: p.ip }, p.ip + " is unbanned") }, "Unban"),
    ))) : h("p.empty", {}, "No addresses are banned."));
  }

  // addForm is a name box and a button, plus a reason box for bans.
  function addForm(action, button, said, reasonBox, label = "Minecraft name", max = 16) {
    const name = h("input", { placeholder: label, ariaLabel: label, autocomplete: "off", spellcheck: false, maxLength: max, required: true });
    const reason = reasonBox && h("input", { placeholder: "Reason (optional)", title: "Shown to them when they try to join", ariaLabel: "Reason", autocomplete: "off", maxLength: 200 });
    const go = h("button", { type: "submit" }, button);
    const problem = h("p.error", { role: "alert" });
    name.addEventListener("input", () => setText(problem, ""));
    return h("div", {}, h("form.search.add", {
      onsubmit: async e => {
        e.preventDefault();
        const n = name.value.trim();
        if (!n) return;
        go.disabled = true;
        setText(problem, "");
        try {
          await send({ action, name: n, reason: reason ? reason.value : "" }, said(n));
          name.value = "";
          if (reason) reason.value = "";
        } catch (x) { setText(problem, x.message); }
        go.disabled = false;
        name.focus();
      },
    }, name, reason, go), problem);
  }

  wlOn.addEventListener("change", async () => {
    const want = wlOn.checked;
    try { await send({ action: want ? "whitelist-on" : "whitelist-off" }, want ? "Only players on the whitelist can join now" : "Anyone can join now"); }
    catch (e) { wlOn.checked = !want; toast(e.message); }
  });
  setText(offline, "This server doesn't check accounts with Minecraft (online-mode is off in server.properties), so anyone can join under any name, even one on these lists.");

  body.append(h("div.stack", {}, h("div", {}, how, offline, err),
    h("div.panelcols", {},
      h("div", {}, panel("Playing now", online),
        panel("Whitelist", h("label.check.wlon", {}, wlOn, h("span", {}, "Only players on the whitelist can join",
          h("span.hint", {}, "Turning this on doesn't remove anyone already playing."))),
          wl, addForm("whitelist-add", "Add to whitelist", n => n + " was added to the whitelist")),
        panel("Operators", h("p.hint", {}, "Operators can use every command in the game, including stopping the server and banning players."),
          ops, addForm("op", "Make operator", n => n + " is an operator now"))),
      h("div", {}, panel("Banned", bans, addForm("ban", "Ban", n => n + " is banned", true)),
        panel("Banned addresses", h("p.hint", {}, "Nobody can join from these, under any name. Relay players are turned away by their real address."),
          ipBans, addForm("ban-ip", "Ban address", n => n + " is banned", true, "Address, such as 203.0.113.7", 45)),
        playHistory(server)))));
  pollPath(path, 5, (v, e) => { setText(err, v ? "" : e.message); if (v && !busy) draw(v); });
}

// Times on this page are the browser's own, so they match the person's clock.
const clock = t => new Date(t * 1000).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
function dayName(t, now) {
  const d = new Date(t * 1000), today = new Date(now * 1000), yesterday = new Date(today);
  yesterday.setDate(today.getDate() - 1);
  if (d.toDateString() === today.toDateString()) return "Today";
  if (d.toDateString() === yesterday.toDateString()) return "Yesterday";
  return d.toLocaleDateString([], { weekday: "long", month: "long", day: "numeric" });
}
function seenAt(t, now) {
  const day = dayName(t, now);
  return (day === "Today" || day === "Yesterday" ? day.toLowerCase() : new Date(t * 1000).toLocaleDateString([], { month: "short", day: "numeric" })) + " at " + clock(t);
}

// playHistory is who played when: everyone's time over the last five weeks,
// and their sessions, newest first, a day at a time.
function playHistory(server) {
  const path = serverPath(server.id) + "/sessions";
  const intro = h("p.hint.lead"), err = h("p.error", { role: "alert" });
  const totals = h("div"), recent = h("div");
  const allB = h("button.small", { hidden: true }), olderB = h("button.small", { hidden: true }, "Show older sessions");
  let showAll = false, older = [], more = false, last = null;

  const ends = { stop: "Still on when the server stopped.", crash: "Still on when the server crashed.", lost: "Still on when BasaltOS itself stopped, so the end time is approximate." };
  const key = e => e.name.toLowerCase() + " " + e.joined;

  function draw(v) {
    last = v;
    setText(intro, "The last " + Math.round(v.days / 7) + " weeks, from the game's own messages when players join and leave.");
    const players = showAll ? v.players : v.players.slice(0, 10);
    totals.replaceChildren(players.length ? h("ul.rows", {}, players.map(p => h("li", {},
      h("div.grow", {}, h("b", {}, p.name), h("div.hint", {},
        duration(p.seconds) + " in " + p.sessions + (p.sessions === 1 ? " session" : " sessions") + ", " + (p.last ? "last seen " + seenAt(p.last, v.now) : "playing now")))))) :
      h("p.empty", {}, "Nobody has played here in the last " + Math.round(v.days / 7) + " weeks."));
    allB.hidden = showAll || v.players.length <= 10;
    setText(allB, "Show all " + v.players.length);
    const extra = v.playerCount - v.players.length;
    if (showAll && extra > 0) totals.append(h("p.hint", {}, "And " + extra + " more who played less recently."));

    // The newest page comes with every refresh; older pages stay as loaded.
    const seen = new Set(v.sessions.map(key));
    const list = v.sessions.concat(older.filter(e => !seen.has(key(e))));
    olderB.hidden = !(older.length ? more : v.more);
    const days = [];
    for (const e of list) {
      const name = dayName(e.joined, v.now);
      if (!days.length || days[days.length - 1].name !== name) days.push({ name, list: [] });
      days[days.length - 1].list.push(e);
    }
    recent.replaceChildren(...(days.length ? days.map(d => h("section.day", {}, h("h3", {}, d.name), h("ul.rows", {}, d.list.map(e => h("li", {},
      h("div.grow", {}, h("b", {}, e.name),
        h("div.hint", {}, clock(e.joined) + " to " + (e.left ? clock(e.left) : "now") + ", " + duration((e.left || v.now) - e.joined) +
          (e.left && dayName(e.left, v.now) !== d.name ? " (ended " + seenAt(e.left, v.now) + ")" : "")),
        ends[e.end] && h("div.hint", {}, ends[e.end]),
        e.addr && h("div.hint", {}, "Through BasaltOS Relay from " + e.addr))))))) :
      [h("p.empty", {}, "No sessions yet. They show up here once someone joins.")]));
  }

  allB.addEventListener("click", () => { showAll = true; if (last) draw(last); });
  olderB.addEventListener("click", async () => {
    const all = last ? last.sessions.concat(older) : older;
    if (!all.length) return;
    olderB.disabled = true;
    try {
      const v = await api("GET", path + "?before=" + Math.min(...all.map(e => e.joined)));
      older = older.concat(v.sessions);
      more = v.more;
      if (last) draw(last);
    } catch (e) { toast(e.message); }
    olderB.disabled = false;
  });

  pollPath(path, 20, (v, e) => { setText(err, v ? "" : e.message); if (v) draw(v); });
  const sec = panel("Who played when", intro, err, h("h3", {}, "Time played"), totals, allB, h("h3", {}, "Sessions"), recent, olderB);
  sec.classList.add("played");
  return sec;
}

// ---- Performance ----------------------------------------------------------

function performanceTab(body, server) {
  // Right now: four tiles like the System page's, each with the one number
  // that matters. The detail about ticks sits under them, only while running.
  const tps = h("div.big"), tpsState = h("span.now.word");
  const tick = h("div.tile", {}, h("figure.chart", {}, h("figcaption", {}, h("b", {}, "Tick speed"), tpsState), tps));
  const cpu = chart({ title: "Processor", unit: percent, top: 100 });
  const mem = chart({ title: "Memory", unit: megabytes }), memNote = h("p.hint.tilenote");
  const size = h("div.big");
  const space = h("div.tile", {}, h("figure.chart", {}, h("figcaption", {}, h("b", {}, "World and files")), size));
  const tpsNote = h("p.hint.tilesnote");

  // Over time: a day at five minutes to a point, or a week at thirty.
  const over = {
    players: timeChart({ title: "Players", unit: v => Math.round(v) + (Math.round(v) === 1 ? " player" : " players"), least: 4 }),
    tps: timeChart({ title: "Tick speed", unit: v => v.toFixed(1) + " a second", top: 20, low: true }),
    cpu: timeChart({ title: "Processor", unit: percent, top: 100 }),
    memory: timeChart({ title: "Memory", unit: megabytes }),
  };
  let week = false;
  const pick = h("div.row.range", { role: "group", "aria-label": "How far back" });
  const rangeButtons = [["24 hours", false], ["7 days", true]].map(([label, w]) => h("button.small", {
    "aria-pressed": String(w === week), onclick: () => { week = w; rangeButtons.forEach(b => b.setAttribute("aria-pressed", String(b === rangeButtons[+w]))); loadHistory(); },
  }, label));
  pick.append(...rangeButtons);
  const overNote = h("p.hint");
  const drawHistory = d => {
    const v = d.history;
    over.players.update(v.players, v.step, v.from);
    over.cpu.update(v.cpu, v.step, v.from);
    over.memory.update(v.memory, v.step, v.from, d.limitMB);
    over.tps.update(v.tps, v.step, v.from);
    over.tps.hidden = !d.tickSupported;
    setText(overNote, v.cpu.some(x => x !== null) ? "Averages over " + (week ? "half an hour" : "five minutes") + ", and the most players at once. Gaps are when the server wasn't running."
      : "Nothing yet. BasaltOS keeps a week of these while the server runs.");
  };
  const loadHistory = () => api("GET", serverPath(server.id) + "/history" + (week ? "?range=week" : "")).then(drawHistory, e => setText(overNote, e.message));
  pollPath(() => serverPath(server.id) + "/history" + (week ? "?range=week" : ""), 60, (d, e) => d ? drawHistory(d) : setText(overNote, e.message));
  const history = panel("Over time", overNote, h("div.charts", {}, over.players, over.tps, over.cpu, over.memory));
  history.side(pick);

  body.append(h("div.stack", {},
    h("div", {}, h("div.tiles", {}, tick, h("div.tile", {}, cpu), h("div.tile", {}, mem, memNote), space), tpsNote),
    history));
  let up = false;
  const feed = sampleFeed(serverPath(server.id) + "/performance");
  pollPath(feed.path, 2, (p, e) => {
    if (!p) { setText(tpsNote, e.message); return; }
    feed.merge(p);
    const t = p.tick;
    tps.className = "big " + (t ? (t.tps >= 19.5 ? "good" : t.tps >= 15 ? "fair" : "bad") : "");
    setText(tps, t ? t.tps.toFixed(1) + " of 20" : up ? (p.tickSupported ? "Measuring" : "Not available") : "Not running");
    setText(tpsState, t ? (t.state === "frozen" ? "Frozen" : t.tps >= 19.5 ? "Full speed" : t.tps >= 15 ? "Slightly slow" : "Lagging") : "");
    setText(tpsNote, t ? (t.state === "frozen" ? "The game is frozen by a command. " : t.tps >= 19.5 ? "" : t.tps >= 15 ? "Players may notice. " : "Try a shorter view distance, or look for a heavy " + (addonWord[server.kind] || "farm") + ". ") +
      "Each tick takes " + t.millis + " ms on average, and 95% of them under " + t.p95 + " ms. Above 50 ms the game slows down."
      : up && !p.tickSupported ? "Minecraft can report tick speed from version 1.20.3." : "");
    cpu.update([p.history.cpu], p.every);
    mem.update([p.history.memory], p.every, p.limitMB);
    setText(memNote, "Limit " + gb(p.limitMB) + ", " + gb(server.memoryMB) + " of it for the game");
    setText(size, gb(p.folderMB));
  });
  return s => { up = s.status === "running"; };
}

// ---- Preparing the world ----------------------------------------------------

// prepareSection is the Prepare the world row's controls. Chunky does the
// work; BasaltOS types its commands and reads back its progress. update(s)
// keeps it in step with the server and returns the row's value.
function prepareSection(server) {
  const path = serverPath(server.id);
  const ask = async (body, said) => {
    try { await api("POST", path + "/prepare", body); if (said) toast(said); } catch (x) { toast(x.message); }
  };
  // The same figure as prepareChunkBytes on the machine: about 6 KB a chunk.
  const estimate = r => { const side = Math.floor(2 * r / 16) + 1; return side * side * 6 / 1024; }; // MB
  const radius = h("select", { "aria-label": "How far from spawn" });
  for (let r = 500; r <= 10000; r += 500) radius.append(h("option", { value: r, selected: r === 2000 }, r.toLocaleString() + " blocks"));
  const need = h("p.hint");
  const showNeed = () => setText(need, "Every direction from spawn. About " + gb(Math.round(estimate(+radius.value))) + " of disk.");
  radius.addEventListener("change", showNeed);
  showNeed();

  const add = h("button.primary", { onclick: async () => {
    add.disabled = true;
    setText(add, "Adding Chunky...");
    await ask({ action: "add" }, running ? "Chunky added. Restart the server so it loads." : "Chunky added");
    add.disabled = false;
    setText(add, "Add Chunky");
  } }, "Add Chunky");
  const start = h("button.primary", { onclick: () => ask({ action: "start", radius: +radius.value }, "Preparing the world") }, "Start");
  const pause = h("button", { onclick: () => ask({ action: "pause" }) }, "Pause");
  const resume = h("button", { onclick: () => ask({ action: "continue" }) }, "Continue");
  const cancel = h("button", { onclick: () => ask({ action: "cancel" }, "Stopped preparing. What's done so far stays.") }, "Cancel");
  const bar = h("progress", { max: 100, value: 0 }), state = h("p"), note = h("p.hint");
  const addPart = h("div", {}, h("p.hint", {}, "Chunky does the work. It comes from Modrinth and stays on the Mods tab, where you can remove it."), h("div.row", {}, add));
  const startPart = h("div", {}, h("label", {}, h("span", {}, "How far"), radius), need, h("div.row", {}, start));
  const runPart = h("div", {}, state, bar, h("div.row", {}, pause, resume, cancel));
  const nodes = [h("p.hint", {}, "Generates the land around spawn ahead of time, so exploring a new world doesn't make the server lag."), addPart, runPart, startPart, note];
  let running = false;
  const update = s => {
    const p = s.prepare;
    if (!p) return null;
    running = s.status === "running";
    const busy = p.state === "starting" || p.state === "running" || p.state === "paused";
    addPart.hidden = p.added;
    startPart.hidden = !p.added || busy;
    runPart.hidden = !busy;
    start.disabled = !running || p.pending;
    setText(note, p.added && p.pending ? "Restart the server so Chunky loads." : p.added && !running ? "Start the server first. The world is prepared while it runs." : "");
    bar.value = p.percent || 0;
    pause.hidden = p.state === "paused";
    resume.hidden = p.state !== "paused";
    // Chunky says h:mm:ss.
    const [hh, mm] = (p.eta || "").split(":").map(Number);
    const left = !p.eta ? "" : hh ? ", about " + hh + " h " + mm + " min left" : mm ? ", about " + mm + " min left" : ", under a minute left";
    const done = (p.chunks || 0).toLocaleString() + " chunks";
    setText(state, p.state === "starting" ? "Starting..." : p.state === "paused" ? "Paused at " + Math.floor(p.percent || 0) + "% (" + done + ")."
      : "Preparing: " + Math.floor(p.percent || 0) + "% (" + done + ")" + left + ".");
    if (!p.added) return ["Not added"];
    if (p.state === "running" || p.state === "starting") return [Math.floor(p.percent || 0) + "% done" + left, "on"];
    if (p.state === "paused") return ["Paused at " + Math.floor(p.percent || 0) + "%", "warn"];
    if (p.state === "done") return ["Done, " + done, "on"];
    return ["Ready"];
  };
  return { nodes, update };
}

// ---- Settings -------------------------------------------------------------

function settingsTab(body, server) {
  const path = serverPath(server.id);
  const port = h("input.short", { type: "number", min: 1024, max: 65535, required: true, value: server.port });
  const mem = h("input", { type: "range", min: 1024, max: Math.max(1024, server.memoryMB), step: 256 });
  const memText = h("span"), showMem = () => setText(memText, "Memory: " + gb(+mem.value));
  mem.addEventListener("input", showMem);
  // Port and memory each open on their own row, but are saved together.
  const basicForm = (field, said) => {
    const err = h("p.error", { role: "alert", hidden: true }), save = h("button.primary", { type: "submit" }, "Save");
    const stop = h("p.hint", { hidden: true }, "Stop the server to change this.");
    const form = h("form.page", {
      onsubmit: async e => {
        e.preventDefault();
        err.hidden = true;
        const body = { port: now.port, memoryMB: now.memoryMB };
        if (field === port) body.port = +port.value; else body.memoryMB = +mem.value;
        try { await api("PUT", path + "/settings", body); toast(said); }
        catch (x) { err.textContent = x.message; err.hidden = false; }
      },
    }, field === port ? h("label", {}, h("span", {}, "Port"), port, h("p.hint", {}, "With 25565, players can leave the number out of the address."))
      : h("label", {}, memText, mem), err, h("div.row", {}, save, stop));
    form.still = still => { save.disabled = !still; stop.hidden = still; };
    return form;
  };
  const portForm = basicForm(port, "Port saved"), memForm = basicForm(mem, "Memory saved");

  // Extra ports
  let rules = server.ports.map(r => ({ ...r }));
  const rows = h("div"), found = h("div"), perr = h("p.error", { role: "alert", hidden: true }), vm = h("p.hint", { hidden: true });
  const savePorts = async () => {
    perr.hidden = true;
    try {
      await api("PUT", path + "/ports", rules.map(r => ({ note: r.note, proto: r.proto, port: +r.port, to: +r.to || +r.port })));
      toast("Ports saved");
      look();
    } catch (x) { perr.textContent = x.message; perr.hidden = false; }
  };
  const draw = () => {
    rows.replaceChildren(!rules.length ? h("p.hint", {}, "No extra ports.") : h("div.ports", {}, rules.map((r, i) => {
      const field = (key, label, props) => { const f = h("input", { ...props, value: r[key] || "" }); f.addEventListener("input", () => { r[key] = f.value; }); return h("label", {}, h("span", {}, label), f); };
      const proto = h("select", { onchange: () => { r.proto = proto.value; } }, [["tcp", "TCP"], ["udp", "UDP"], ["both", "Both"]].map(([v, t]) => h("option", { value: v, selected: v === r.proto }, t)));
      return h("div.port", {}, field("note", "Used for", { maxLength: 40, placeholder: "Web map" }), h("label", {}, h("span", {}, "Type"), proto),
        field("port", "Open port", { type: "number", min: 1024, max: 65535, placeholder: "8123" }),
        field("to", "Send to port", { type: "number", min: 1024, max: 65535, placeholder: "Same" }),
        h("button.small", { type: "button", onclick: () => { rules.splice(i, 1); draw(); } }, "Remove"));
    })));
  };
  const look = async () => {
    let l;
    try { l = await api("GET", path + "/listening"); } catch { return; }
    found.replaceChildren(...l.map(x => h("div.found", {}, h("span", {}, "Something in this server is listening on port " + x.port + " (" + x.proto.toUpperCase() + "). It is closed to other computers."),
      h("button.small", { onclick: () => { rules.push({ note: "", proto: x.proto, port: x.port, to: x.port }); draw(); savePorts(); } }, "Open port " + x.port))));
  };
  draw();
  every(10000, look);

  const del = h("button.danger", {
    onclick: () => confirmBox("Delete this server?", "This deletes its world, settings and " + (addonWord[server.kind] || "file") + "s. BasaltOS keeps a last backup first, which you can restore from the Backups page.",
      "Delete server", server.name, async () => { await api("DELETE", path, { name: server.name }); location.hash = "#/"; }),
  }, "Delete server");


  // Version: a newer Minecraft, or the newest build of the same one.
  const word = addonWord[server.kind];
  const verNow = h("p"), back = h("div.goback"), verErr = h("p.error", { role: "alert", hidden: true });
  const verPick = h("select", { "aria-label": "Minecraft version" }, h("option", {}, "Loading versions..."));
  const verGo = h("button", { type: "submit", disabled: true }, "Change version");
  const cmpVer = (a, b) => {
    const x = a.split(".").map(Number), y = b.split(".").map(Number);
    for (let i = 0; i < Math.max(x.length, y.length); i++) if ((x[i] || 0) !== (y[i] || 0)) return (x[i] || 0) - (y[i] || 0);
    return 0;
  };
  let now = server, backKey = "", haveList = false;
  api("GET", "/versions/" + server.kind).then(list => {
    list = list.filter(v => cmpVer(v.id, server.version) >= 0);
    const pick = (list.find(v => v.default) || list[0] || {}).id;
    verPick.replaceChildren(...list.map(v => h("option", { value: v.id, selected: v.id === pick },
      v.id + (v.id === server.version ? " (newest build)" : v.channel && v.channel !== "stable" ? " (" + v.channel + ")" : ""))));
    haveList = list.length > 0;
    verGo.disabled = !haveList || ["installing", "stopping"].includes(now.status);
  }).catch(x => { verPick.replaceChildren(h("option", {}, "Couldn't load the versions")); verErr.textContent = x.message; verErr.hidden = false; });
  const verForm = h("form.page", {
    onsubmit: e => {
      e.preventDefault();
      const v = verPick.value, same = v === now.version;
      confirmBox(same ? "Update to the newest build?" : "Change to Minecraft " + v + "?",
        "BasaltOS backs the server up, stops it if it's running, and sets up " + (same ? "the newest build" : "Minecraft " + v) +
        " with the same world" + (word ? ", " + word + "s" : "") + " and settings, then starts it again if it was running." +
        (same ? "" : " Once the world has been opened in " + v + ", it can't go back to " + now.version + " on its own, but you can go back to the backup." +
          (word ? " " + cap(word) + "s made for " + now.version + " may need updating." : "")),
        same ? "Update" : "Change version", false, async () => {
          await api("POST", path + "/version", { version: v });
          toast("Changing the version. The console shows how it's going.");
          location.hash = "#/server/" + server.id + "/console";
        });
    },
  }, h("label", {}, h("span", {}, "Change to"), verPick), verErr, h("div.row", {}, verGo));

  // Modpack: the pack's new server files, with the world kept.
  const packFile = h("input", { type: "file", accept: ".zip,application/zip", "aria-label": "The modpack's new server files" });
  const packText = h("p.hint", {}, "Download the new server files zip from the modpack's page, the same kind you made this server from.");
  packFile.addEventListener("change", async () => {
    const f = packFile.files[0];
    if (!f) return;
    packFile.disabled = true;
    setText(packText, "Uploading " + f.name + "...");
    let info;
    try {
      info = await upload("POST", "/packs?name=" + encodeURIComponent(f.name), f, p => setText(packText, "Uploading " + f.name + ": " + p + "%"));
    } catch (x) {
      setText(packText, x.message);
      return;
    } finally {
      packFile.disabled = false;
      packFile.value = "";
    }
    const what = kinds[info.kind] + (info.loader ? " " + info.loader : "") + " for Minecraft " + info.version;
    setText(packText, f.name + ": " + what + ", with " + info.mods + (info.mods === 1 ? " mod." : " mods."));
    confirmBox("Update the modpack to " + f.name + "?",
      "BasaltOS backs the server up, stops it if it's running, and swaps the pack's mods and configs for the new ones, on " + what +
      ". The world, players, server settings, whitelist, operators and bans stay, and so do mods added on the Mods tab." +
      " Changes you made to the pack's config files have to be made again. If anything's wrong, you can go back afterwards.",
      "Update the modpack", false, async () => {
        await api("POST", path + "/pack", { pack: info.id });
        toast("Updating the modpack. The console shows how it's going.");
        location.hash = "#/server/" + server.id + "/console";
      });
  });
  const packSection = ["neoforge", "forge", "fabric", "quilt"].includes(server.kind) &&
    h("section", {}, h("h2", {}, "Modpack"), h("label", {}, h("span", {}, "New server files"), packFile, packText));

  // Restarts: after a crash, and once a day.
  const crashOn = h("input", { type: "checkbox", checked: server.crashRestart });
  const dailyOn = h("input", { type: "checkbox", checked: !!server.restartAt });
  const dailyAt = h("input.short", { type: "time", step: 60, required: true, value: server.restartAt || "05:00", "aria-label": "Daily restart time" });
  const saveRestarts = async said => {
    dailyAt.disabled = !dailyOn.checked;
    try {
      await api("PUT", path + "/restarts", { crashRestart: crashOn.checked, restartAt: dailyOn.checked ? dailyAt.value : "" });
      toast(said());
    } catch (x) { toast(x.message); }
  };
  crashOn.addEventListener("change", () => saveRestarts(() => crashOn.checked ? "It starts again after a crash" : "It stays stopped after a crash"));
  dailyOn.addEventListener("change", () => saveRestarts(() => dailyOn.checked ? "It restarts every day at " + dailyAt.value : "No daily restart"));
  dailyAt.addEventListener("change", () => { if (dailyAt.value) saveRestarts(() => "It restarts every day at " + dailyAt.value); });

  const sched = scheduleSection(server);

  // Bedrock players, through Geyser and Floodgate.
  const bedOn = h("input", { type: "checkbox", checked: !!server.bedrock });
  const bedText = h("p.hint");
  bedOn.addEventListener("change", async () => {
    const want = bedOn.checked;
    bedOn.disabled = true;
    setText(bedText, want ? "Downloading Geyser and Floodgate from GeyserMC..." : "Removing Geyser and Floodgate...");
    try {
      await api("PUT", path + "/bedrock", { on: want });
      toast(want ? "Bedrock players can join after the next restart" : "Bedrock players can't join after the next restart");
    } catch (x) { bedOn.checked = !want; toast(x.message); }
    bedOn.disabled = false;
    setText(bedText, "");
  });
  const bedSection = ["paper", "purpur", "fabric", "neoforge"].includes(server.kind) && h("section", {}, h("h2", {}, "Bedrock players"),
    h("label.check", {}, bedOn, h("span", {}, "Let Bedrock players join", h("span.hint", {},
      "Players on phones, tablets and Windows join through Geyser and Floodgate, which BasaltOS downloads from GeyserMC. They use the same port as everyone else. Consoles can't add servers by themselves."))),
    bedText,
    h("p.hint", {}, "In Bedrock, they choose Play, Servers, Add Server, and type this machine's address and the server's port. " +
      "Their names start with a dot, so add them to the whitelist as .Name. They can join at home, through your router, over Tailscale or through BasaltOS Relay, which gives them a port of their own."));

  const mv = mapVoiceSections(server);
  const prep = server.prepare ? prepareSection(server) : null;

  // Who can join
  const pubState = h("p.hint");
  let reach = reachOf(server);
  const choice = reachChoice("reach-" + server.id, reach, async id => {
    try { await api("PUT", path + "/reach", { reach: id }); reach = id; toast("Saved: " + reaches.find(r => r[0] === id)[1].toLowerCase()); }
    catch (x) { choice.querySelector("input[value=" + reach + "]").checked = true; toast(x.message); }
  }, false, true);

  // The relay address: random unless the person picks one.
  let running = false;
  const relayIn = h("input", { type: "text", maxlength: 20, autocomplete: "off", spellcheck: false, "aria-label": "Relay address",
    value: server.relayAsk || server.relayName || "", oninput: () => { relayIn.dataset.dirty = "1"; } });
  const relayErr = h("p.error", { role: "alert", hidden: true });
  const setRelayName = async name => {
    relayErr.hidden = true;
    try {
      await api("PUT", path + "/relay-name", { name });
      delete relayIn.dataset.dirty;
      toast(running ? (name ? "Friends now join at " + name + ".play.basaltos.app" : "Changed to a new random address")
        : name ? "Saved. The server takes this address when it starts." : "The server gets a new random address when it starts.");
    } catch (x) { relayErr.textContent = x.message; relayErr.hidden = false; }
  };
  const relayForm = h("form.relayname", { hidden: true, onsubmit: e => { e.preventDefault(); setRelayName(relayIn.value.trim()); } },
    h("label", {}, h("span", {}, "Relay address"), h("div.address", {}, relayIn, h("span", {}, ".play.basaltos.app"))),
    relayErr,
    h("div.row", {}, h("button.primary", { type: "submit" }, "Use this address"),
      h("button", { type: "button", onclick: () => setRelayName("") }, "Pick a random one")),
    h("p.hint", {}, "3 to 20 lowercase letters, numbers and dashes. When the server has been off for 24 hours its address is freed. " +
      "A random one is then replaced; one you chose here comes back when the server starts, if nobody else took it."));

  // Players' real addresses, passed to the game for plugins that read them.
  const proxyOn = h("input", { type: "checkbox", checked: !!server.relayProxy });
  proxyOn.addEventListener("change", async () => {
    const want = proxyOn.checked;
    try {
      await api("PUT", path + "/relay-proxy", { on: want });
      toast(want ? "The game is told each relay player's address" : "The game isn't told relay players' addresses");
    } catch (x) { proxyOn.checked = !want; toast(x.message); }
  });
  // Tucked away: BasaltOS already uses relay players' addresses for bans and
  // the console, and this breaks every relay join without the right plugin.
  const proxyBox = h("details.advanced", { hidden: true }, h("summary", {}, "Advanced"),
    h("label.check", {}, proxyOn, h("span", {}, "Pass relay players' addresses to the game",
      h("span.hint", {}, "Only for a plugin or mod that reads the PROXY protocol, such as HAProxy Detector, set up as its own page says. " +
        "Without one, nobody can join through the relay. Bans by address work either way."))));

  // Every setting is a row with its value; Change opens it in place.
  const portRow = setting("Port", { edit: portForm });
  const reachRow = setting("Who can join", { edit: [choice, pubState, relayForm, proxyBox] });
  const bedRow = bedSection && setting("Bedrock players", { edit: [...bedSection.childNodes].slice(1) });
  const mvRows = mv.nodes.map(sec => {
    const title = sec.firstChild.textContent, kids = [...sec.childNodes].slice(1);
    return setting(title, sec.querySelector("input") ? { edit: kids } : {});
  });
  const prepRow = prep && setting("Prepare the world", { label: "Open", edit: prep.nodes });
  const portsRow = setting("Extra ports", { edit: [
    h("p.hint", {}, "Some plugins listen on a port of their own. It stays closed to other computers until you open it here."),
    found, rows, perr, vm,
    h("div.row", {}, h("button", { onclick: () => { rules.push({ note: "", proto: "tcp", port: "", to: "" }); draw(); rows.querySelector(".port:last-child input").focus(); } }, "Add port"), h("button.primary", { onclick: savePorts }, "Save ports")),
    h("p.hint", {}, "Fill in \"Send to port\" only to redirect: players use the open port, and the plugin gets the traffic on its own one.")] });
  const verRow = setting("Minecraft", { edit: [verForm, back] });
  const packRow = packSection && setting("Modpack", { label: "Update", edit: [...packSection.childNodes].slice(1) });
  const memRow = setting("Memory", { edit: memForm });
  const crashRow = setting("Start again after a crash", { edit: h("label.check", {}, crashOn, h("span", {}, "Start it again if it crashes",
    h("span.hint", {}, "BasaltOS waits 10 seconds, and stops trying after 3 crashes in 10 minutes."))) });
  const dailyRow = setting("Daily restart", { edit: h("label.check", {}, dailyOn, h("span", {}, "Restart it every day at ", dailyAt,
    h("span.hint", {}, "Players get warnings in chat 15, 5 and 1 minute before. The time is in your time zone."))) });
  sched.querySelector("h2")?.remove();
  const schedRow = setting("Scheduled messages", { edit: sched });
  // Sleep when nobody's on: minutes, saved as soon as it's chosen.
  const sleepPick = h("select", { "aria-label": "Sleep after" }, [[0, "Never"], [5, "5 minutes"], [10, "10 minutes"], [15, "15 minutes"], [30, "30 minutes"], [60, "1 hour"]]
    .map(([v, t]) => h("option", { value: v, selected: v === (server.sleepMinutes || 0) }, t)));
  sleepPick.addEventListener("change", async () => {
    const v = +sleepPick.value;
    try { await api("PUT", path + "/sleep", { minutes: v }); toast(v ? "It sleeps after " + sleepPick.selectedOptions[0].textContent + " with nobody on" : "It no longer sleeps"); }
    catch (x) { toast(x.message); }
  });
  const sleepRow = setting("Sleep when nobody's on", { edit: [h("label", {}, h("span", {}, "Sleep after"), sleepPick),
    h("p.hint", {}, "The server stops once nobody has been on that long, so its memory is free for others. It still shows in players' server lists, and joining wakes it in about a minute."),
    h("p.hint.bedrocknote", { hidden: !server.bedrock }, "Bedrock players can't wake it. A Java player has to join first.")] });
  const backupRow = setting("Backups", { label: "Back up now", onclick: async () => { try { await api("POST", "/backups/run", { server: server.id }); toast("Backing up " + server.name); } catch (x) { toast(x.message); } } });
  // A copy to try a modpack update or a risky change on, then delete.
  const copyRow = setting("Try changes on a copy", { label: "Make a copy", onclick: () => {
    const name = h("input", { value: (server.name.length > 33 ? server.name.slice(0, 33) : server.name) + " (copy)", maxLength: 40, required: true, autocomplete: "off" });
    const eula = h("input", { type: "checkbox" });
    const box = confirmBox("Make a copy of " + server.name + "?",
      "BasaltOS backs it up and makes a new server from the backup, with its own port. The copy waits until you start it. " +
      "It doesn't get this server's relay address, router forwarding, extra ports, cloud backups, daily restart or scheduled messages. " +
      "Delete it on its Settings tab when you're done.",
      "Make a copy", false, async () => {
        await api("POST", path + "/copy", { name: name.value, eula: eula.checked });
        toast("Making a copy. It appears on the Servers page when it's ready, and the Backups page shows how it's going.");
      });
    box.querySelector("form > p").after(h("label", {}, h("span", {}, "Name of the copy"), name),
      h("label.check", {}, eula, h("span.hint", {}, "I have read and accept the ",
        h("a", { href: "https://aka.ms/MinecraftEULA", target: "_blank", rel: "noopener" }, "Minecraft End User License Agreement"), ".")));
  } });
  const deletePanel = h("section.panel.dangerzone", {}, h("div", {}, h("h2", {}, "Delete this server"),
    h("p.hint", {}, "Its world, settings and " + (addonWord[server.kind] || "file") + "s go. A last backup is kept first.")), del);
  body.append(h("div.panelcols", {},
    h("div", {}, rowsPanel("Joining", portRow, reachRow, bedRow), rowsPanel("Extras", ...mvRows, prepRow, portsRow), rowsPanel("Version", verRow, packRow, copyRow)),
    h("div", {}, gameSection(server), rowsPanel("Running", memRow, crashRow, dailyRow, sleepRow, schedRow, backupRow), deletePanel)));

  let ready = false;
  return (s, sys) => {
    const still = ["stopped", "crashed"].includes(s.status);
    if (!ready) { ready = true; mem.max = Math.max(sys.maxHeapMB, s.memoryMB); mem.value = s.memoryMB; showMem(); }
    port.disabled = mem.disabled = !still;
    portForm.still(still);
    memForm.still(still);
    running = !still;
    if (document.activeElement !== port) port.value = s.port;
    portRow.set(String(s.port));
    memRow.set(gb(s.memoryMB));
    const r = reaches.find(x => x[0] === reachOf(s));
    reachRow.set(r[1].replace(/ \(free\)$/, ""));
    if (bedRow) bedRow.set(...onOff(s.bedrock));
    mvRows.forEach(row => {
      const name = row.querySelector(".name").textContent;
      if (!row.action.matches("button")) { row.set("Not on " + (kinds[s.kind] || s.kind)); return; }
      const v = name === "Web map" ? s.map : s.voice;
      row.set(...onOff(!!v, v ? "On, port " + v.port : "On"));
      row.relabel(v ? "Change" : "Turn on");
    });
    if (prepRow) { const v = prep.update(s); if (v) { prepRow.set(...v); prepRow.relabel(s.prepare.added ? "Open" : "Set up"); } }
    const waiting = found.childElementCount;
    portsRow.set(waiting ? "A plugin is waiting for a port" : s.ports.length ? s.ports.map(p => p.port + " " + (p.proto === "both" ? "TCP and UDP" : p.proto.toUpperCase())).join(", ") : "None", waiting ? "warn" : "");
    verRow.set((kinds[s.kind] || s.kind) + " " + s.version);
    if (packRow) packRow.set(s.previous && s.previous.pack ? "Updated " + new Date(s.previous.at).toLocaleDateString() : "From the pack's server files");
    crashRow.set(...onOff(s.crashRestart));
    sleepRow.set(...(s.sleeping ? ["Sleeping now", "on"] : s.sleepMinutes ? ["After " + (s.sleepMinutes === 60 ? "1 hour" : s.sleepMinutes + " min")] : ["Never"]));
    sleepRow.querySelector(".bedrocknote").hidden = !s.bedrock;
    dailyRow.set(...onOff(!!s.restartAt, s.restartAt));
    const planned = (s.schedule || []).length;
    schedRow.set(planned ? planned + " scheduled" : "None");
    schedRow.relabel(planned ? "Change" : "Add");
    backupRow.set(s.lastBackup ? ago(s.lastBackup) : "Not backed up yet", s.lastBackup ? "" : "warn");
    now = s;
    setText(verNow, (kinds[s.kind] || s.kind) + " for Minecraft " + s.version + (s.build ? ", " + s.build : "") + ".");
    verGo.disabled = !haveList || ["installing", "stopping"].includes(s.status);
    const p = s.previous, key = p ? JSON.stringify(p) : "";
    if (key !== backKey) {
      backKey = key;
      back.replaceChildren(...!p ? [] : [
        h("p.hint", {}, (p.pack ? "Before the modpack update it ran Minecraft " : "Before the last change it ran Minecraft ") + p.version +
          (p.loader ? ", " + kinds[server.kind] + " " + p.loader : p.build ? ", " + p.build : "") + ". BasaltOS backed it up then, so you can go back if something's wrong."),
        h("div.row", {}, h("button", {
          onclick: () => confirmBox(p.pack ? "Go back to the modpack from before?" : "Go back to Minecraft " + p.version + "?",
            "BasaltOS puts back the backup from just before the change, made " + new Date(p.at).toLocaleString([], { dateStyle: "medium", timeStyle: "short" }) +
            ". Anything played since then is backed up first, then replaced.", "Go back", false, async () => {
              await api("POST", "/backups/" + server.id + "/" + p.backup + "/restore", { mode: "replace" });
              toast((p.pack ? "Going back to the modpack from before" : "Going back to Minecraft " + p.version) + ". The console shows how it's going.");
              location.hash = "#/server/" + server.id + "/console";
            }),
        }, p.pack ? "Undo the modpack update" : "Go back to " + p.version)),
      ]);
    }
    if (![crashOn, dailyOn, dailyAt].includes(document.activeElement)) {
      crashOn.checked = s.crashRestart;
      dailyOn.checked = !!s.restartAt;
      if (s.restartAt) dailyAt.value = s.restartAt;
      dailyAt.disabled = !dailyOn.checked;
    }
    sched.update(s);
    relayForm.hidden = proxyBox.hidden = reachOf(s) !== "relay";
    if (document.activeElement !== proxyOn) proxyOn.checked = !!s.relayProxy;
    if (document.activeElement !== bedOn && !bedOn.disabled) bedOn.checked = !!s.bedrock;
    mv.update(s);
    if (!relayIn.dataset.dirty && document.activeElement !== relayIn) relayIn.value = s.relayAsk || s.relayName || "";
    const n = internetText(s);
    setText(pubState, reachOf(s) === "home" ? "" : !n ? "Friends outside your home can join while the server runs." :
      n.address ? "Friends outside your home join at " + n.address + (n.notice ? ". " + n.notice : "") : n.text);
    del.disabled = !still && s.status !== "failed";
    del.title = del.disabled ? "Stop the server first" : "";
    vm.hidden = !(sys.address || sys.behindNAT);
    setText(vm, "This is a virtual machine, so it also has to be told to pass the port on: start it with VM_PORTS=\"8123\" scripts/run-vm.sh, using your own port.");
  };
}

// mapVoiceSections adds the web map (BlueMap) and voice chat (Simple Voice
// Chat), each with one press. Their ports open only while the server runs.
function mapVoiceSections(server) {
  const path = serverPath(server.id);
  const mapKind = ["paper", "purpur", "fabric", "neoforge", "forge"].includes(server.kind);
  if (!mapKind && server.kind !== "quilt") return { nodes: [], update: () => {} };

  // A checkbox that adds or removes one of them, saying what's happening.
  const toggle = (box, note, url, busy, said) => box.addEventListener("change", async () => {
    const want = box.checked;
    box.disabled = true;
    setText(note, busy(want));
    try { await api("PUT", url, { on: want }); toast(said(want)); } catch (x) { box.checked = !want; toast(x.message); }
    box.disabled = false;
    setText(note, "");
  });
  // A clash, and a button that moves it to a free port.
  const clashRow = (url, what) => {
    const text = h("p.error"), move = h("button");
    let free = 0;
    move.addEventListener("click", async () => {
      try { await api("PUT", url, { port: free }); toast(cap(what) + " moves to port " + free + " when the server next starts"); } catch (x) { toast(x.message); }
    });
    const row = h("div", { hidden: true }, text, h("div.row", {}, move));
    row.show = p => {
      row.hidden = !p || !p.clash;
      if (row.hidden) return;
      free = p.free;
      setText(text, "Port " + p.port + " is already taken by " + p.clash + ", so " + what + " can't use it while that runs too.");
      move.hidden = !p.free;
      setText(move, "Move " + what + " to port " + p.free);
    };
    return row;
  };

  const nodes = [];
  let mapUpdate = () => {};
  if (!mapKind) {
    nodes.push(h("section", {}, h("h2", {}, "Web map"), h("p.hint", {}, "BlueMap has no build for Quilt, so Quilt servers can't have a web map. It works on Paper, Purpur, Fabric, NeoForge and Forge servers.")));
  } else {
    const mapOn = h("input", { type: "checkbox", checked: !!server.map }), mapNote = h("p.hint");
    toggle(mapOn, mapNote, path + "/map", w => w ? "Downloading BlueMap from Modrinth..." : "Removing BlueMap...",
      w => w ? "BlueMap added" : "BlueMap removed. Its port is closed.");
    const agree = h("button.primary", {
      onclick: async () => {
        agree.disabled = true;
        try { await api("POST", path + "/map/accept"); toast("Agreed. BlueMap starts drawing when the server next starts."); } catch (x) { toast(x.message); }
        agree.disabled = false;
      },
    }, "I agree, let BlueMap download it");
    const terms = h("div.terms", {}, h("p", {}, h("b", {}, "One more step: BlueMap's download terms")),
      h("p", {}, "To draw the blocks, BlueMap downloads a Minecraft client file from Mojang's servers, and asks you to agree to that first. " +
        "By agreeing, you accept Mojang's EULA, confirm you own Minecraft: Java Edition, and agree that BlueMap downloads that file for this server. Until then the map stays blank."),
      h("div.row", {}, h("a", { href: "https://account.mojang.com/documents/minecraft_eula", target: "_blank", rel: "noopener" }, "Mojang's EULA"),
        h("a", { href: "https://bluemap.bluecolored.de/wiki/getting-started/Installation.html", target: "_blank", rel: "noopener" }, "BlueMap's own guide")),
      h("div.row", {}, agree));
    const whereText = h("span"), whereLink = h("a", { target: "_blank", rel: "noopener" });
    const where = h("p.hint", {}, whereText, whereLink);
    const clash = clashRow(path + "/map/port", "the map");
    const routerOn = h("input", { type: "checkbox" });
    routerOn.addEventListener("change", async () => {
      const want = routerOn.checked;
      try {
        await api("PUT", path + "/map/router", { on: want });
        toast(want ? "The map is forwarded through your router while the server runs" : "The map works at home only");
      } catch (x) { routerOn.checked = !want; toast(x.message); }
    });
    const routerBox = h("label.check", { hidden: true }, routerOn, h("span", {}, "Also forward the map through my router",
      h("span.hint", {}, "Off unless you turn it on. Anyone who has your home's address could then see the whole world on the map, with everyone's builds and bases.")));
    const outside = h("p.hint", { hidden: true });
    const relay = h("p.hint", { hidden: true }, "BasaltOS Relay only carries the game, so the map works at home, over Tailscale, or through your router.");
    const body = h("div", { hidden: true }, terms, where, clash, routerBox, outside, relay);
    nodes.push(h("section", {}, h("h2", {}, "Web map"),
      h("label.check", {}, mapOn, h("span", {}, "Show the world as a map in a browser", h("span.hint", {},
        "BasaltOS adds BlueMap from Modrinth. Anyone on your home network can open the map while the server runs."))),
      mapNote, body));
    mapUpdate = s => {
      if (document.activeElement !== mapOn && !mapOn.disabled) mapOn.checked = !!s.map;
      body.hidden = !s.map;
      if (!s.map) return;
      terms.hidden = !!s.mapReady;
      const url = "http://" + location.hostname + ":" + s.map.port + "/";
      setText(whereText, s.status === "running" && s.mapReady ? "Open the map at " : "While the server runs, the map is at ");
      setText(whereLink, url);
      whereLink.href = url;
      clash.show(s.map);
      routerBox.hidden = reachOf(s) !== "router";
      if (document.activeElement !== routerOn) routerOn.checked = !!s.mapRouter;
      const out = s.public && s.mapRouter && s.internet && s.internet.mapAddress;
      outside.hidden = !out;
      setText(outside, out ? "Friends outside your home open the map at " + out : "");
      relay.hidden = reachOf(s) !== "relay";
    };
  }

  const voiceOn = h("input", { type: "checkbox", checked: !!server.voice }), voiceNote = h("p.hint");
  toggle(voiceOn, voiceNote, path + "/voice", w => w ? "Downloading Simple Voice Chat from Modrinth..." : "Removing Simple Voice Chat...",
    w => w ? "Voice chat works after the next restart" : "Voice chat removed. Its port is closed.");
  const vWhere = h("p.hint"), vClash = clashRow(path + "/voice/port", "voice chat");
  const vRelay = h("p.hint", { hidden: true }, "BasaltOS Relay doesn't carry voice chat yet. For now it works at home and through your router.");
  const vBody = h("div", { hidden: true }, vWhere, vClash, vRelay);
  nodes.push(h("section", {}, h("h2", {}, "Voice chat"),
    h("label.check", {}, voiceOn, h("span", {}, "Let players talk to each other in the game", h("span.hint", {},
      "BasaltOS adds Simple Voice Chat from Modrinth. Each player also needs Simple Voice Chat in their own game to talk."))),
    voiceNote, vBody));

  return {
    nodes, update: s => {
      mapUpdate(s);
      if (document.activeElement !== voiceOn && !voiceOn.disabled) voiceOn.checked = !!s.voice;
      vBody.hidden = !s.voice;
      if (!s.voice) return;
      setText(vWhere, "It uses UDP port " + s.voice.port + ", open at home while the server runs" +
        (reachOf(s) === "router" ? " and forwarded through your router too." : "."));
      vClash.show(s.voice);
      vRelay.hidden = reachOf(s) !== "relay";
    },
  };
}

// gameSection is the settings people change most, written into
// server.properties line by line, and the icon in the server list. It shows
// them as rows; Change opens the whole form in their place.
function gameSection(server) {
  const path = serverPath(server.id);
  const props = h("a", { href: "#/server/" + server.id + "/files/server.properties" }, "Edit server.properties");
  const sec = rowsPanel("Game", h("p.hint", { style: "padding: 1rem 0" }, "Loading..."));
  sec.side(props);
  const load = () => api("GET", path + "/game").then(g => {
    const pick = (v, list) => h("select", {}, list.map(([k, t]) => h("option", { value: k, selected: k === v }, t)));
    const num = (v, lo, hi) => h("input.short", { type: "number", min: lo, max: hi, required: true, value: v });
    const tick = v => h("input", { type: "checkbox", checked: v });
    const difficulties = [["peaceful", "Peaceful"], ["easy", "Easy"], ["normal", "Normal"], ["hard", "Hard"]];
    const modes = [["survival", "Survival"], ["creative", "Creative"], ["adventure", "Adventure"], ["spectator", "Spectator"]];
    const f = {
      difficulty: pick(g.difficulty, difficulties), mode: pick(g.mode, modes),
      forceMode: tick(g.forceMode), hardcore: tick(g.hardcore), pvp: tick(g.pvp), allowFlight: tick(g.allowFlight), commandBlocks: tick(g.commandBlocks),
      maxPlayers: num(g.maxPlayers, 1, 1000), view: num(g.view, 3, 32), simulation: num(g.simulation, 3, 32), spawnArea: num(g.spawnArea, 0, 1000),
      motd: h("textarea.motd", { rows: 2, maxLength: 121, value: g.motd, spellcheck: false }),
    };
    const err = h("p.error", { role: "alert", hidden: true });
    const label = (text, field, hint) => h("label", {}, h("span", {}, text), field, hint && h("p.hint", {}, hint));
    const check = (field, text, hint) => h("label.check", {}, field, h("span", {}, text, hint && h("span.hint", {}, hint)));
    const yes = v => v ? "Yes" : "No";
    const name = (list, v) => (list.find(x => x[0] === v) || [, v])[1];
    const extra = [g.forceMode && "mode forced", g.hardcore && "hardcore"].filter(Boolean).join(", ");
    const opened = (field) => () => { rowsBox.hidden = true; form.hidden = false; field.focus(); };
    const row = (title, text, field) => { const r = setting(title, { onclick: opened(field) }); r.set(text); return r; };
    // From 1.21.9 these two are game rules, which only the running game knows.
    const rulesHidden = g.rules === "offline" ? "To choose whether players can hurt each other and command blocks work, start the server, then reload this page." :
      g.rules === "unknown" ? "The game didn't say whether players can hurt each other and command blocks work. Reload this page to ask again." : "";
    const others = [g.allowFlight && "flying", !rulesHidden && g.commandBlocks && "command blocks"].filter(Boolean);
    const rowsBox = h("div.rowgroup", {},
      row("Difficulty", name(difficulties, g.difficulty), f.difficulty),
      row("Game mode", name(modes, g.mode) + (extra ? ", " + extra : ""), f.mode),
      row("Player limit", String(g.maxPlayers), f.maxPlayers),
      row("View distance", g.view + " chunks, simulation " + g.simulation, f.view),
      row("Players can hurt each other", g.rules === "offline" ? "Shown while it runs" : rulesHidden ? "The game didn't say" : yes(g.pvp), rulesHidden ? f.allowFlight : f.pvp),
      row("Also allowed", others.length ? others.join(" and ") : "Nothing else", f.allowFlight),
      row("Spawn protection", g.spawnArea ? g.spawnArea + " blocks" : "Off", f.spawnArea),
      row("Message in the list", g.motd.split("\n")[0] || "None", f.motd));
    const form = h("form.page", {
      hidden: true,
      onsubmit: async e => {
        e.preventDefault();
        err.hidden = true;
        const body = Object.fromEntries(Object.entries(f).map(([k, el]) => [k, el.type === "checkbox" ? el.checked : el.type === "number" ? +el.value : el.value]));
        body.rules = g.rules;
        try {
          const saved = await api("PUT", path + "/game", body);
          const now = (await api("GET", "/overview")).servers.find(x => x.id === server.id);
          if (saved.restart && now && now.status === "running") {
            if (await ask("Restart to use them?", "Saved. The game reads these when it starts, so they apply at the next restart. Players are warned and disconnected for a moment.", "Restart now")) {
              await api("POST", path + "/restart");
              toast("Restarting " + server.name);
            } else toast("Saved. They apply at the next restart.");
          } else toast("Game settings saved");
          load();
        } catch (x) { err.textContent = x.message; err.hidden = false; }
      },
    },
      h("div.two", {}, label("Difficulty", f.difficulty), label("Game mode", f.mode)),
      check(f.forceMode, "Put everyone in this mode when they join", "Otherwise players keep the mode they had."),
      check(f.hardcore, "Hardcore", "Hard difficulty, and a player who dies can only watch."),
      h("div.two", {}, label("Player limit", f.maxPlayers), label("Spawn protection", f.spawnArea, "Blocks only operators can change. 0 turns it off.")),
      h("div.two", {}, label("View distance", f.view, "Chunks players see."), label("Simulation distance", f.simulation, "Chunks where crops grow and mobs move.")),
      rulesHidden ? h("p.hint", {}, rulesHidden) : check(f.pvp, "Players can hurt each other", g.rules && "Works at once, without a restart."),
      check(f.allowFlight, "Allow flying", "Some mods and Create contraptions need it."),
      !rulesHidden && check(f.commandBlocks, "Command blocks work", "Adventure maps often need these."),
      label("Message in the server list", f.motd, "Up to two lines. \u00a7 codes add colour."),
      err, h("div.row", {}, h("button.primary", { type: "submit" }, "Save game settings"),
        h("button", { type: "button", onclick: () => { form.hidden = true; rowsBox.hidden = false; load(); } }, "Cancel")));

    // The icon, shown as the game would show it.
    const img = h("img.icon", { alt: "Server icon", width: 64, height: 64 });
    const showIcon = has => { img.hidden = !has; if (has) img.src = "/api" + path + "/files/download?path=server-icon.png&t=" + Date.now(); remove.hidden = !has; iconRow.set(has ? "Set" : "None"); };
    const file = h("input", { type: "file", accept: "image/png,image/jpeg,image/gif", hidden: true });
    const remove = h("button", { type: "button", onclick: async () => { try { await api("DELETE", path + "/icon"); showIcon(false); toast("Icon removed"); } catch (x) { toast(x.message); } } }, "Remove");
    file.addEventListener("change", async () => {
      const pic = file.files[0];
      file.value = "";
      if (!pic) return;
      try { await upload("PUT", path + "/icon", pic, () => {}); showIcon(true); toast("Icon saved. It shows after the next restart."); } catch (x) { toast(x.message); }
    });
    const iconRow = setting("Icon", { edit: h("div.iconrow", {}, img, h("div", {}, h("p.hint", {}, "Any picture. BasaltOS crops it square and makes it the 64\u00d764 icon players see next to the server."),
      h("div.row", {}, h("button", { type: "button", onclick: () => file.click() }, "Choose a picture"), remove, file))) });
    showIcon(g.icon);
    sec.body.replaceChildren(rowsBox, form, iconRow);
  }).catch(x => sec.body.replaceChildren(h("p.error", { style: "padding: 1rem 0" }, x.message)));
  load();
  return sec;
}
