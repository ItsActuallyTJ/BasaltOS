"use strict";

// ---- Small helpers --------------------------------------------------------

const app = document.getElementById("app");

// h("p.hint", {title: "x"}, "text", node) builds an element. Text always goes
// in as text, never as HTML, because server names and logs are untrusted.
function h(spec, props, ...kids) {
  const [tag, ...classes] = spec.split(".");
  const el = document.createElement(tag || "div");
  if (classes.length) el.className = classes.join(" ");
  for (const [k, v] of Object.entries(props || {})) {
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k in el && k !== "list") el[k] = v;
    else if (v !== false && v != null) el.setAttribute(k, v);
  }
  el.append(...kids.flat().filter(k => k != null && k !== false));
  return el;
}

function setText(el, text) { if (el.textContent !== String(text)) el.textContent = text; }

async function api(method, path, body) {
  let res;
  try {
    res = await fetch("/api" + path, {
      method,
      headers: { "X-Basalt": "1", "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
  } catch {
    throw new Error("Can't reach the machine. Check that it is on and connected.");
  }
  const data = await res.json().catch(() => ({}));
  if (res.status === 401) { route(); throw new Error("Sign in to continue."); }
  if (!res.ok) throw Object.assign(new Error(data.error || "Something went wrong (" + res.status + ")."), { data });
  return data;
}

let toastTimer;
function toast(text) {
  const t = document.getElementById("toast");
  t.textContent = text;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.textContent = ""; }, 6000);
}

const gb = mb => mb < 1024 ? mb + " MB" : (mb / 1024).toFixed(1) + " GB";
const kinds = { paper: "Paper", purpur: "Purpur", fabric: "Fabric", quilt: "Quilt", neoforge: "NeoForge", forge: "Forge", vanilla: "Vanilla" };

function duration(s) {
  if (s < 60) return "under a minute";
  const d = Math.floor(s / 86400), hr = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  if (d) return d + " d " + hr + " h";
  return hr ? hr + " h " + m + " min" : m + " min";
}

// Players join by the machine's IP address. Many game clients, and every
// console, can't look up a .local name, even where the browser can.
let lanHost = "";

function noteHost(sys) {
  // Behind a VM's private network only the browser's own address works.
  lanHost = sys.address || sys.behindNAT ? "" : (sys.addresses || []).find(a => !a.includes(":")) || "";
}

function joinHost() {
  const typed = location.hostname;
  return /^[0-9.]+$/.test(typed) ? typed : lanHost || typed;
}

function joinAddress(port) {
  return port === 25565 ? joinHost() : joinHost() + ":" + port;
}

// Who can join: the home network only, through the router, or through
// BasaltOS Relay. One choice, the same on the new-server page and in settings.
// Each way of joining: its id, name, what it means, and the short version
// shown where the choice is changed rather than made for the first time.
const reaches = [
  ["home", "Only my home network", "Players on your Wi-Fi or cable can join. Nothing is opened to the internet.", "Nothing is opened to the internet."],
  ["router", "Through my router", "While the server runs, BasaltOS asks your router to forward its port. Friends join at your home's address. Only the game port is forwarded, plus voice chat's if you add it.",
    "Friends join at your home's address while it runs. Only its own ports are forwarded."],
  ["relay", "Through BasaltOS Relay (free)", "Friends join at an address like mossy-otter.play.basaltos.app, or one you choose. Works behind any router. Up to 10 players at once and 50 GB a month. The relay sees players' addresses; Minecraft encrypts the game itself.",
    "An address like mossy-otter.play.basaltos.app, behind any router. Up to 10 players and 50 GB a month."],
];
const reachOf = s => s.relay ? "relay" : s.public ? "router" : "home";

function reachChoice(name, current, onChange, legend = true, short = false) {
  return h("fieldset", {}, legend && h("legend", {}, "Who can join"),
    reaches.map(([id, title, text, brief]) => h("label.choice", {}, h("input", { type: "radio", name, value: id, checked: id === current,
      onchange: () => onChange(id) }), h("span", {}, h("b", {}, title), h("span.hint", {}, short ? brief : text)))),
    h("p.hint", {}, short ? "Anyone with an internet address can try to connect, so consider the whitelist." : "Anyone who finds an internet address can try to connect, so consider turning on the whitelist."));
}

// internetText says where friends outside the home join, or why they can't.
function internetText(s) {
  const n = s.internet;
  if (!n) return null;
  if (n.address) return { address: n.address, notice: n.notice };
  return { text: n.problem || (s.relay ? "Connecting to BasaltOS Relay…" : "Asking your router to forward port " + s.port + "…") };
}

function stateText(s) {
  if (s.status === "running" && s.players) return s.players.online + " of " + s.players.max + " playing";
  if (s.status === "installing") return "Downloading " + s.progress + "%";
  if (s.sleeping) return "Sleeping";
  return { running: "Running", starting: "Starting", stopping: "Saving and stopping", stopped: "Stopped", crashed: "Crashed", failed: "Not installed" }[s.status];
}

// ---- The column bed -------------------------------------------------------

const SVG = "http://www.w3.org/2000/svg";
const groupColors = [["#2f8f94", "#0f6a70", "#0a4d52"], ["#d9b43a", "#ad8714", "#84650a"], ["#8fa36a", "#69804a", "#4f6335"], ["#b8836a", "#925f48", "#714633"]];
// BasaltOS's own share and free memory follow dark mode, as CSS colours.
const rockColors = ["var(--bed-rock-1)", "var(--bed-rock-2)", "var(--bed-rock-3)"];
const freeColors = ["var(--bed-free-1)", "var(--bed-free-2)", "var(--bed-free-3)"];

// One column is an equal share of memory. Stopped memory lies flat; whatever
// a running server holds stands up out of the bed.
function bed(slots) {
  const W = 1000, n = slots.length, w = W / (n + .5), r = w / Math.sqrt(3) * .62, floor = 150;
  const svg = document.createElementNS(SVG, "svg");
  svg.setAttribute("class", "bed");
  svg.setAttribute("viewBox", `0 0 ${W} ${floor}`);
  svg.setAttribute("aria-hidden", "true");
  const poly = (pts, fill) => {
    const p = document.createElementNS(SVG, "path");
    p.setAttribute("d", "M" + pts.map(q => q.map(v => v.toFixed(1)).join(" ")).join("L") + "Z");
    p.style.fill = fill;
    return p;
  };
  for (const row of [0, 1]) { // back row first, so the front row overlaps it
    slots.forEach((slot, i) => {
      const jitter = ((i * 37 + row * 53) % 11) / 11;
      const x = i * w + w / 2 + (row ? w / 2 : 0);
      const y = floor - (slot.up ? 62 + jitter * 42 : 20 + jitter * 14) - (row ? 0 : 16);
      const [top, left, right] = slot.colors, hw = w / 2 + .3;
      const g = document.createElementNS(SVG, "g");
      g.setAttribute("class", "col");
      if (slot.go) { g.dataset.go = slot.go; g.addEventListener("click", () => { location.hash = slot.go; }); }
      g.append(
        poly([[x - hw, y + r / 2], [x, y + r], [x, floor], [x - hw, floor]], left),
        poly([[x, y + r], [x + hw, y + r / 2], [x + hw, floor], [x, floor]], right),
        poly([[x - hw, y - r / 2], [x, y - r], [x + hw, y - r / 2], [x + hw, y + r / 2], [x, y + r], [x - hw, y + r / 2]], top));
      svg.append(g);
    });
  }
  return svg;
}

function memorySlots(sys, servers) {
  const n = innerWidth < 700 ? 20 : 40, per = sys.memTotalMB / n;
  const slots = [], key = [];
  const fill = (mb, slot) => { for (let i = Math.max(1, Math.round(mb / per)); i > 0 && slots.length < n; i--) slots.push(slot); };
  fill(sys.reserveMB, { colors: rockColors });
  key.push([rockColors[1], "BasaltOS " + gb(sys.reserveMB)]);
  let used = sys.reserveMB, c = 0;
  for (const s of servers) if (s.reservedMB) {
    const colors = groupColors[c++ % groupColors.length];
    fill(s.reservedMB, { colors, up: true, go: "#/server/" + s.id });
    key.push([colors[1], s.name + " " + gb(s.reservedMB)]);
    used += s.reservedMB;
  }
  while (slots.length < n) slots.push({ colors: freeColors });
  key.push([freeColors[1], "Free " + gb(Math.max(0, sys.memTotalMB - used))]);
  return { slots, key };
}

// ---- Pages ----------------------------------------------------------------

let leave = () => {};      // cleans up the page being left
// A page with unsaved work replaces this with a question.
let mayLeave = async () => true;
let visit = 0;             // so a slow answer cannot draw over a newer page
let person = null;         // who is signed in: name, role and servers

// The server checks every request; these only hide what a role can't use.
const roles = { moderator: 1, admin: 2, owner: 3 };
const atLeast = role => !!person && roles[person.role] >= roles[role];

async function route() {
  if (!await mayLeave()) return;
  leave();
  leave = () => {};
  const me = ++visit;
  let s;
  try { s = await (await fetch("/api/session")).json(); }
  catch {
    if (me !== visit) return;
    app.replaceChildren(h("main", {}, h("h1", {}, "Can't reach the machine"), h("p", {}, "It may be restarting. This page will keep trying.")));
    const t = setTimeout(route, 3000);
    leave = () => clearTimeout(t);
    return;
  }
  if (me !== visit) return;
  person = s.me || null;
  const [, page, id, tab, ...rest] = location.hash.split("/");
  if (page === "join" && id && !s.needsSetup) return joinPage(id);
  if (s.needsSetup) return setupPage(s.resetting);
  if (!s.signedIn) return loginPage(s.onePerson);
  if (page === "new" && atLeast("admin")) return createPage();
  if (page === "system") return systemPage();
  if (page === "backups" && atLeast("admin")) return backupsPage();
  if (page === "people" && atLeast("owner")) return peoplePage();
  if (page === "account") return accountPage();
  if (page === "server" && id) return serverPage(id, tab || "console", rest.map(decodeURIComponent).join("/"));
  homePage();
}

// every runs fn now and then ms after each run finishes, until the page is
// left. While the tab is hidden or the phone locked it stops asking, and asks
// at once when the page is shown again. fn gets a function that says whether
// its answer is still wanted.
function every(ms, fn) {
  let on = true, t, running = false, due = false;
  const run = async () => {
    clearTimeout(t);
    if (!on) return;
    if (document.hidden) { due = true; return; }
    if (running) return;
    running = true, due = false;
    try { await fn(() => on); } finally { running = false; }
    if (on) t = setTimeout(run, ms);
  };
  const shown = () => { if (!document.hidden && due) run(); };
  document.addEventListener("visibilitychange", shown);
  const before = leave;
  leave = () => { on = false; clearTimeout(t); document.removeEventListener("visibilitychange", shown); before(); };
  run();
}

function poll(fn) {
  every(2000, async wanted => {
    try { const o = await api("GET", "/overview"); noteHost(o.system); if (wanted()) fn(o); } catch (e) { if (wanted()) fn(null, e); }
  });
}

function gate(title, intro, fields, button, submit) {
  const err = h("p.error", { role: "alert", hidden: true });
  const go = h("button.primary", { type: "submit" }, button);
  const form = h("form", {
    onsubmit: async e => {
      e.preventDefault();
      err.hidden = true;
      go.disabled = true;
      try { await submit(); route(); } catch (x) { err.textContent = x.message; err.hidden = false; }
      go.disabled = false;
    },
  }, h("h1", {}, title), intro && h("p", {}, intro), ...fields, err, h("div", {}, go));
  const n = innerWidth < 700 ? 18 : 40;
  const slots = Array.from({ length: n }, (_, i) => ({ colors: i % 9 === 4 ? groupColors[1] : rockColors, up: i % 9 === 4 || i % 7 === 2 }));
  app.replaceChildren(h("div.gate", {}, form, bed(slots)));
  form.querySelector("input:not([hidden])").focus();
}

const nameInput = (value, auto) => h("input", { name: "username", value: value || "", required: true, maxLength: 32, autocomplete: auto, spellcheck: false });

// setupPage claims a new machine, or, after P on its screen, sets a new
// password for its owner. Either way the code on the screen proves it.
function setupPage(resetting) {
  document.title = resetting ? "New owner password" : "Set up BasaltOS";
  const code = h("input.code", { required: true, autocomplete: "off", spellcheck: false, maxLength: 12 });
  const name = nameInput("", "username");
  name.required = false;
  name.placeholder = resetting ? "Keep the owner's name" : "Owner";
  const pw = h("input", { type: "password", required: true, minLength: 10, autocomplete: "new-password" });
  const again = h("input", { type: "password", required: true, autocomplete: "new-password" });
  gate(resetting ? "Set a new owner password" : "Set up this machine",
    resetting ? "The reset code is on the screen attached to the machine. This also turns off two-step sign-in for the owner. Everyone else keeps their own password." : "The setup code is on the screen attached to it. That proves the machine is yours.", [
    h("label", {}, h("span", {}, resetting ? "Reset code" : "Setup code"), code),
    h("label", {}, h("span", {}, "Your name"), name, h("p.hint", {}, resetting ? "Leave it empty to keep the name you had." : "What you'll sign in with. You can add other people later.")),
    h("label", {}, h("span", {}, "New password"), pw, h("p.hint", {}, "At least 10 characters.")),
    h("label", {}, h("span", {}, "Repeat the password"), again),
  ], resetting ? "Set password" : "Finish setup", async () => {
    if (pw.value !== again.value) throw new Error("The two passwords don't match.");
    await api("POST", "/setup", { code: code.value, name: name.value, password: pw.value, zone: zone() });
  });
}

// loginPage leaves the name out while only one person can sign in, so the
// first owner signs in just as they did before there could be more.
function loginPage(onePerson) {
  document.title = "Sign in to BasaltOS";
  const name = nameInput(localStorage.getItem("basalt-name"), "username");
  const pw = h("input", { type: "password", required: true, autocomplete: "current-password" });
  // The code box shows only once the password is right and a code is needed.
  const code = h("input.code", { autocomplete: "one-time-code", inputmode: "numeric", spellcheck: false, maxLength: 12 });
  const codeRow = h("label", { hidden: true }, h("span", {}, "Code"), code,
    h("p.hint", {}, "The six digits your authenticator app shows for BasaltOS, or one of your recovery codes."));
  if (onePerson) { name.required = false; name.hidden = true; }
  gate("Sign in", null, [h("label", { hidden: onePerson }, h("span", {}, "Name"), name), h("label", {}, h("span", {}, "Password"), pw,
    h("p.hint", {}, "Forgot it? Ask an owner of this machine for a new-password link. An owner can press P on the machine's own keyboard.")), codeRow],
    "Sign in", async () => {
      try {
        await api("POST", "/login", { name: onePerson ? "" : name.value, password: pw.value, code: codeRow.hidden ? "" : code.value, zone: zone() });
      } catch (x) {
        if (x.data && x.data.needCode) {
          const first = codeRow.hidden;
          codeRow.hidden = false;
          code.required = true;
          code.value = "";
          code.focus();
          if (first) throw new Error("Two-step sign-in is on. Enter the code from your authenticator app.");
        }
        throw x;
      }
      try { if (!onePerson) localStorage.setItem("basalt-name", name.value); } catch {}
    });
  if (!onePerson && name.value) pw.focus();
}

function shell(title, ...content) {
  document.title = title + " on BasaltOS";
  app.replaceChildren(
    h("header.top", {},
      h("a.brand", { href: "#/" }, h("img", { src: "icon.svg", alt: "" }), "BasaltOS"),
      h("nav", {}, h("a", { href: "#/" }, "Servers"), atLeast("admin") && h("a", { href: "#/backups" }, "Backups"),
        h("a", { href: "#/system" }, "System"), atLeast("owner") && h("a", { href: "#/people" }, "People")),
      h("div.who", {}, person && h("a.quiet", { href: "#/account", title: "Your name and password" }, person.name),
        h("button.quiet", { onclick: async () => { await api("POST", "/logout"); route(); } }, "Sign out"))),
    h("main", {}, ...content));
}

// ask is confirmBox for when the answer is needed on the spot.
function ask(title, text, action) {
  return new Promise(done => {
    let yes = false;
    confirmBox(title, text, action, false, async () => { yes = true; }).addEventListener("close", () => done(yes));
  });
}

// askText asks for one line of text, and keeps the box open if run fails.
function askText(title, label, value, action, run) {
  const box = confirmBox(title, "", action, false, () => run(input.value.trim()));
  const input = h("input", { value, required: true, autocomplete: "off", spellcheck: false, maxLength: 200 });
  box.querySelector("p").replaceWith(h("label", {}, h("span", {}, label), input));
  input.focus();
  const dot = value.lastIndexOf(".");
  input.setSelectionRange(0, dot > 0 ? dot : value.length);
}

function confirmBox(title, text, action, typeName, run) {
  const err = h("p.error", { role: "alert", hidden: true });
  const name = h("input", { autocomplete: "off", spellcheck: false });
  const go = h(typeName ? "button.danger" : "button.primary", { type: "submit", disabled: !!typeName }, action);
  name.addEventListener("input", () => { go.disabled = name.value !== typeName; });
  const box = h("dialog", { onclose: () => box.remove() }, h("form", {
    onsubmit: async e => {
      e.preventDefault();
      go.disabled = true;
      try { await run(); box.close(); } catch (x) { err.textContent = x.message; err.hidden = false; go.disabled = false; }
    },
  }, h("h2", {}, title), h("p", {}, text),
    typeName && h("label", {}, h("span", {}, "Type " + typeName + " to confirm"), name), err,
    h("div.row", {}, go, h("button", { type: "button", onclick: () => box.close() }, "Cancel"))));
  document.body.append(box);
  box.showModal();
  return box;
}

function homePage() {
  const bedBox = h("div"), key = h("div.bed-key"), facts = h("dl.facts"), list = h("div"), err = h("p.error", { role: "alert" });
  const add = h("a.button.primary", { href: "#/new", hidden: true }, "New server");
  shell("Servers", atLeast("owner") && checklistSection(), h("h1", {}, "Memory"), err, bedBox, key, facts, h("div.listhead", {}, h("h2", {}, "Servers"), add), list);
  let drawn = "", listed = "";
  poll((o, e) => {
    setText(err, e ? e.message : o.system.firewallDown ? "The firewall is not working, so ports that plugins open can be reached by anyone on your network. Restart the machine, and report this if it comes back." : "");
    if (!o) return;
    const { system: sys, servers } = o;
    const sig = JSON.stringify([innerWidth < 700, sys.memTotalMB, servers.map(s => [s.id, s.name, s.reservedMB])]);
    if (sig !== drawn) {
      drawn = sig;
      const m = memorySlots(sys, servers);
      bedBox.replaceChildren(bed(m.slots));
      key.replaceChildren(...m.key.map(([c, t]) => { const i = h("i"); i.style.background = c; return h("span", {}, i, t); }));
    }
    const fact = (k, v) => h("div", {}, h("dt", {}, k), h("dd", {}, v));
    facts.replaceChildren(fact("Processor", sys.cpuPercent + "% of " + sys.cores + (sys.cores === 1 ? " core" : " cores")),
      fact("Storage", gb(sys.diskFreeMB) + " free of " + gb(sys.diskTotalMB)), fact("On for", duration(sys.uptimeSeconds)),
      h("div", {}, h("a", { href: "#/system" }, "More about this machine")));
    add.hidden = !servers.length || !atLeast("admin");
    const ls = JSON.stringify(servers.map(s => [s.id, s.name, stateText(s), s.message]));
    if (ls === listed) return; // leave the list alone so focus and clicks survive
    listed = ls;
    if (!servers.length) {
      list.replaceChildren(!atLeast("admin") ? h("div.empty", {}, h("p", {}, "No servers have been given to you yet. Ask an owner of this machine."))
        : h("div.empty", {}, h("p", {}, "No servers yet. Pick a version and how much memory it gets, and BasaltOS downloads and starts it for you."),
          h("a.button.primary", { href: "#/new" }, "Create your first server")));
      return;
    }
    list.replaceChildren(h("ul.servers", {}, servers.map(s => h("li", {}, h("a", { href: "#/server/" + s.id },
      h("span", {}, h("b", {}, s.name), " ", h("span.kind", {}, kinds[s.kind] + " " + s.version)),
      h("span.state." + s.status, {}, stateText(s)),
      h("span.where", {}, s.status === "running" ? joinAddress(s.port) : ""),
      s.message && h("span.msg", {}, s.message))))));
  });
}

async function createPage() {
  const me = visit;
  let sys;
  try { sys = (await api("GET", "/overview")).system; } catch (e) { toast(e.message); return; }
  if (me !== visit) return;
  const name = h("input", { required: true, maxLength: 40, autocomplete: "off", placeholder: "Friday survival" });
  const ver = h("select", { required: true });
  const verHint = h("p.hint", {});
  const start = Math.min(sys.maxHeapMB, Math.max(sys.minHeapMB, Math.min(4096, Math.floor(sys.maxHeapMB / 2 / 256) * 256)));
  const mem = h("input", { type: "range", min: sys.minHeapMB, max: sys.maxHeapMB, step: 256, value: start });
  const memText = h("span", {});
  const showMem = () => setText(memText, "Memory: " + gb(+mem.value));
  mem.addEventListener("input", showMem);
  showMem();
  const eula = h("input", { type: "checkbox", required: true });
  let reach = "home";
  const err = h("p.error", { role: "alert", hidden: true });
  const go = h("button.primary", { type: "submit" }, "Create server");
  const port = h("input.short", { type: "number", min: 1024, max: 65535, placeholder: "Automatic" });

  const memHint = h("p.hint", {}, "Held for this server while it runs, plus some extra for Java itself. 2 to 4 GB suits a few friends.");
  let kind = "paper", versions = [], pack = null;
  const explain = () => {
    const v = versions.find(x => x.id === ver.value);
    setText(verHint, v && ["alpha", "beta"].includes(v.channel)
      ? kinds[kind] + " only has " + v.channel + " builds for " + v.id + " so far. Keep backups, or pick a stable version." : "");
  };

  // A modpack's server files are read before anything is created, so the
  // person sees what BasaltOS found in them.
  const packFile = h("input", { type: "file", accept: ".zip,application/zip" });
  const packText = h("p.hint", {}, "The server files zip from the modpack's page, for example its CurseForge Files tab. Not the version for players.");
  const verRow = h("label", {}, h("span", {}, "Minecraft version"), ver, verHint);
  const packRow = h("label", { hidden: true }, h("span", {}, "Server files"), packFile, packText);
  packFile.addEventListener("change", async () => {
    const f = packFile.files[0];
    pack = null;
    go.disabled = true;
    if (!f) return;
    setText(packText, "Uploading " + f.name + "...");
    try {
      const info = await upload("POST", "/packs?name=" + encodeURIComponent(f.name), f, p => setText(packText, "Uploading " + f.name + ": " + p + "%"));
      pack = info;
      setText(packText, kinds[info.kind] + (info.loader ? " " + info.loader : "") + " for Minecraft " + info.version +
        ", with " + info.mods + (info.mods === 1 ? " mod." : " mods.") + " BasaltOS downloads " + kinds[info.kind] + " itself.");
      if (!name.value && info.name) name.value = info.name;
      // Big packs need room; All the Mods asks for 8 to 12 GB.
      const want = Math.min(sys.maxHeapMB, Math.max(+mem.value, 8192));
      if (+mem.value < want) { mem.value = want; showMem(); }
      go.disabled = false;
    } catch (e) {
      packFile.value = "";
      setText(packText, e.message);
    }
  });
  ver.addEventListener("change", explain);
  const loadVersions = async () => {
    const want = kind;
    ver.disabled = go.disabled = true;
    ver.replaceChildren(h("option", {}, "Loading versions..."));
    try {
      const list = await api("GET", "/versions/" + want);
      if (want !== kind) return;
      versions = list;
      ver.replaceChildren(...list.map(v => h("option", { value: v.id, selected: v.default },
        v.id + (["alpha", "beta"].includes(v.channel) ? " (" + v.channel + ")" : ""))));
      ver.disabled = go.disabled = false;
      explain();
    } catch (e) {
      if (want !== kind) return;
      ver.replaceChildren(h("option", {}, "Versions unavailable"));
      setText(verHint, "Couldn't load the version list: " + e.message);
    }
  };
  const choice = (id, title, text) => h("label.choice", {}, h("input", { type: "radio", name: "kind", checked: id === kind,
    onchange: () => {
      kind = id;
      verRow.hidden = kind === "pack";
      setText(memHint, "Held for this server while it runs, plus some extra for Java itself. " +
        (["pack", "neoforge", "forge"].includes(kind) ? "Big modpacks such as All the Mods want 8 to 12 GB." : "2 to 4 GB suits a few friends."));
      packRow.hidden = kind !== "pack";
      if (kind === "pack") go.disabled = !pack; else loadVersions();
    } }), h("span", {}, h("b", {}, title), h("span.hint", {}, text)));

  shell("New server", h("a.back", { href: "#/" }, "Back to servers"), h("h1", {}, "New server"), h("form.page", {
    onsubmit: async e => {
      e.preventDefault();
      err.hidden = true;
      go.disabled = true;
      try {
        const r = await api("POST", "/servers", kind === "pack"
          ? { name: name.value, pack: pack && pack.id, memoryMB: +mem.value, port: +port.value, public: reach === "router", relay: reach === "relay", eula: eula.checked }
          : { name: name.value, kind, version: ver.value, memoryMB: +mem.value, port: +port.value, public: reach === "router", relay: reach === "relay", eula: eula.checked });
        location.hash = "#/server/" + r.id;
      } catch (x) { err.textContent = x.message; err.hidden = false; go.disabled = false; }
    },
  },
    h("label", {}, h("span", {}, "Name"), name),
    h("fieldset", {}, h("legend", {}, "Server type"),
      choice("paper", "Paper", "Faster than vanilla and runs plugins. Right for most servers."),
      choice("purpur", "Purpur", "Paper with many more settings to change. Runs the same plugins."),
      choice("fabric", "Fabric", "Runs Fabric mods. Players usually need matching mods."),
      choice("quilt", "Quilt", "Runs Quilt mods and most Fabric mods."),
      choice("neoforge", "NeoForge", "Runs NeoForge mods. Players need the same mods."),
      choice("forge", "Forge", "Runs Forge mods, as many older modpacks do. Players need the same mods."),
      choice("pack", "Modpack", "Upload a modpack's server files, such as All the Mods from CurseForge."),
      choice("vanilla", "Vanilla", "The unmodified server, straight from Mojang.")),
    verRow, packRow,
    h("label", {}, memText, mem, memHint),
    h("label", {}, h("span", {}, "Port"), port, h("p.hint", {}, "Leave empty for the next free one, starting at 25565. Players can leave 25565 out of the address.")),
    reachChoice("reach", reach, id => { reach = id; }),
    h("label.check", {}, eula, h("span.hint", {}, "I have read and accept the ",
      h("a", { href: "https://aka.ms/MinecraftEULA", target: "_blank", rel: "noopener" }, "Minecraft End User License Agreement"), ".")),
    err, h("div.row", {}, go, h("a.button", { href: "#/" }, "Cancel"))));
  name.focus();
  loadVersions();
}

// The page is plain HTTP on your own network, where browsers switch off the
// modern clipboard call, so fall back to the older one.
async function copyText(el, said = "Address copied") {
  try { await navigator.clipboard.writeText(el.textContent); }
  catch {
    getSelection().selectAllChildren(el);
    if (!document.execCommand("copy")) { toast("Select the address and copy it by hand."); return; }
    getSelection().removeAllRanges();
  }
  toast(said);
}

addEventListener("hashchange", route);
route();
