"use strict";

// The Wi-Fi part of the System page. Passwords go into a dialog, so the list
// can keep refreshing underneath without losing what was typed.

function wifiSection(onState = () => {}) {
  const status = h("p"), err = h("p.error", { role: "alert" }), list = h("div"), saved = h("div");
  const quiet = h("p.hint");
  // A scan takes the radio off the network for a moment, so a connected
  // machine only looks around when asked.
  const look = h("button.small", {
    onclick: async () => {
      look.disabled = true;
      try { await api("GET", "/wifi?scan=1"); } catch (e) { toast(e.message); }
      setTimeout(() => { look.disabled = false; }, 4000);
    },
  }, "Look for networks");
  const roam = h("input", {
    type: "checkbox",
    onchange: async () => {
      const on = roam.checked;
      roam.checked = !on;
      if (!await ask(on ? "Look for other networks while connected?" : "Stay on this network?",
        (on ? "BasaltOS will look around now and then and move to a stronger access point or saved network. Players may notice a short stutter each time. "
          : "BasaltOS will stop looking around while connected, and only rejoin this network if it drops. ")
        + "Wi-Fi restarts to change this, so this page may stop answering for a few seconds.", on ? "Look around" : "Stay")) return;
      try { await api("PUT", "/wifi/roam", { on }); roam.checked = on; } catch (e) { toast(e.message); }
    },
  });
  const body = h("div", {}, quiet, list,
    h("div.row.wifibar", {}, look, h("button.small", { onclick: () => joinBox(null, last) }, "Join a hidden network")),
    h("h3", {}, "Saved networks"), saved,
    h("label.check.wifiroam", {}, roam, h("span", {}, "Look for other networks while connected",
      h("span.hint", {}, "Off is best for a server: it stays on the network it joined, and rejoins it if the connection drops."))));
  let last = null, drawn = "";
  pollPath("/wifi", 3, (st, e) => {
    if (e) { setText(err, e.message); return; }
    last = st;
    onState(st);
    const sig = JSON.stringify(st);
    if (sig === drawn) return; // so a button isn't swapped out under the pointer
    drawn = sig;
    setText(err, st.problem ? "" : st.error);
    body.hidden = !!st.problem;
    setText(status, st.problem || (st.joining ? "Joining " + st.joining + "..." : st.connected ? "Connected to " + st.connected + "." : "Not connected."));
    roam.checked = st.roam;
    setText(quiet, st.connected && !st.roam ? "While connected, BasaltOS doesn't look for networks by itself, so players don't feel it. This list is from the last look." : "");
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
