"use strict";

// People who can sign in, their roles and servers; your own account; and the
// page a one-time link opens.

const roleNames = { owner: "Owner", admin: "Admin", moderator: "Moderator" };
const roleHints = {
  owner: "Everything, including people, updates, Wi-Fi, Tailscale, cloud backups, alerts and restarting the machine.",
  admin: "Runs their servers: create, delete, files, plugins and mods, settings and backups. A server they make is theirs.",
  moderator: "Starts and stops their servers, uses the console and the Players tab, and sees the graphs. The console can run any command, op included, so pick people you trust.",
};

// access is a role choice plus, for admins and moderators, which servers.
function accessPicker(name, servers, start) {
  const role = start.role || "moderator";
  const radios = Object.keys(roleNames).map(r => h("label.check", {},
    h("input", { type: "radio", name, value: r, checked: r === role }),
    h("span", {}, roleNames[r], h("span.hint", {}, roleHints[r]))));
  const all = h("input", { type: "checkbox", checked: !!start.all });
  const boxes = servers.map(s => h("label.check", {},
    h("input", { type: "checkbox", value: s.id, checked: (start.servers || []).includes(s.id) }), h("span", {}, s.name)));
  const list = h("div.serverpick", {}, ...boxes);
  const which = h("fieldset", {}, h("legend", {}, "Servers"),
    h("label.check", {}, all, h("span", {}, "All servers", h("span.hint", {}, "Now and any made later."))),
    servers.length ? list : h("p.hint", {}, "There are no servers yet. Give all servers, or come back once there are some."));
  const el = h("div.access", {}, h("fieldset", {}, h("legend", {}, "Role"), ...radios), which);
  const sync = () => {
    const r = el.querySelector("input[name=" + name + "]:checked").value;
    which.hidden = r === "owner";
    list.hidden = all.checked;
  };
  el.addEventListener("change", sync);
  sync();
  el.value = () => ({
    role: el.querySelector("input[name=" + name + "]:checked").value,
    all: all.checked,
    servers: boxes.map(b => b.querySelector("input")).filter(i => i.checked).map(i => i.value),
  });
  return el;
}

function accessText(p, names) {
  if (p.role === "owner") return "Owner";
  const where = p.all ? "all servers" : p.servers.length ? p.servers.map(id => names[id] || "a deleted server").join(", ") : "no servers yet";
  return roleNames[p.role] + " of " + where;
}

// linkBox shows a one-time link with a button to copy it.
function linkBox(token, text) {
  const url = location.origin + "/#/join/" + token;
  const code = h("code.link", {}, url);
  return h("div.found", {}, h("div", {}, h("p", {}, text), code),
    h("button", { onclick: () => copyText(code) }, "Copy link"));
}

