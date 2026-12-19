"use strict";

// The Backups page: when they happen, what there is, and restoring.

const reasonText = {
  nightly: "Nightly", manual: "Backed up by hand", "before-update": "Before an update",
  "before-restore": "Before a restore", "before-delete": "Before deleting",
};
const zone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || "";
const when = t => new Date(t * 1000).toLocaleString([], { dateStyle: "medium", timeStyle: "short" });

function ago(t) {
  const s = Date.now() / 1000 - t;
  if (s < 90) return "just now";
  if (s < 5400) return Math.round(s / 60) + " minutes ago";
  if (s < 129600) return Math.round(s / 3600) + " hours ago";
  return Math.round(s / 86400) + " days ago";
}

function backupsPage() {
  shell("Backups");
  const main = app.querySelector("main");
  const enabled = h("input", { type: "checkbox" });
  const hour = h("select", { "aria-label": "Hour of the nightly backup" },
    ...Array.from({ length: 24 }, (_, i) => h("option", { value: i }, new Date(2000, 0, 1, i).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }))));
  const next = h("p.hint"), used = h("p.hint"), job = h("p"), problem = h("p.error", { role: "alert" });
  const bar = h("progress", { max: 100, value: 0, hidden: true });
  const groups = h("div.backups");
  const all = h("button", { onclick: () => run(() => api("POST", "/backups/run", { server: "" }), "Backing up every server") }, "Back up all servers now");
  let drawn = "", touched = false;

  async function run(fn, said) {
    setText(problem, "");
    try { await fn(); if (said) toast(said); drawn = ""; } catch (x) { setText(problem, x.message); }
  }
  const save = () => { touched = true; run(() => api("PUT", "/backups/settings", { enabled: enabled.checked, hour: +hour.value, zone: zone() })); };
  enabled.addEventListener("change", save);
  hour.addEventListener("change", save);

  main.append(h("h1", {}, "Backups"),
    h("section", {}, h("h2", {}, "On this machine"),
      h("p", {}, "BasaltOS backs up your servers while they run, without stopping them. Worlds, settings, plugins and mods are kept. Server files it can download again are left out."),
      h("label.check", {}, enabled, h("span", {}, "Back up every night at ", hour, h("span.hint", {}, "Servers nothing changed in since their last backup are skipped."))),
      next, used, job, bar, problem, h("div.row", {}, all)),
    groups);

  const draw = (g, v) => {
    const busy = !!v.job;
    const head = h("div.grouphead", {}, h("h2", {}, g.name, g.deleted ? h("span.hint", {}, " (deleted)") : ""),
      !g.deleted && h("button", { disabled: busy, onclick: () => run(() => api("POST", "/backups/run", { server: g.server }), "Backing up " + g.name) }, "Back up now"));
    if (!g.backups.length) return h("section", {}, head, h("p.hint", {}, "No backups yet."));
    const rows = g.backups.map(b => {
      const [server, stamp] = b.id.split("/");
      const path = "/backups/" + encodeURIComponent(server) + "/" + encodeURIComponent(stamp);
      return h("tr", {},
        h("td", {}, when(b.created), h("span.hint", {}, " " + ago(b.created))),
        h("td", {}, reasonText[b.reason] || b.reason),
        h("td", {}, (kinds[b.kind] || b.kind) + " " + b.version),
        h("td.num", {}, gb(b.sizeMB)),
        h("td.actions", {},
          h("button", { disabled: busy, onclick: () => restore(g, b, path) }, "Restore"),
          h("a.button", { href: "/api" + path + "/download", download: "" }, "Download"),
          h("button.quiet", {
            disabled: busy, onclick: () => confirmBox("Delete this backup?", "The backup of " + g.name + " from " + when(b.created) + " is deleted for good.",
              "Delete", false, async () => { await api("DELETE", path); drawn = ""; }),
          }, "Delete")));
    });
    return h("section", {}, head, h("table.list", {}, h("tbody", {}, ...rows)));
  };

  function restore(g, b, path) {
    const name = h("input", { value: g.name + " (restored)", maxLength: 40, required: true, autocomplete: "off" });
    const eula = h("input", { type: "checkbox" });
    const asNew = h("div", { hidden: !g.deleted },
      h("label", {}, h("span", {}, "Name of the new server"), name),
      h("label.check", {}, eula, h("span.hint", {}, "I have read and accept the ",
        h("a", { href: "https://aka.ms/MinecraftEULA", target: "_blank", rel: "noopener" }, "Minecraft End User License Agreement"), ".")));
    const mode = g.deleted ? "new" : "replace";
    const choice = h("fieldset", { hidden: g.deleted }, h("legend", {}, "Restore how?"),
      h("label.check", {}, h("input", { type: "radio", name: "how", value: "replace", checked: true }),
        h("span", {}, "Replace " + g.name, h("span.hint", {}, "The server stops, goes back to this backup, and starts again if it was running. What it has now is backed up first, so this can be undone."))),
      h("label.check", {}, h("input", { type: "radio", name: "how", value: "new" }),
        h("span", {}, "Make a new server from it", h("span.hint", {}, "The server stays as it is, and a copy from the backup sits next to it."))));
    const box = confirmBox("Restore " + g.name + "?", "From the backup of " + when(b.created) + ". BasaltOS downloads the server files again, so this needs the internet.",
      "Restore", false, async () => {
        const how = (box.querySelector("input[name=how]:checked") || {}).value || mode;
        await api("POST", path + "/restore", { mode: how, name: name.value, eula: eula.checked });
        toast(how === "new" ? "Restoring as a new server. It appears on the Servers page." : "Restoring " + g.name + ".");
        drawn = "";
      });
    box.querySelector("form > p").after(choice, asNew);
    choice.addEventListener("change", () => { asNew.hidden = box.querySelector("input[name=how]:checked").value !== "new"; });
  }

  pollPath("/backups", 2, (v, e) => {
    if (e) { setText(problem, e.message); return; }
    if (!touched && document.activeElement !== hour) { enabled.checked = v.enabled; hour.value = v.hour; }
    setText(next, v.enabled && v.next ? "Next backup " + when(v.next) + (v.zone ? " (" + v.zone.replace(/_/g, " ") + " time)." : ".") : "Nightly backups are off. Backups still happen before an update and before a server is deleted.");
    setText(used, "Backups use " + gb(v.usedMB) + " of the " + gb(v.capMB) + " set aside for them. The oldest make room for new ones, but each server keeps its newest.");
    setText(job, v.job ? v.job.doing + " " + v.job.name + (v.job.total ? ": " + Math.min(99, Math.round(100 * v.job.done / v.job.total)) + "%" : "...") : "");
    bar.hidden = !(v.job && v.job.total);
    if (v.job && v.job.total) bar.value = Math.min(99, 100 * v.job.done / v.job.total);
    if (!problem.textContent || v.problem) setText(problem, v.problem || "");
    all.disabled = !!v.job;
    const sig = JSON.stringify([v.groups, !!v.job]);
    if (sig === drawn) return;
    drawn = sig;
    groups.replaceChildren(...v.groups.map(g => draw(g, v)));
    if (!v.groups.length) groups.replaceChildren(h("p.hint", {}, "Create a server and its backups appear here."));
  });
}
