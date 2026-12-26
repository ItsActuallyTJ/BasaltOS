"use strict";

// Small line charts of the last ten minutes, and the System page they live on.

const line1 = "#00909a", line2 = "#b5622f";

// chart draws one or two series that share a unit. Lines are drawn stretched
// to fit; all text is ordinary HTML on top, so it never distorts.
// opts: title, unit(value) to text, top (fixed maximum), names
function chart(opts) {
  const names = opts.names || [opts.title], colors = [line1, line2];
  const svg = document.createElementNS(SVG, "svg");
  svg.setAttribute("viewBox", "0 0 100 100");
  svg.setAttribute("preserveAspectRatio", "none");
  svg.setAttribute("aria-hidden", "true");
  const mk = (tag, attrs) => { const e = document.createElementNS(SVG, tag); for (const k in attrs) e.setAttribute(k, attrs[k]); svg.append(e); return e; };
  for (const y of [0, 50, 100]) mk("path", { d: `M0 ${y}H100`, class: "grid" });
  const area = names.length === 1 ? mk("path", { fill: line1, "fill-opacity": .13 }) : null;
  const paths = names.map((_, i) => mk("path", { class: "line", stroke: colors[i] }));
  const now = h("span.now"), topLabel = h("span.top-label"), cursor = h("div.cursor", { hidden: true }), tip = h("div.tip", { hidden: true });
  const plot = h("div.plot", { tabIndex: 0, role: "img" }, topLabel, cursor, tip);
  plot.prepend(svg);
  const el = h("figure.chart", {}, h("figcaption", {}, h("b", {}, opts.title), now),
    names.length > 1 && h("div.legend", {}, names.map((n, i) => { const k = h("i"); k.style.background = colors[i]; return h("span", {}, k, n); })), plot,
    h("div.axis", {}, h("span", {}, "10 min ago"), h("span", {}, "now")));
  let data = names.map(() => []), every = 2, at = null;
  const slots = 300;
  const nice = v => opts.unit === rate && v > 1000 ? 1024 * round(v / 1024) : round(v);
  const round = v => { const p = 10 ** Math.floor(Math.log10(v)); return [1, 2, 5, 10].map(m => m * p).find(m => m >= v); };
  const hover = () => {
    const n = data[0].length;
    if (at === null || !n) { cursor.hidden = tip.hidden = true; return; }
    const i = Math.max(0, Math.min(n - 1, Math.round(at * (slots - 1)) - (slots - n)));
    const x = (slots - n + i) / (slots - 1) * 100, ago = (n - 1 - i) * every;
    cursor.hidden = tip.hidden = false;
    cursor.style.left = x + "%";
    tip.style.left = x + "%";
    tip.style.transform = x > 60 ? "translateX(calc(-100% - 8px))" : "translateX(8px)";
    tip.replaceChildren(h("div", {}, ago < 5 ? "Now" : ago < 60 ? ago + " s ago" : Math.round(ago / 60) + " min ago"),
      ...data.map((d, k) => h("div", {}, names.length > 1 ? names[k] + " " : "", h("b", {}, opts.unit(d[i])))));
  };
  const point = e => { const r = plot.getBoundingClientRect(); at = (e.clientX - r.left) / r.width; hover(); };
  plot.addEventListener("pointermove", point);
  plot.addEventListener("pointerdown", point); // a tap on a phone shows the reading and leaves it up
  plot.addEventListener("pointerleave", e => { if (e.pointerType !== "touch") { at = null; hover(); } });
  plot.addEventListener("blur", () => { at = null; hover(); });
  plot.addEventListener("keydown", e => {
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    at = Math.max(0, Math.min(1, (at ?? 1) + (e.key === "ArrowLeft" ? -.02 : .02)));
    hover();
  });
  el.update = (series, seconds, top) => {
    data = series;
    every = seconds;
    const peak = Math.max(...series.map(d => d.length ? Math.max(...d) : 0));
    const max = top || opts.top || nice(Math.max(peak * 1.1, opts.least || 1));
    series.forEach((d, k) => {
      const pts = d.map((v, i) => ((slots - d.length + i) / (slots - 1) * 100).toFixed(2) + " " + (100 - Math.min(1, v / max) * 100).toFixed(2));
      paths[k].setAttribute("d", pts.length ? "M" + pts.join("L") : "");
      if (area) area.setAttribute("d", pts.length ? `M${pts[0].split(" ")[0]} 100L${pts.join("L")}L100 100Z` : "");
    });
    setText(topLabel, opts.unit(max));
    const last = series.map(d => d.length ? opts.unit(d[d.length - 1]) : "");
    setText(now, names.length > 1 ? last.join(" / ") : last[0]);
    plot.setAttribute("aria-label", opts.title + ", last ten minutes. " + names.map((n, i) => (names.length > 1 ? n + " now " : "Now ") + last[i]).join(", ") + ". Peak " + opts.unit(peak) + ".");
    hover();
  };
  return el;
}