async function peoplePage() {
  shell("People");
  const main = app.querySelector("main");
  const list = h("div"), waiting = h("div"), made = h("div"), err = h("p.error", { role: "alert" });
  let servers = [];
  try { servers = (await api("GET", "/overview")).servers; } catch (x) { setText(err, x.message); }
  const names = Object.fromEntries(servers.map(s => [s.id, s.name]));
  const invite = accessPicker("invite-role", servers, { role: "moderator" });

  async function load() {
    let v;
    try { v = await api("GET", "/people"); } catch (x) { setText(err, x.message); return; }
    list.replaceChildren(h("ul.rows", {}, v.people.map(p => {
      const you = p.id === person.id;
      const edit = h("button.small", {
        onclick: () => {
          const pick = accessPicker("role-" + p.id, servers, p);
          const box = confirmBox("Change " + p.name + "'s role?", "", "Save", false, async () => {
            await api("PUT", "/people/" + p.id, pick.value());
            toast("Saved. It applies straight away.");
            load();
          });
          box.querySelector("form > p").replaceWith(pick);
        },
      }, "Change role");
      const reset = h("button.small", {
        onclick: async () => {
          try {
            const r = await api("POST", "/people/" + p.id + "/reset");
            made.replaceChildren(linkBox(r.token, "Send this to " + p.name + " privately. It lets them choose a new password, works once, and runs out in 24 hours. Their old password stops working when they use it."));
            made.scrollIntoView({ block: "nearest" });
          } catch (x) { toast(x.message); }
        },
      }, "New password link");
      const remove = h("button.small.danger", {
        onclick: () => confirmBox("Remove " + p.name + "?", "They're signed out at once and can't sign in again. Servers they made stay.", "Remove", false,
          async () => { await api("DELETE", "/people/" + p.id); toast(p.name + " was removed"); load(); }),
      }, "Remove");
      const twoOff = h("button.small", {
        onclick: () => confirmBox("Turn off two-step sign-in for " + p.name + "?", "For when they've lost their phone and their recovery codes. Their password alone will sign them in until they turn it on again.", "Turn off", false,
          async () => { await api("DELETE", "/people/" + p.id + "/two-factor"); toast("Two-step sign-in is off for " + p.name); load(); }),
      }, "Turn off two-step");
      return h("li", {}, h("div.grow", {}, h("b", {}, p.name), you && h("span.hint", {}, " (you)"), h("div.hint", {}, accessText(p, names) + (p.twoFactor ? ", two-step sign-in on" : ""))),
        !you && edit, !you && reset, !you && p.twoFactor && twoOff, !you && remove);
    })));
    waiting.replaceChildren(!v.invites.length ? h("p.empty", {}, "No links are waiting.") : h("ul.rows", {}, v.invites.map(i => h("li", {},
      h("div.grow", {}, h("b", {}, i.for ? "New password for " + i.for : accessText(i, names)),
        h("div.hint", {}, "Runs out " + new Date(i.expires * 1000).toLocaleString([], { weekday: "short", hour: "numeric", minute: "2-digit" }))),
      h("button.small", { onclick: async () => { try { await api("DELETE", "/invites/" + i.id); load(); } catch (x) { toast(x.message); } } }, "Cancel")))));
  }

  const make = h("button.primary", {
    onclick: async () => {
      make.disabled = true;
      try {
        const r = await api("POST", "/invites", invite.value());
        made.replaceChildren(linkBox(r.token, "Send this link privately. It works once, for 24 hours, and the person chooses their own name and password. " +
          "It opens this machine's page, so they need to be on your home network or your Tailscale network."));
        load();
      } catch (x) { toast(x.message); }
      make.disabled = false;
    },
  }, "Make an invite link");

  main.append(h("div.stack", {}, h("h1", {}, "People"), err,
    h("div.panelcols", {}, h("div", {}, panel("Who can sign in", list)),
      h("div", {}, panel("Invite someone", invite, h("div.row", {}, make), made), panel("Links waiting", waiting)))));
  load();
}

function accountPage() {
  shell("Your account");
  const main = app.querySelector("main");
  const name = h("input", { value: person.name, required: true, maxLength: 32, autocomplete: "username", spellcheck: false });
  const current = h("input", { type: "password", required: true, autocomplete: "current-password" });
  const pw = h("input", { type: "password", minLength: 10, autocomplete: "new-password" });
  const again = h("input", { type: "password", autocomplete: "new-password" });
  const err = h("p.error", { role: "alert" });
  main.append(h("div.stack", {}, h("div", {}, h("h1", {}, "Your account"),
    h("p", {}, "You're " + (person.role === "owner" ? "an owner of this machine." : person.role === "admin" ? "an admin" : "a moderator") +
      (person.role === "owner" ? "" : person.all ? " of every server." : " of the servers an owner gave you, and any you make."))),
    h("div.panelcols", {}, h("div", {}, panel("Name and password", h("form.page", {
      onsubmit: async e => {
        e.preventDefault();
        setText(err, "");
        if (pw.value !== again.value) { setText(err, "The two new passwords don't match."); return; }
        try {
          await api("PUT", "/account", { name: name.value === person.name ? "" : name.value, current: current.value, password: pw.value });
          toast(pw.value ? "Saved. You're signed out everywhere else." : "Saved");
          current.value = pw.value = again.value = "";
          try { localStorage.setItem("basalt-name", name.value); } catch {}
          route();
        } catch (x) { setText(err, x.message); }
      },
    },
      h("label", {}, h("span", {}, "Name"), name, h("p.hint", {}, "What you sign in with.")),
      h("label", {}, h("span", {}, "New password"), pw, h("p.hint", {}, "Leave empty to keep your password. At least 10 characters.")),
      h("label", {}, h("span", {}, "Repeat the new password"), again),
      h("label", {}, h("span", {}, "Your current password"), current, h("p.hint", {}, "Needed for any change here.")),
      err, h("div.row", {}, h("button.primary", { type: "submit" }, "Save"))))),
    h("div", {}, twoStepSection(), keysSection()))));
}

