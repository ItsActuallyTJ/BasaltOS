"use strict";

// One server: console, plugins or mods, files, performance and settings.

const addonWord = { paper: "plugin", fabric: "mod" };
const serverPath = id => "/servers/" + encodeURIComponent(id);
const cap = s => s[0].toUpperCase() + s.slice(1);

async function serverPage(id, tab, rest) {
  const me = visit;
  let first;
  try { first = (await api("GET", "/overview")).servers.find(s => s.id === id); } catch (e) { toast(e.message); return; }
  if (me !== visit) return;
  if (!first) { location.hash = "#/"; return; }

  const word = addonWord[first.kind];
  const tabs = [["console", "Console"], word && ["addons", cap(word) + "s"], ["files", "Files"], ["performance", "Performance"], ["settings", "Settings"]].filter(Boolean);
  if (!tabs.some(t => t[0] === tab)) tab = "console";

  const kind = h("p.hint"), state = h("p.state"), notice = h("p.notice", { role: "alert", hidden: true });
  const act = (path, label, cls, msg) => h("button" + cls, {
    onclick: async () => { toast(msg); try { await api("POST", serverPath(id) + "/" + path); } catch (e) { toast(e.message); } },
  }, label);
  const startB = act("start", "Start", ".primary", "Starting"), stopB = act("stop", "Stop", "", "Saving the world and stopping"),
    againB = act("restart", "Restart", "", "Saving the world and restarting");
  const changed = h("p.changed", { hidden: true }, "Restart the server to use your changes.");
  const body = h("div.tabbody");

  shell(first.name, h("a.back", { href: "#/" }, "Back to servers"),
    h("div.serverhead", {}, h("div", {}, h("h1", {}, first.name), kind, state), h("div.actions", {}, startB, againB, stopB)),
    notice, changed,
    h("nav.tabs", { ariaLabel: "Server pages" }, tabs.map(([t, label]) => h("a", { href: "#/server/" + id + "/" + t, "aria-current": t === tab ? "page" : null }, label))),
    body);

  const onState = { console: consoleTab, addons: addonsTab, files: filesTab, performance: performanceTab, settings: settingsTab }[tab](body, first, rest) || (() => {});

  poll((o, e) => {
    if (!o) { notice.hidden = false; setText(notice, e.message); return; }
    const s = o.servers.find(x => x.id === id);
    if (!s) { mayLeave = async () => true; location.hash = "#/"; return; }
    setText(kind, kinds[s.kind] + " " + s.version + ", " + s.build + (["alpha", "beta"].includes(s.channel) ? " (" + s.channel + ")" : ""));
    setText(state, stateText(s) + (s.status === "running" && s.players && s.players.names.length ? ": " + s.players.names.join(", ") : ""));
    state.className = "state " + s.status;
    notice.hidden = !s.message;
    setText(notice, s.message || "");
    changed.hidden = !s.changed;
    startB.hidden = !["stopped", "crashed"].includes(s.status);
    stopB.hidden = !["running", "starting"].includes(s.status);
    againB.hidden = s.status !== "running";
    onState(s, o.system);
  });
}

// ---- Console --------------------------------------------------------------