// timeChart draws one series over a day or a week, with gaps where the
// server wasn't running. update(values, step seconds, from Unix seconds, top).
// opts: title, unit, top, least, low (the lowest matters, not the peak)
function timeChart(opts) {
  const svg = document.createElementNS(SVG, "svg");
  svg.setAttribute("viewBox", "0 0 100 100");
  svg.setAttribute("preserveAspectRatio", "none");
  svg.setAttribute("aria-hidden", "true");
  const mk = (tag, attrs) => { const e = document.createElementNS(SVG, tag); for (const k in attrs) e.setAttribute(k, attrs[k]); svg.append(e); return e; };
  for (const y of [0, 50, 100]) mk("path", { d: `M0 ${y}H100`, class: "grid" });
  // A shaded area reads as "how much"; for a speed that should stay at the top it only hides the dips.
  const area = mk("path", { fill: line1, "fill-opacity": opts.low ? 0 : .13 }), path = mk("path", { class: "line", stroke: line1 });
  const peakText = h("span.now"), topLabel = h("span.top-label"), cursor = h("div.cursor", { hidden: true }), tip = h("div.tip", { hidden: true });
  const plot = h("div.plot", { tabIndex: 0, role: "img" }, topLabel, cursor, tip);
  plot.prepend(svg);
  const from = h("span"), to = h("span", {}, "now");
  const el = h("figure.chart", {}, h("figcaption", {}, h("b", {}, opts.title), peakText), plot, h("div.axis", {}, from, to));
  let data = [], step = 300, start = 0, at = null;
  const round = v => { const p = 10 ** Math.floor(Math.log10(v)); return [1, 2, 5, 10].map(m => m * p).find(m => m >= v); };
  const time = i => new Date((start + i * step) * 1000).toLocaleString([], step > 600 ? { weekday: "short", hour: "numeric", minute: "2-digit" } : { hour: "numeric", minute: "2-digit" });
  const hover = () => {
    const n = data.length;
    if (at === null || !n) { cursor.hidden = tip.hidden = true; return; }
    const i = Math.max(0, Math.min(n - 1, Math.round(at * (n - 1))));
    const x = i / (n - 1) * 100, v = data[i];
    cursor.hidden = tip.hidden = false;
    cursor.style.left = tip.style.left = x + "%";
    tip.style.transform = x > 60 ? "translateX(calc(-100% - 8px))" : "translateX(8px)";
    tip.replaceChildren(h("div", {}, time(i)), h("div", {}, v === null ? "Not running" : h("b", {}, opts.unit(v))));
  };
  const point = e => { const r = plot.getBoundingClientRect(); at = (e.clientX - r.left) / r.width; hover(); };
  plot.addEventListener("pointermove", point);
  plot.addEventListener("pointerdown", point); // a tap on a phone shows the reading and leaves it up
  plot.addEventListener("pointerleave", e => { if (e.pointerType !== "touch") { at = null; hover(); } });
  plot.addEventListener("blur", () => { at = null; hover(); });
  plot.addEventListener("keydown", e => {
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    at = Math.max(0, Math.min(1, (at ?? 1) + (e.key === "ArrowLeft" ? -1 : 1) / Math.max(1, data.length - 1)));
    hover();
  });
  el.update = (values, seconds, first, top) => {
    data = values; step = seconds; start = first;
    const known = values.filter(v => v !== null), peak = known.length ? Math.max(...known) : 0;
    const max = top || opts.top || round(Math.max(peak * 1.1, opts.least || 1));
    const n = values.length, y = v => (100 - Math.min(1, v / max) * 100).toFixed(2), x = i => (i / (n - 1) * 100).toFixed(2);
    // Each run of known values is its own piece; a lone point is a short dash.
    let line = "", fill = "";
    for (let i = 0; i < n; i++) {
      if (values[i] === null) continue;
      let j = i;
      while (j + 1 < n && values[j + 1] !== null) j++;
      const pts = [];
      for (let k = i; k <= j; k++) pts.push(x(k) + " " + y(values[k]));
      if (i === j) pts.push((+x(i) + 100 / (n - 1) / 2).toFixed(2) + " " + y(values[i]));
      line += "M" + pts.join("L");
      fill += `M${pts[0].split(" ")[0]} 100L${pts.join("L")}L${pts[pts.length - 1].split(" ")[0]} 100Z`;
      i = j;
    }
    path.setAttribute("d", line);
    area.setAttribute("d", fill);
    setText(topLabel, opts.unit(max));
    setText(peakText, known.length ? (opts.low ? "Lowest " + opts.unit(Math.min(...known)) : "Peak " + opts.unit(peak)) : "");
    setText(from, step > 600 ? "7 days ago" : "24 hours ago");
    plot.setAttribute("aria-label", opts.title + (step > 600 ? ", last 7 days. " : ", last 24 hours. ") +
      (known.length ? (opts.low ? "Lowest " + opts.unit(Math.min(...known)) : "Peak " + opts.unit(peak)) + "." : "The server didn't run."));
    hover();
  };
  return el;
}