// twoStepSection turns two-step sign-in on and off for yourself. Turning it
// on shows a QR code for an authenticator app, then the recovery codes once.
function twoStepSection() {
  const row = setting("Two-step sign-in", { edit: h("div"), label: "Turn on" });
  const recovery = h("div");
  const sec = rowsPanel("Two-step sign-in", h("p.hint", {}, "After your password, a code from an app on your phone, such as Google Authenticator, 2FAS or Aegis."), row, recovery);
  const edit = row.querySelector(".rowedit");
  const passwordBox = () => h("input", { type: "password", required: true, autocomplete: "current-password" });
  const codeBox = () => h("input.code", { required: true, autocomplete: "one-time-code", inputmode: "numeric", spellcheck: false, maxLength: 12 });
  const form = (fields, button, run, danger) => {
    const err = h("p.error", { role: "alert" });
    const go = h(danger ? "button.danger" : "button.primary", { type: "submit" }, button);
    return h("form.page", {
      onsubmit: async e => {
        e.preventDefault();
        setText(err, "");
        go.disabled = true;
        try { await run(); } catch (x) { setText(err, x.message); }
        go.disabled = false;
      },
    }, ...fields, err, h("div.row", {}, go));
  };
  const showCodes = codes => {
    const list = h("pre.recovery", {}, codes.join("\n"));
    recovery.replaceChildren(h("div.found", {}, h("div", {},
      h("p", {}, h("b", {}, "Your recovery codes. "), "Each one signs you in once if you lose your phone. Keep them somewhere safe, away from this machine. They won't be shown again."),
      list),
    h("button", { type: "button", onclick: () => copyText(list, "Codes copied") }, "Copy codes")));
  };

  function draw() {
    const on = !!person.twoFactor;
    const left = person.recovery || 0;
    row.set(on ? "On, " + left + (left === 1 ? " recovery code" : " recovery codes") + " left" : "Off", on ? (left < 3 ? "warn" : "on") : "");
    sec.side(chip(on ? "On" : "Off", on ? "on" : ""));
    row.relabel(on ? "Change" : "Turn on");
    if (!on) {
      const current = passwordBox();
      edit.replaceChildren(form([h("label", {}, h("span", {}, "Your current password"), current)], "Continue", async () => {
        const r = await api("POST", "/account/two-factor/begin", { current: current.value });
        const code = codeBox();
        const canvas = qrCanvas(r.qr);
        edit.replaceChildren(
          h("p", {}, "Scan this with your authenticator app, or add the key by hand."),
          h("div.qrbox", {}, canvas, h("div", {},
            h("p.hint", {}, "Key"), h("code.secret", {}, r.secret.replace(/(.{4})/g, "$1 ").trim()),
            h("p", {}, h("a", { href: r.uri }, "Open in an app on this device")))),
          form([h("label", {}, h("span", {}, "The code the app shows"), code, h("p.hint", {}, "Six digits. It changes every 30 seconds."))], "Turn on", async () => {
            const done = await api("POST", "/account/two-factor/confirm", { code: code.value });
            person.twoFactor = true; person.recovery = done.recovery.length;
            row.open(false);
            draw();
            showCodes(done.recovery);
            toast("Two-step sign-in is on. You're signed out everywhere else.");
          }));
        code.focus();
      }));
      return;
    }
    const current = passwordBox(), code = codeBox();
    const fields = [h("label", {}, h("span", {}, "Your current password"), current),
      h("label", {}, h("span", {}, "A code from your app"), code, h("p.hint", {}, "Or one of your recovery codes."))];
    const err = h("p.error", { role: "alert" });
    const act = async (fn) => { setText(err, ""); try { await fn(); } catch (x) { setText(err, x.message); } };
    edit.replaceChildren(h("form.page", { onsubmit: e => e.preventDefault() }, ...fields, err, h("div.row", {},
      h("button.primary", { type: "button", onclick: () => act(async () => {
        const r = await api("POST", "/account/two-factor/recovery", { current: current.value, code: code.value });
        person.recovery = r.recovery.length;
        row.open(false); draw(); showCodes(r.recovery);
      }) }, "New recovery codes"),
      h("button.danger", { type: "button", onclick: () => act(async () => {
        await api("POST", "/account/two-factor/off", { current: current.value, code: code.value });
        person.twoFactor = false; person.recovery = 0;
        recovery.replaceChildren();
        row.open(false); draw();
        toast("Two-step sign-in is off");
      }) }, "Turn off"))));
  }
  draw();
  return sec;
}

