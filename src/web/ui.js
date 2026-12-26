"use strict";

// The pieces pages are built from: a panel with a clear edge, a short state
// beside its title, and settings shown as rows that open in place.

// panel is one section of a page. side() sets what shows beside the title,
// such as a chip saying whether it's on.
function panel(title, ...body) {
  const side = h("span.panelside");
  const el = h("section.panel", {}, h("header.panelhead", {}, h("h2", {}, title), side), h("div.panelbody", {}, ...body));
  el.side = (...what) => side.replaceChildren(...what.flat().filter(x => x != null && x !== false && x !== ""));
  el.body = el.lastChild;
  return el;
}

// panelize turns a section that starts with its h2 into a panel, in place,
// so code holding the section or what's in it keeps working.
function panelize(sec, ...side) {
  const title = sec.querySelector(":scope > h2");
  const sideEl = h("span.panelside", {}, ...side);
  const body = h("div.panelbody", {}, ...[...sec.childNodes].filter(n => n !== title));
  sec.replaceChildren(h("header.panelhead", {}, title || h("h2"), sideEl), body);
  sec.classList.add("panel");
  sec.body = body;
  sec.side = (...what) => sideEl.replaceChildren(...what.flat().filter(x => x != null && x !== false && x !== ""));
  return sec;
}

// rowsPanel is a panel whose body is a list of setting rows.
function rowsPanel(title, ...rows) {
  const el = panel(title, ...rows);
  el.body.classList.add("rowlist");
  return el;
}

// chip is a short state: on (moss), warn (lichen), bad (rust), or plain.
function chip(text, kind) { return h("span.chip" + (kind ? "." + kind : ""), {}, text); }

// setting is one row: what it is, what it's set to now, and either a Change
// button that opens its controls under it, or an action of its own.
// opts: edit (the controls, built once), label (instead of "Change"),
// href or onclick (an action in place of opening).
function setting(name, opts = {}) {
  const value = h("span.value");
  const edit = h("div.rowedit", { hidden: true }, ...[opts.edit].flat().filter(Boolean));
  let label = opts.label || "Change";
  let act = h("span");
  if (opts.edit) {
    act = h("button.link", { type: "button", "aria-expanded": "false" }, label);
    act.addEventListener("click", () => el.open(edit.hidden));
  } else if (opts.href) act = h("a", { href: opts.href }, label);
  else if (opts.onclick) act = h("button.link", { type: "button", onclick: opts.onclick }, label);
  const row = h("div.setting", {}, h("span.name", {}, name), value, act);
  const el = h("div.settingwrap", {}, row, edit);
  el.set = (text, kind) => {
    const cls = "value" + (kind ? " " + kind : "");
    if (value.className !== cls) value.className = cls;
    setText(value, text);
  };
  el.open = show => {
    edit.hidden = !show;
    el.classList.toggle("open", show);
    act.setAttribute("aria-expanded", String(show));
    setText(act, show ? "Close" : label);
    if (show) { const f = edit.querySelector("input:not([type=hidden]):not([disabled]), select, textarea"); if (f && !f.closest("[hidden]")) f.focus({ preventScroll: true }); }
  };
  el.action = act;
  // relabel changes what the closed button says, such as Set up to Change.
  el.relabel = text => { label = text; if (edit.hidden) setText(act, text); };
  return el;
}

// onOff is the value text for a switch, with its colour.
function onOff(on, onText = "On", offText = "Off") { return [on ? onText : offText, on ? "on" : ""]; }