const percent = v => Math.round(v) + "%";
const megabytes = v => gb(Math.round(v));
const rate = v => v < 1000 ? (v < 10 ? v.toFixed(1) : Math.round(v)) + " KB/s" : (v / 1024).toFixed(1) + " MB/s";

// pollPath asks for path now and every few seconds until the page is left.
// sampleFeed keeps a page's copy of a chart's samples, so each poll asks only
// for the ones it doesn't have yet. The machine says when to start over.
function sampleFeed(base) {
  let have = null, seq = 0, from = "";
  return {
    path: () => have ? base + "?after=" + seq + "&from=" + encodeURIComponent(from) : base,
    merge(d) {
      if (!d.feed || d.feed.full || !have) have = d.history;
      else for (const k in d.history) have[k] = (have[k] || []).concat(d.history[k]).slice(-300);
      if (d.feed) { seq = d.feed.seq; from = d.feed.from; }
      d.history = have;
    },
  };
}

function pollPath(path, seconds, fn) {
  every(seconds * 1000, async wanted => {
    try { const d = await api("GET", typeof path === "function" ? path() : path); if (wanted()) fn(d); } catch (e) { if (wanted()) fn(null, e); }
  });
}

// table builds a list of facts, leaving out the ones nobody knows.
function factTable(rows) {
  return h("dl.table", {}, rows.filter(r => r[1] && r[1].length !== 0).map(([k, v]) => h("div", {}, h("dt", {}, k), h("dd", {}, ...[v].flat().map(x => h("div", {}, x))))));
}