// qrCanvas draws a QR code from rows of 0 and 1, with the quiet border
// readers need, dark on white whatever the page's colours.
function qrCanvas(rows) {
  const n = rows.length, quiet = 4, scale = 5;
  const c = h("canvas", { width: (n + quiet * 2) * scale, height: (n + quiet * 2) * scale, role: "img", "aria-label": "QR code for your authenticator app" });
  const g = c.getContext("2d");
  g.fillStyle = "#fff";
  g.fillRect(0, 0, c.width, c.height);
  g.fillStyle = "#000";
  rows.forEach((r, y) => [...r].forEach((b, x) => { if (b === "1") g.fillRect((x + quiet) * scale, (y + quiet) * scale, scale, scale); }));
  return c;
}

// joinPage is what an invite or new-password link opens.
async function joinPage(token) {
  document.title = "Join BasaltOS";
  let info;
  try { info = await api("POST", "/join/check", { token }); }
  catch (x) {
    app.replaceChildren(h("main", {}, h("h1", {}, "This link doesn't work"), h("p", {}, x.message), h("p", {}, h("a", { href: "#/" }, "Go to the sign-in page"))));
    return;
  }
  const name = h("input", { name: "username", required: true, maxLength: 32, autocomplete: "username", spellcheck: false });
  const pw = h("input", { type: "password", required: true, minLength: 10, autocomplete: "new-password" });
  const again = h("input", { type: "password", required: true, autocomplete: "new-password" });
  const reset = !!info.for;
  gate(reset ? "Choose a new password" : "Join this BasaltOS machine",
    reset ? "For " + info.for + ". Your old password stops working once you save." : "You're invited as " + (info.role === "owner" ? "an owner" : info.role === "admin" ? "an admin" : "a moderator") + ". " + roleHints[info.role], [
    !reset && h("label", {}, h("span", {}, "Your name"), name, h("p.hint", {}, "What you'll sign in with, and what others here see.")),
    reset && h("input", { name: "username", value: info.for, autocomplete: "username", hidden: true }),
    h("label", {}, h("span", {}, "Password"), pw, h("p.hint", {}, "At least 10 characters. Nobody else ever sees it.")),
    h("label", {}, h("span", {}, "Repeat the password"), again),
  ].filter(Boolean), reset ? "Save password" : "Join", async () => {
    if (pw.value !== again.value) throw new Error("The two passwords don't match.");
    await api("POST", "/join", { token, name: name.value, password: pw.value, zone: zone() });
    try { localStorage.setItem("basalt-name", reset ? info.for : name.value); } catch {}
    history.replaceState(null, "", "#/");
  });
}
