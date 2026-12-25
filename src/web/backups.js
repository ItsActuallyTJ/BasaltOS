"use strict";

// The Backups page: when they happen, what there is, and restoring.

const reasonText = {
  nightly: "Nightly", manual: "Backed up by hand", "before-update": "Before an update",
  "before-restore": "Before a restore", "before-delete": "Before deleting", "before-version-change": "Before a version change",
  "before-world-import": "Before a new world", "before-pack-update": "Before a modpack update",
  "before-addon-update": "Before updating plugins or mods",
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

  // ---- The drive
  const driveState = h("p"), driveProblem = h("p.error", { role: "alert" }), driveList = h("div.drivelist", { hidden: true });
  const driveButtons = h("div.row");
  const driveSection = h("section", {}, h("h2", {}, "On a drive"), driveState, driveProblem, driveButtons, driveList);
  let driveDrawn = "";

  function drawDrive(d, busy) {
    const sig = JSON.stringify([d, busy]);
    if (sig === driveDrawn) return;
    driveDrawn = sig;
    if (!d) {
      setText(driveState, "Copy every backup to a second disk or a USB drive too, so they survive if this machine's disk fails. You can unplug it between backups; the next backup catches up.");
      setText(driveProblem, "");
      driveButtons.replaceChildren(h("button.primary", { onclick: chooseDrive }, "Choose a drive"));
      return;
    }
    setText(driveState, d.name + ": " + (!d.present ? "not plugged in." :
      "plugged in" + (d.totalMB ? ", " + gb(d.freeMB) + " free of " + gb(d.totalMB) : "") + (d.lastCopy ? ", last copied " + ago(d.lastCopy) + "." : ".")));
    setText(driveProblem, d.problem || "");
    driveButtons.replaceChildren(
      h("button", { disabled: busy || !d.present, onclick: () => run(() => api("POST", "/backups/drive/copy"), "Copying backups to " + d.name) }, "Copy now"),
      h("button", { disabled: busy || !d.present, onclick: () => showRemote("drive", driveList) }, "Restore from the drive"),
      h("button", { onclick: chooseDrive }, "Choose another drive"),
      h("button.quiet", {
        onclick: () => confirmBox("Stop using " + d.name + "?", "Backups already on it stay there. New ones are only kept on this machine.", "Stop using it", false,
          async () => { await api("PUT", "/backups/drive", { uuid: "" }); driveDrawn = ""; }),
      }, "Stop using it"));
  }

  async function chooseDrive() {
    let list;
    try { list = await api("GET", "/backups/drives"); } catch (x) { setText(driveProblem, x.message); return; }
    const box = confirmBox("Choose a drive for backups", "", "Close", false, async () => {});
    const body = h("div.drives");
    if (!list.length) body.append(h("p", {}, "No drive found. Plug in a USB drive or connect a second disk, then try again. The disk BasaltOS runs from isn't listed."));
    for (const d of list) {
      const uses = d.usable.map(p => h("button" + (p.chosen ? ".primary" : ""), {
        disabled: p.chosen,
        onclick: async () => {
          try { await api("PUT", "/backups/drive", { uuid: p.uuid }); box.close(); toast("Backups now go to " + (p.label || d.title) + " too."); driveDrawn = ""; }
          catch (x) { toast(x.message); }
        },
      }, p.chosen ? "In use" : "Use " + (p.label ? p.label + " (" + p.fs + ")" : "its " + p.fs + " partition") + ", " + gb(p.sizeMB)));
      const erase = !d.canErase && h("button.danger", {
        onclick: () => confirmBox("Erase " + d.title + "?", "Everything on it is deleted for good: " + d.holds + ". It becomes one exFAT drive for backups, which Windows and macOS can read too.",
          "Erase and use", d.confirm, async () => {
            await api("POST", "/backups/drive/erase", { path: d.path, confirm: d.confirm });
            box.close(); toast("Erased. Backups now go to " + d.title + " too."); driveDrawn = "";
          }),
      }, "Erase and use it");
      body.append(h("div.drive", {},
        h("h3", {}, d.title + ", " + gb(d.sizeMB)),
        h("p.hint", {}, "Holds " + d.holds + "." + (d.unusable && d.usable.length === 0 ? " " + d.unusable : "") + (d.canErase ? " Can't be erased: " + d.canErase : "")),
        h("div.row", {}, ...uses, erase || "")));
    }
    box.querySelector("form > p").replaceWith(body);
    box.querySelector("button[type=submit]").hidden = true;
  }

  // showRemote lists the backups on the drive or in the cloud, of every
  // machine that put them there, so one machine can rebuild another.
  async function showRemote(src, list) {
    const cloud = src === "cloud";
    list.hidden = false;
    list.replaceChildren(h("p.hint", {}, cloud ? "Reading your cloud storage..." : "Reading the drive..."));
    let groups;
    try { groups = await api("GET", "/backups/" + src + "/backups"); } catch (x) { list.replaceChildren(h("p.error", {}, x.message)); return; }
    if (!groups.length) { list.replaceChildren(h("p.hint", {}, cloud ? "There are no copies in the cloud yet." : "There are no backups on the drive yet.")); return; }
    const parts = [];
    let machine = null;
    for (const g of groups) {
      if (g.machine !== machine) {
        machine = g.machine;
        const missing = groups.filter(x => x.machine === machine && !x.here).length;
        parts.push(h("div.grouphead", {}, h("h3", {}, g.thisMachine ? "From this machine" : "From " + (g.machineName || "another machine") + " (another machine)"),
          !g.thisMachine && missing > 0 && h("button", { onclick: () => restoreAll(src, list, g.machine, g.machineName, missing) }, missing === 1 ? "Restore its server here" : "Restore all " + missing + " servers here")));
      }
      const rows = g.backups.map(b => {
        const [server, stamp] = b.id.split("/");
        const path = "/backups/" + src + "/" + encodeURIComponent(g.machine) + "/" + encodeURIComponent(server) + "/" + encodeURIComponent(stamp);
        const remove = cloud && h("button.quiet", {
          onclick: () => confirmBox("Delete this copy from the cloud?", "The copy of " + g.name + " from " + when(b.created) + " is deleted from your bucket for good. Backups on this machine stay." +
            (g.thisMachine ? " If it's the newest, it is uploaded again after the next backup." : ""), "Delete", false,
          async () => { await api("DELETE", path); toast("Deleted from the cloud."); showRemote(src, list); }),
        }, "Delete");
        return h("tr", {},
          h("td", {}, g.name), h("td", {}, when(b.created), h("span.hint", {}, " " + ago(b.created))),
          h("td", {}, (kinds[b.kind] || b.kind) + " " + b.version), h("td.num", {}, gb(b.sizeMB)),
          h("td.actions", {}, h("button", { onclick: () => restore(g.name, g.replace, b, path, list) }, "Restore"), remove || ""));
      });
      parts.push(h("table.list", {}, h("tbody", {}, ...rows)));
    }
    list.replaceChildren(...parts);
  }

  function restoreAll(src, list, machine, name, count) {
    const eula = h("input", { type: "checkbox" });
    const box = confirmBox("Restore " + (count === 1 ? "the server" : count + " servers") + " from " + (name || "the other machine") + "?",
      "Each comes back as a new server from its newest backup " + (src === "cloud" ? "in the cloud" : "on the drive") + ", with its ports and how friends join. BasaltOS downloads the server files again, so this needs the internet.",
      "Restore all", false, async () => {
        await api("POST", "/backups/" + src + "/" + encodeURIComponent(machine) + "/restore-all", { eula: eula.checked });
        toast("Restoring. The servers appear on the Servers page one by one.");
        list.hidden = true;
      });
    box.querySelector("form > p").after(h("label.check", {}, eula, h("span.hint", {}, "I have read and accept the ",
      h("a", { href: "https://aka.ms/MinecraftEULA", target: "_blank", rel: "noopener" }, "Minecraft End User License Agreement"), ".")));
  }

  // ---- The cloud
  const cloudState = h("p"), cloudList = h("div.cloudservers"), cloudProblem = h("p.error", { role: "alert" });
  const cloudButtons = h("div.row"), cloudCopies = h("div.drivelist", { hidden: true });
  const cloudSection = h("section", {}, h("h2", {}, "In the cloud"), cloudState, cloudList, cloudProblem, cloudButtons, cloudCopies);
  let cloudDrawn = "";
  const storages = [
    ["b2", "Backblaze B2", "https://s3.us-west-004.backblazeb2.com", "us-west-004", "The endpoint and region are on the bucket's page. Make an application key that can read and write this bucket only."],
    ["r2", "Cloudflare R2", "https://<account id>.r2.cloudflarestorage.com", "auto", "The endpoint is on the bucket's settings page; the region is auto. Make an API token with Object Read & Write for this bucket only."],
    ["wasabi", "Wasabi", "https://s3.us-east-1.wasabisys.com", "us-east-1", "Use the endpoint for your bucket's region. Wasabi has no free tier."],
    ["other", "Other S3-compatible storage", "https://", "", "Any storage that speaks S3, such as MinIO or Amazon S3."],
  ];
  function drawCloud(c, busy) {
    const sig = JSON.stringify([c, busy]);
    if (sig === cloudDrawn) return;
    cloudDrawn = sig;
    if (!c.on || !c.hasKey) {
      setText(cloudState, "Keep copies of chosen servers in storage you own, such as Backblaze B2 or Cloudflare R2, so they survive even if this machine is lost. " +
        "BasaltOS encrypts them first, so the storage company can't read them, and keeps them under a limit so a free tier stays free.");
      cloudList.replaceChildren();
      cloudCopies.hidden = true;
      setText(cloudProblem, c.on && !c.hasKey ? "The saved storage keys are missing. Set up cloud backups again." : "");
      cloudButtons.replaceChildren(h("button.primary", { onclick: () => setupCloud(c) }, "Set up cloud backups"));
      return;
    }
    let host = c.endpoint;
    try { host = new URL(c.endpoint).host; } catch { /* shown as typed */ }
    // In the storage companies' own gigabytes, of 1,000 MB, as they bill them.
    const gbs = mb => (mb < 100 ? (mb / 1000).toFixed(2) : (mb / 1000).toFixed(1).replace(/\.0$/, "")) + " GB";
    setText(cloudState, "Bucket " + c.bucket + " at " + host + ". Using " + gbs(c.usedMB) + " of the " + gbs(c.capMB) + " limit." +
      (c.last ? " Last checked " + ago(c.last) + "." : " Nothing uploaded yet: it happens after the nightly backup, or press Upload now."));
    cloudList.replaceChildren(...c.servers.map(s => {
      const box = h("input", { type: "checkbox", checked: s.on });
      box.addEventListener("change", () => run(() => api("PUT", "/servers/" + encodeURIComponent(s.id) + "/cloud", { on: box.checked }),
        box.checked ? s.name + "'s newest backup will go to the cloud" : s.name + " won't be uploaded any more"));
      return h("label.check", {}, box, h("span", {}, s.name,
        h("span.hint", {}, s.uploaded ? "In the cloud: the backup from " + when(s.uploaded) + "." : s.on ? "Uploaded after its next backup." : "Not uploaded.")));
    }));
    if (!c.servers.length) cloudList.replaceChildren(h("p.hint", {}, "Create a server, then choose here whether it goes to the cloud. To bring back servers from another machine, press Restore from the cloud."));
    setText(cloudProblem, c.problem || "");
    cloudButtons.replaceChildren(
      h("button", { disabled: busy || !c.servers.some(s => s.on), onclick: () => run(() => api("POST", "/backups/cloud/upload"), "Uploading to the cloud") }, "Upload now"),
      h("button", { disabled: busy, onclick: () => showRemote("cloud", cloudCopies) }, "Restore from the cloud"),
      h("button", { onclick: showKey }, "Show recovery key"),
      h("button", { onclick: () => setupCloud(c) }, "Change settings"),
      h("button.quiet", {
        onclick: () => confirmBox("Turn off cloud backups?", "Nothing more is uploaded, and BasaltOS forgets the storage keys. What's already in your bucket stays there; delete it on your storage's website if you want it gone.",
          "Turn off", false, async () => { await api("DELETE", "/backups/cloud"); cloudDrawn = ""; }),
      }, "Turn off"));
  }

  // setupCloud asks for the storage and its keys, checks them on the machine,
  // and shows a new recovery key once.
  function setupCloud(c) {
    const field = (label, input, hint) => h("label", {}, h("span", {}, label), input, hint && h("span.hint", {}, hint));
    const kind = h("select", {}, storages.map(([v, t]) => h("option", { value: v }, t)));
    const endpoint = h("input", { value: c.endpoint || "", autocomplete: "off", spellcheck: false, required: true });
    const region = h("input", { value: c.region || "", autocomplete: "off", spellcheck: false, required: true });
    const bucket = h("input", { value: c.bucket || "", autocomplete: "off", spellcheck: false, required: true });
    const keyId = h("input", { value: c.keyId || "", autocomplete: "off", spellcheck: false, required: true });
    const secret = h("input", { type: "password", autocomplete: "new-password", required: !c.endpoint, placeholder: c.endpoint ? "Leave empty to keep the saved one" : "" });
    const cap = h("input.short", { type: "number", min: 1, max: 100000, value: Math.round((c.capMB || 9000) / 1000), required: true });
    const recovery = h("input", { autocomplete: "off", spellcheck: false, placeholder: "BASALT-XXXX-XXXX-..." });
    const recoveryField = h("div", { hidden: true }, field("Recovery key", recovery, "The one you saved when you first set up this bucket."));
    const how = h("p.hint");
    const showHow = () => {
      const s = storages.find(x => x[0] === kind.value);
      endpoint.placeholder = s[2]; region.placeholder = s[3]; setText(how, s[4]);
      if (!c.endpoint && s[3] && !region.value) region.value = s[0] === "r2" ? "auto" : "";
    };
    kind.addEventListener("change", showHow);
    if (/r2\.cloudflarestorage/.test(c.endpoint || "")) kind.value = "r2"; else if (/wasabisys/.test(c.endpoint || "")) kind.value = "wasabi"; else if (c.endpoint && !/backblazeb2/.test(c.endpoint)) kind.value = "other";
    showHow();
    const box = confirmBox(c.endpoint ? "Cloud backup settings" : "Set up cloud backups",
      "Make a bucket and a key for BasaltOS on your storage's website, then fill these in. The key stays on this machine.",
      c.endpoint ? "Save" : "Set up", false, async () => {
        let r;
        try {
          r = await api("PUT", "/backups/cloud", { endpoint: endpoint.value, region: region.value, bucket: bucket.value, keyId: keyId.value,
            secret: secret.value, recoveryKey: recovery.value, capGB: +cap.value });
        } catch (x) {
          if (x.data && x.data.needKey) { recoveryField.hidden = false; recovery.required = true; recovery.focus(); }
          throw x;
        }
        cloudDrawn = "";
        toast("Cloud backups are set up");
        if (r.recoveryKey) setTimeout(() => keyBox(r.recoveryKey, true), 0);
      });
    box.querySelector("form > p").after(field("Storage", kind), how, field("Endpoint", endpoint), field("Region", region), field("Bucket", bucket),
      field("Key ID", keyId), field("Secret key", secret), field("Limit in GB", cap, "BasaltOS keeps the bucket under this. Stay under your storage's free tier to pay nothing."), recoveryField);
  }

  async function showKey() {
    try { keyBox((await api("GET", "/backups/cloud/key")).recoveryKey, false); } catch (x) { toast(x.message); }
  }

  // keyBox shows the recovery key, with a way to keep it as a file.
  function keyBox(key, first) {
    const box = confirmBox(first ? "Save your recovery key" : "Your recovery key",
      "Your cloud backups can only be opened with this key: on another machine, or here after reinstalling BasaltOS. Keep it somewhere safe that isn't this machine, such as a password manager or on paper. " +
      "No one else has a copy, not even the BasaltOS project or your storage company.", first ? "I've saved it" : "Close", false, async () => {});
    const save = () => {
      const a = h("a", { href: URL.createObjectURL(new Blob(["BasaltOS cloud backup recovery key\n\n" + key + "\n"], { type: "text/plain" })), download: "basaltos-recovery-key.txt" });
      a.click();
      setTimeout(() => URL.revokeObjectURL(a.href), 1000);
    };
    box.querySelector("form .row:last-child button[type=button]").remove(); // its button already closes it
    box.querySelector("form > p").after(h("p.recoverykey", {}, h("code", {}, key)),
      h("div.row", {}, h("button", { type: "button", onclick: save }, "Download as a file"),
        h("button", { type: "button", onclick: () => navigator.clipboard.writeText(key).then(() => toast("Copied"), () => toast("Couldn't copy. Select the key and copy it.")) }, "Copy")));
  }

  // The schedule, the drive and the cloud are the owner's; admins see their servers' backups.
  const owner = atLeast("owner");
  main.append(h("h1", {}, "Backups"),
    h("section", {}, h("h2", {}, "On this machine"),
      h("p", {}, "BasaltOS backs up your servers while they run, without stopping them. Worlds, settings, plugins and mods are kept. Server files it can download again are left out."),
      owner && h("label.check", {}, enabled, h("span", {}, "Back up every night at ", hour, h("span.hint", {}, "Servers nothing changed in since their last backup are skipped."))),
      next, owner && used, job, bar, problem, owner && h("div.row", {}, all)),
    owner && driveSection,
    owner && cloudSection,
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
          h("button", { disabled: busy, onclick: () => restore(g.name, !g.deleted, b, path) }, "Restore"),
          h("a.button", { href: "/api" + path + "/download", download: "" }, "Download"),
          h("button.quiet", {
            disabled: busy, onclick: () => confirmBox("Delete this backup?", "The backup of " + g.name + " from " + when(b.created) + " is deleted for good.",
              "Delete", false, async () => { await api("DELETE", path); drawn = ""; }),
          }, "Delete")));
    });
    return h("section", {}, head, h("table.list", {}, h("tbody", {}, ...rows)));
  };

  // restore asks how to restore a backup, then starts it. canReplace says
  // the server it came from is on this machine.
  function restore(serverName, canReplace, b, path, list) {
    const g = { name: serverName, deleted: !canReplace };
    const name = h("input", { value: g.name + (canReplace ? " (restored)" : ""), maxLength: 40, required: true, autocomplete: "off" });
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
        if (list) list.hidden = true;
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
    if (owner) drawDrive(v.drive, !!v.job);
    if (v.cloud) drawCloud(v.cloud, !!v.job);
    const sig = JSON.stringify([v.groups, !!v.job]);
    if (sig === drawn) return;
    drawn = sig;
    groups.replaceChildren(...v.groups.map(g => draw(g, v)));
    if (!v.groups.length) groups.replaceChildren(h("p.hint", {}, "Create a server and its backups appear here."));
  });
}