function systemPage() {
  const err = h("p.error", { role: "alert" });
  const cpu = chart({ title: "Processor", unit: percent, top: 100 });
  const mem = chart({ title: "Memory", unit: megabytes });
  const net = chart({ title: "Network", unit: rate, names: ["In", "Out"], least: 10 });
  const disk = chart({ title: "Disk", unit: rate, names: ["Read", "Written"], least: 100 });
  const cores = h("div.cores"), hard = h("div"), soft = h("div"), where = h("div");
  const power = (action, label, text) => h("button", {
    onclick: () => confirmBox(label + "?", text, label, false, async () => {
      await api("POST", "/system/" + action);
      toast("Saving worlds first. This can take a minute.");
    }),
  }, label);
  // Restarting the machine and changing its network, updates and alerts are the owner's.
  const owner = atLeast("owner");
  shell("System", h("div.serverhead", {}, h("h1", {}, "System"), owner && h("div.actions", {},
    power("reboot", "Restart machine", "Every world is saved first. Players are disconnected, and servers that are running come back by themselves."),
    power("poweroff", "Shut down machine", "Every world is saved first. You'll need to press the power button to turn it on again."))), err, h("div.charts", {}, cpu, mem, net, disk),
    h("section", {}, h("h2", {}, "Processor threads"), cores),
    h("div.columns", {}, h("section", {}, h("h2", {}, "Hardware"), hard), h("section", {}, h("h2", {}, "BasaltOS"), soft), h("section", {}, h("h2", {}, "Network"), where)),
    owner && h("div.columns", {}, h("section.wifi", {}, h("h2", {}, "Wi-Fi"), wifiSection()), h("section", {}, h("h2", {}, "Tailscale"), tailscaleSection()),
      h("section", {}, h("h2", {}, "Updates"), updatesSection())),
    owner && h("section", {}, h("h2", {}, "Discord alerts"), alertsSection()),
    owner && h("section", {}, h("h2", {}, "SFTP"), sftpSection()), owner && checklistReturn());
  let drawn = "";
  const feed = sampleFeed("/machine");
  pollPath(feed.path, 2, (m, e) => {
    setText(err, e ? e.message : "");
    if (!m) return;
    feed.merge(m);
    const s = m.system, w = m.hardware, p = m.history;
    cpu.update([p.cpu], m.every);
    mem.update([p.memory], m.every, s.memTotalMB);
    net.update([p.netIn, p.netOut], m.every);
    disk.update([p.diskIn, p.diskOut], m.every);
    while (cores.childElementCount > m.cores.length) cores.lastChild.remove();
    m.cores.forEach((v, i) => {
      const c = cores.children[i] || cores.appendChild(h("div.core", {}, h("i"), h("span")));
      c.firstChild.style.height = Math.max(2, v) + "%";
      setText(c.lastChild, percent(v));
      c.setAttribute("aria-label", "Thread " + (i + 1) + ": " + percent(v));
    });
    const sig = JSON.stringify([w, s.addresses, s.address, s.diskFreeMB >> 8, Math.floor(s.uptimeSeconds / 60), m.load]);
    if (sig === drawn) return; // so text can be selected and copied
    drawn = sig;
    hard.replaceChildren(factTable([
      ["Machine", w.virtual ? (w.machine ? w.machine + " (virtual machine)" : "Virtual machine") : w.machine],
      ["Mainboard", w.board], ["Firmware", w.firmware],
      ["Processor", w.cpu], ["Cores", w.cores + (w.cores === 1 ? " core, " : " cores, ") + w.threads + (w.threads === 1 ? " thread" : " threads") + (w.mhz ? ", up to " + (w.mhz / 1000).toFixed(1) + " GHz" : "")],
      ["Memory", [gb(s.memTotalMB) + " usable", ...w.memory.map(x => [x.slot && x.slot + ":", gb(x.sizeMB), x.type, x.speed && x.speed + " MT/s", x.maker].filter(Boolean).join(" "))]],
      ["Disks", w.disks.map(x => [x.model || x.name, "(" + x.kind + ", " + gb(x.sizeMB) + ")"].join(" "))],
      ["Temperature", w.temps.map(x => x.name + " " + x.celsius + " °C")],
    ]));
    soft.replaceChildren(factTable([
      ["Version", s.version], ["Based on", "Debian 13, Linux " + w.kernel], ["Java", w.java.join(" and ")],
      ["On for", duration(s.uptimeSeconds)], ["Load", m.load.map(x => x.toFixed(2)).join(", ") + " (1, 5 and 15 min)"],
      ["Space for worlds", gb(s.diskFreeMB) + " free of " + gb(s.diskTotalMB)],
    ]));
    where.replaceChildren(factTable([
      ["This page", s.address ? "http://" + s.address : location.origin],
      s.tlsPort && !s.address && location.protocol !== "https:" && ["Secure page", "https://" + location.hostname + (s.tlsPort === 443 ? "" : ":" + s.tlsPort) +
        " (your browser warns the first time, because this machine made its own certificate)"],
      ...w.networks.map(n => [n.wireless ? n.name + " (Wi-Fi)" : n.name, [...(n.up ? n.addresses : ["Not connected"]), [n.speed && (n.speed >= 1000 ? n.speed / 1000 + " Gbit/s" : n.speed + " Mbit/s"), n.mac].filter(Boolean).join(", ")]]),
      ["Name", s.address || s.behindNAT ? "" : s.hostname + ".local"],
    ]));
  });
}
