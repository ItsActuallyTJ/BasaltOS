"use strict";

// The Wi-Fi part of the System page. Passwords go into a dialog, so the list
// can keep refreshing underneath without losing what was typed.

function wifiSection() {
  const status = h("p"), err = h("p.error", { role: "alert" }), list = h("div"), saved = h("div");
  const body = h("div", {}, list,
    h("div.row.wifibar", {}, h("button.small", { onclick: () => joinBox(null, last) }, "Join a hidden network")),
    h("h3", {}, "Saved networks"), saved);
  let last = null, drawn = "";
  pollPath("/wifi", 3, (st, e) => {
    if (e) { setText(err, e.message); return; }
    last = st;
    const sig = JSON.stringify(st);
    if (sig === drawn) return; // so a button isn't swapped out under the pointer
    drawn = sig;
    setText(err, st.problem ? "" : st.error);
    body.hidden = !!st.problem;
    setText(status, st.problem || (st.joining ? "Joining " + st.joining + "..." : st.connected ? "Connected to " + st.connected + "." : "Not connected."));
    list.replaceChildren(!st.networks.length ? h("p.hint", {}, "Looking for networks...") : h("ul.rows", {}, st.networks.map(n => h("li", {},
      h("span.grow", {}, h("b", {}, n.name), wifiNote(n)), signalBars(n.signal),
      n.connected ? h("span.state.running", {}, "Connected")
        : ["open", "psk"].includes(n.security) && h("button.small", {
          disabled: !!st.joining,
          onclick: () => n.security === "psk" && !n.known ? joinBox(n, last) : quickJoin(n, last),
        }, "Join")))));
    saved.replaceChildren(!st.saved.length ? h("p.hint", {}, "None yet.") : h("ul.rows", {}, st.saved.map(n => h("li", {},
      h("span.grow", {}, n.name, n.hidden && h("span.hint", {}, "Hidden")),
      h("button.small", {
        onclick: () => confirmBox("Forget " + n.name + "?", "This machine stops joining it by itself, and disconnects if it is using it now.", "Forget", false,
          () => api("POST", "/wifi/forget", { name: n.name, security: n.security })),
      }, "Forget")))));
  });
  return h("div", {}, status, err, body);
}

function wifiNote(n) {
  const note = n.known ? "Saved" : {
    open: "No password",
    "8021x": "Needs a work or school login, which BasaltOS doesn't support yet",
    wep: "Old WEP security, which BasaltOS doesn't support",
  }[n.security];
  return note && h("span.hint", {}, note);
}

function signalBars(n) {
  const label = "Signal " + n + " of 4";
  return h("span.bars", { role: "img", title: label, "aria-label": label }, [1, 2, 3, 4].map(i => h(i <= n ? "i.on" : "i", {})));
}

const switchNote = st => st && st.connected
  ? "The machine leaves " + st.connected + " to join. If this page stops answering, the new address is on the machine's screen." : "";

async function wifiJoin(name, password, hidden) {
  await api("POST", "/wifi/join", { name, password, hidden });
  toast("Joining " + name + ". This can take up to half a minute.");
}

// quickJoin is for networks that need no password, or whose password is saved.
async function quickJoin(n, st) {
  if (st && st.connected && !await ask("Switch to " + n.name + "?", switchNote(st), "Switch")) return;
  try { await wifiJoin(n.name, "", false); } catch (e) { toast(e.message); }
}

// joinBox asks for a password, and for a hidden network's name when n is null.
function joinBox(n, st) {
  const err = h("p.error", { role: "alert", hidden: true });
  const name = h("input", { maxLength: 32, autocomplete: "off", spellcheck: false, required: true });
  const pass = h("input", n ? { type: "password", autocomplete: "off", maxLength: 63, minLength: 8, required: true } : { type: "password", autocomplete: "off", maxLength: 63 });
  const show = h("input", { type: "checkbox", onchange: () => { pass.type = show.checked ? "text" : "password"; } });
  const go = h("button.primary", { type: "submit" }, "Join");
  const box = h("dialog", { onclose: () => box.remove() }, h("form", {
    onsubmit: async e => {
      e.preventDefault();
      go.disabled = true;
      err.hidden = true;
      try { await wifiJoin(n ? n.name : name.value, pass.value, !n); box.close(); }
      catch (x) { err.textContent = x.message; err.hidden = false; go.disabled = false; }
    },
  }, h("h2", {}, n ? "Join " + n.name : "Join a hidden network"),
    !n && h("label", {}, h("span", {}, "Network name"), name),
    h("label", {}, h("span", {}, "Password"), pass, !n && h("p.hint", {}, "Leave it empty if the network has no password.")),
    h("label.check", {}, show, h("span.hint", {}, "Show password")),
    switchNote(st) && h("p.hint", {}, switchNote(st)),
    err, h("div.row", {}, go, h("button", { type: "button", onclick: () => box.close() }, "Cancel"))));
  document.body.append(box);
  box.showModal();
  (n ? pass : name).focus();
}