function consoleTab(body, server) {
  const id = server.id;
  const addr = h("code"), join = h("div.join", { hidden: true }, h("span", {}, "Players join at"), addr,
    h("button", { onclick: () => copyText(addr) }, "Copy"));
  const outAddr = h("code"), outText = h("span"), outCopy = h("button", { onclick: () => copyText(outAddr) }, "Copy");
  const outside = h("div.join.outside", { hidden: true }, outText, outAddr, outCopy);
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
  body.append(join, outside, log, h("form.cmd", {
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
    const n = internetText(s);
    outside.hidden = !up || !n;
    if (n) {
      setText(outText, n.address ? "Friends outside your home join at" : n.text);
      outside.title = n.notice || "";
      setText(outAddr, n.address || "");
      outAddr.hidden = outCopy.hidden = !n.address;
      outside.classList.toggle("problem", !n.address && !!s.internet.problem);
    }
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

  const load = async () => {
    let all;
    try { all = await api("GET", path); } catch (e) { setText(err, e.message); return; }
    const change = (a, action) => async () => {
      try { await api("POST", path + "/" + action, { file: a.file }); } catch (e) { toast(e.message); }
      load();
    };
    list.replaceChildren(!all.length ? h("p.empty", {}, "No " + word + "s yet. Find one below, or upload a .jar file.") : h("ul.rows", {}, all.map(a => h("li", {},
      h("div.grow", {}, h("b", {}, a.name), " ", h("span.hint", {}, a.version), !a.enabled && h("span.off", {}, "Off"), h("div.hint", {}, a.file)),
      h("button.small", { onclick: change(a, a.enabled ? "disable" : "enable") }, a.enabled ? "Turn off" : "Turn on"),
      h("button.small.danger", {
        onclick: () => confirmBox("Delete " + a.name + "?", "Its .jar is deleted. Settings it saved stay in the server's files.", "Delete", false, async () => { await change(a, "delete")(); }),
      }, "Delete")))));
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
      try { await upload("POST", path + "/upload?name=" + encodeURIComponent(f.name), f, p => toast("Uploading " + f.name + ", " + p + "%")); toast(f.name + " added"); }
      catch (e) { toast(e.message); break; }
    }
    pick.value = "";
    load();
  });

  body.append(h("div.listhead", {}, h("h2", {}, "Installed"), h("button", { onclick: () => pick.click() }, "Upload .jar"), pick), err, list,
    h("div.listhead", {}, h("h2", {}, "Find " + word + "s")),
    h("form.search", { onsubmit: e => { e.preventDefault(); search(); } }, query, h("button", { type: "submit" }, "Search")),
    h("p.hint", {}, "From Modrinth, limited to what works with " + kinds[server.kind] + " " + server.version + ". Anyone can publish there, and a " + word + " can change anything in this server's world, so prefer well-known ones."),
    results);
  load();
  search();
}

// ---- Performance ----------------------------------------------------------

function performanceTab(body, server) {
  const tps = h("div.big"), tpsNote = h("p.hint");
  const cpu = chart({ title: "Processor", unit: percent, top: 100 });
  const mem = chart({ title: "Memory", unit: megabytes });
  const facts = h("div");
  body.append(h("section.tick", {}, h("h2", {}, "Tick speed"), tps, tpsNote), h("div.charts", {}, cpu, mem), facts);
  let up = false;
  pollPath(serverPath(server.id) + "/performance", 2, (p, e) => {
    if (!p) { setText(tpsNote, e.message); return; }
    const t = p.tick;
    tps.className = "big " + (t ? (t.tps >= 19.5 ? "good" : t.tps >= 15 ? "fair" : "bad") : "");
    setText(tps, t ? t.tps.toFixed(1) + " of 20 ticks a second" : up ? (p.tickSupported ? "Measuring" : "Not available") : "Not running");
    setText(tpsNote, t ? (t.state === "frozen" ? "The game is frozen by a command." : t.tps >= 19.5 ? "Running at full speed." : t.tps >= 15 ? "Slightly slow. Players may notice." : "Lagging. Try a shorter view distance, or look for a heavy " + (addonWord[server.kind] || "farm") + ".") +
      " Each tick takes " + t.millis + " ms on average, and 95% of them under " + t.p95 + " ms. Above 50 ms the game slows down."
      : p.tickSupported ? "" : "Minecraft can report this from version 1.20.3.");
    cpu.update([p.history.cpu], p.every);
    mem.update([p.history.memory], p.every, p.limitMB);
    facts.replaceChildren(factTable([["World and files", gb(p.folderMB)], ["Memory limit", gb(p.limitMB) + ", of which " + gb(server.memoryMB) + " for the game"]]));
  });
  return s => { up = s.status === "running"; };
}

// ---- Settings -------------------------------------------------------------

function settingsTab(body, server) {
  body.classList.add("flow"); // its sections sit side by side when there's room
  const path = serverPath(server.id);
  const port = h("input.short", { type: "number", min: 1024, max: 65535, required: true, value: server.port });
  const mem = h("input", { type: "range", min: 1024, max: Math.max(1024, server.memoryMB), step: 256 });
  const memText = h("span"), showMem = () => setText(memText, "Memory: " + gb(+mem.value));
  mem.addEventListener("input", showMem);
  const err = h("p.error", { role: "alert", hidden: true }), save = h("button.primary", { type: "submit" }, "Save");
  const stopFirst = h("p.hint", {}, "Stop the server to change these.");
  const basics = h("form.page", {
    onsubmit: async e => {
      e.preventDefault();
      err.hidden = true;
      try { await api("PUT", path + "/settings", { port: +port.value, memoryMB: +mem.value }); toast("Settings saved"); }
      catch (x) { err.textContent = x.message; err.hidden = false; }
    },
  }, h("label", {}, h("span", {}, "Port"), port, h("p.hint", {}, "Where players connect. With 25565 they can leave the number out.")),
    h("label", {}, memText, mem), err, h("div.row", {}, save, stopFirst));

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
  look();
  const timer = setInterval(look, 10000), before = leave;
  leave = () => { clearInterval(timer); before(); };

  const del = h("button.danger", {
    onclick: () => confirmBox("Delete this server?", "This deletes its world, settings and " + (addonWord[server.kind] || "file") + "s. BasaltOS keeps a last backup first, which you can restore from the Backups page.",
      "Delete server", server.name, async () => { await api("DELETE", path, { name: server.name }); location.hash = "#/"; }),
  }, "Delete server");

  const lastBackup = h("p");

  // Who can join
  const pubState = h("p.hint");
  let reach = reachOf(server);
  const choice = reachChoice("reach-" + server.id, reach, async id => {
    try { await api("PUT", path + "/reach", { reach: id }); reach = id; toast("Saved: " + reaches.find(r => r[0] === id)[1].toLowerCase()); }
    catch (x) { choice.querySelector("input[value=" + reach + "]").checked = true; toast(x.message); }
  }, false);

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

  body.append(basics,
    h("section", {}, h("h2", {}, "Who can join"), choice, pubState, relayForm),
    h("section", {}, h("h2", {}, "Extra ports"),
      h("p", {}, "Some plugins listen on a port of their own, such as web maps and voice chat. It stays closed to other computers until you open it here."),
      found, rows, perr, vm,
      h("div.row", {}, h("button", { onclick: () => { rules.push({ note: "", proto: "tcp", port: "", to: "" }); draw(); rows.querySelector(".port:last-child input").focus(); } }, "Add port"), h("button.primary", { onclick: savePorts }, "Save ports")),
      h("p.hint", {}, "Fill in \"Send to port\" only to redirect: players use the open port, and the plugin gets the traffic on its own one.")),
    h("section", {}, h("h2", {}, "Game settings"), h("p", {}, "Difficulty, player limit, view distance and the rest are in one file."),
      h("div.row", {}, h("a.button", { href: "#/server/" + server.id + "/files/server.properties" }, "Edit server.properties"))),
    h("section", {}, h("h2", {}, "Backups"), lastBackup,
      h("div.row", {}, h("button", { onclick: async () => { try { await api("POST", "/backups/run", { server: server.id }); toast("Backing up " + server.name); } catch (x) { toast(x.message); } } }, "Back up now"),
        h("a.button", { href: "#/backups" }, "See backups and restore"))),
    h("section", {}, h("h2", {}, "Delete"), h("div.row", {}, del)));

  let ready = false;
  return (s, sys) => {
    const still = ["stopped", "crashed"].includes(s.status);
    if (!ready) { ready = true; mem.max = Math.max(sys.maxHeapMB, s.memoryMB); mem.value = s.memoryMB; showMem(); }
    port.disabled = mem.disabled = save.disabled = !still;
    running = !still;
    setText(lastBackup, s.lastBackup ? "Last backed up " + ago(s.lastBackup) + "." : "Not backed up yet.");
    relayForm.hidden = reachOf(s) !== "relay";
    if (!relayIn.dataset.dirty && document.activeElement !== relayIn) relayIn.value = s.relayAsk || s.relayName || "";
    const n = internetText(s);
    setText(pubState, reachOf(s) === "home" ? "" : !n ? "Friends outside your home can join while the server runs." :
      n.address ? "Friends outside your home join at " + n.address + (n.notice ? ". " + n.notice : "") : n.text);
    stopFirst.hidden = still;
    del.disabled = !still && s.status !== "failed";
    del.title = del.disabled ? "Stop the server first" : "";
    vm.hidden = !(sys.address || sys.behindNAT);
    setText(vm, "This is a virtual machine, so it also has to be told to pass the port on: start it with VM_PORTS=\"8123\" scripts/run-vm.sh, using your own port.");
  };
}
