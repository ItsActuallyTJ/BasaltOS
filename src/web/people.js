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
      return h("li", {}, h("div.grow", {}, h("b", {}, p.name), you && h("span.hint", {}, " (you)"), h("div.hint", {}, accessText(p, names))),
        !you && edit, !you && reset, !you && remove);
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
    h("div", {}, keysSection()))));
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
