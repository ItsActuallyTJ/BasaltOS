"use strict";

// The file browser and editor of one server.

// upload sends a file and reports progress, which fetch cannot do.
function upload(method, path, file, progress) {
  return new Promise((ok, fail) => {
    const x = new XMLHttpRequest();
    x.open(method, "/api" + path);
    x.setRequestHeader("X-Basalt", "1");
    x.upload.onprogress = e => { if (e.lengthComputable && e.total) progress(Math.round(e.loaded / e.total * 100)); };
    x.onerror = () => fail(new Error("The upload was interrupted."));
    x.onload = () => {
      if (x.status === 200) { try { return ok(JSON.parse(x.responseText)); } catch { return ok(null); } }
      let text = "";
      try { text = JSON.parse(x.responseText).error; } catch { /* not ours */ }
      fail(Object.assign(new Error(text || "The upload failed (" + x.status + ")."), { status: x.status }));
    };
    x.send(file);
  });
}

const joinPath = (a, b) => a ? a + "/" + b : b;
const fileSize = n => n < 1024 ? n + " B" : n < 1048576 ? (n / 1024).toFixed(0) + " KB" : gb(Math.round(n / 1048576));
const editable = f => f.size <= 1048576 && !/\.(jar|zip|gz|dat|dat_old|mca|mcc|nbt|png|jpg|db|sqlite|lock|disabled)$/i.test(f.name);

function filesTab(body, server, path) {
  const base = serverPath(server.id) + "/files", me = visit;
  const url = (kind, p) => base + kind + "?path=" + encodeURIComponent(p);
  const link = p => "#/server/" + server.id + "/files" + p.split("/").filter(Boolean).map(x => "/" + encodeURIComponent(x)).join("");

  const crumbs = h("nav.crumbs", { ariaLabel: "Folder" }, h("a", { href: link("") }, server.name));
  path.split("/").filter(Boolean).forEach((part, i, all) => crumbs.append(" / ", h("a", { href: link(all.slice(0, i + 1).join("/")) }, part)));
  const area = h("div");
  body.append(crumbs, area);

  // The address may name a folder or a file: try it as a folder first.
  const open = async () => {
    let list;
    try { list = await api("GET", url("", path)); } catch (e) {
      if (me !== visit) return;
      if (path) return editor();
      area.replaceChildren(h("p", {}, e.message));
      return;
    }
    if (me === visit) folder(list);
  };

  const folder = list => {
    const files = h("input", { type: "file", multiple: true, hidden: true }), tree = h("input", { type: "file", webkitdirectory: true, hidden: true });
    const send = async items => { // [path, file] pairs
      let replace = false;
      try {
        const made = new Set();
        for (const [name] of items) name.split("/").slice(0, -1).forEach((_, i, p) => made.add(p.slice(0, i + 1).join("/")));
        for (const d of made) await api("POST", url("/folder", joinPath(path, d)));
        for (const [i, [name, file]] of items.entries()) {
          const go = () => upload("PUT", url("/upload", joinPath(path, name)) + (replace ? "&replace=1" : ""), file,
            p => toast("Uploading " + name + ", " + p + "%" + (items.length > 1 ? " (" + (i + 1) + " of " + items.length + ")" : "")));
          try { await go(); } catch (e) {
            if (e.status !== 412) throw e;
            if (!await ask("Replace files?", name + " is already there. Replace it" + (items.length > 1 ? ", and any others that are too?" : "?"), "Replace")) { toast("Upload stopped"); break; }
            replace = true;
            await go();
          }
          if (i === items.length - 1) toast(items.length === 1 ? name + " uploaded" : items.length + " files uploaded");
        }
      } catch (e) { toast(e.message); }
      if (me === visit) open();
    };
    files.addEventListener("change", () => send([...files.files].map(f => [f.name, f])));
    tree.addEventListener("change", () => send([...tree.files].map(f => [f.webkitRelativePath || f.name, f])));

    const row = f => {
      const p = joinPath(path, f.name);
      const name = f.dir || editable(f) ? h("a", { href: link(p) }, f.name) : h("span", {}, f.name);
      return h("tr", {}, h("td.name", {}, h(f.dir ? "i.dir" : "i.file"), name, f.managed && h("span.hint", {}, " looked after by BasaltOS")),
        h("td", {}, f.dir ? "" : fileSize(f.size)), h("td", {}, new Date(f.modified).toLocaleString([], { dateStyle: "medium", timeStyle: "short" })),
        h("td.do", {}, !f.dir && h("a.button.small", { href: "/api" + url("/download", p), download: f.name }, "Download"),
          !f.managed && h("button.small", {
            onclick: () => askText("Rename " + f.name, "New name", f.name, "Rename", async to => {
              if (to.includes("/")) throw new Error("A name can't contain a slash.");
              await api("POST", url("/rename", p), { to: joinPath(path, to) });
              open();
            }),
          }, "Rename"),
          !f.managed && h("button.small.danger", {
            onclick: () => confirmBox("Delete " + f.name + "?", f.dir ? "Everything inside is deleted too. There is no undo." : "There is no undo.", "Delete", false,
              async () => { await api("DELETE", url("", p)); open(); }),
          }, "Delete")));
    };
    const create = (title, action, run) => h("button", { onclick: () => askText(title, "Name", "", action, async n => { if (n.includes("/")) throw new Error("A name can't contain a slash."); await run(joinPath(path, n)); }) }, title);
    const drop = h("div.drop", {}, h("div.row.filebar", {}, h("button.primary", { onclick: () => files.click() }, "Upload files"), h("button", { onclick: () => tree.click() }, "Upload folder"),
      create("New folder", "Create", async p => { await api("POST", url("/folder", p)); open(); }),
      create("New file", "Create", async p => { await api("PUT", url("/text", p), { text: "", modified: 0 }); location.hash = link(p); }), files, tree),
      !list.length ? h("p.hint", {}, "This folder is empty. Drop files here to upload them.") :
        h("div.scroll", {}, h("table", {}, h("thead", {}, h("tr", {}, ["Name", "Size", "Changed", ""].map(t => h("th", {}, t)))), h("tbody", {}, list.map(row)))));
    drop.addEventListener("dragover", e => { e.preventDefault(); drop.classList.add("over"); });
    drop.addEventListener("dragleave", e => { if (!drop.contains(e.relatedTarget)) drop.classList.remove("over"); });
    drop.addEventListener("drop", e => {
      e.preventDefault();
      drop.classList.remove("over");
      const items = [...e.dataTransfer.items].filter(i => i.kind === "file");
      if (items.some(i => i.webkitGetAsEntry && i.webkitGetAsEntry()?.isDirectory)) { toast("Use Upload folder for folders."); return; }
      send(items.map(i => i.getAsFile()).map(f => [f.name, f]));
    });
    area.replaceChildren(drop);
  };

  const editor = async () => {
    let f;
    try { f = await api("GET", url("/text", path)); } catch (e) {
      if (me === visit) area.replaceChildren(h("p", {}, e.message), h("div.row", {}, h("a.button", { href: "/api" + url("/download", path), download: "" }, "Download")));
      return;
    }
    if (me !== visit) return;
    let saved = f.text;
    const text = h("textarea", { value: f.text, spellcheck: false, readOnly: f.managed, ariaLabel: path, wrap: "off" });
    const err = h("p.error", { role: "alert", hidden: true }), save = h("button.primary", { disabled: true }, "Save");
    const dirty = () => text.value !== saved;
    const store = async () => {
      if (!dirty() || f.managed) return;
      const now = text.value;
      save.disabled = true;
      err.hidden = true;
      try { f.modified = (await api("PUT", url("/text", path), { text: now, modified: f.modified })).modified; saved = now; toast("Saved"); }
      catch (e) { err.textContent = e.message; err.hidden = false; }
      save.disabled = !dirty();
    };
    save.addEventListener("click", store);
    text.addEventListener("input", () => { save.disabled = !dirty(); });
    text.addEventListener("keydown", e => { if ((e.ctrlKey || e.metaKey) && e.key === "s") { e.preventDefault(); store(); } });
    const warn = e => { if (dirty()) e.preventDefault(); };
    addEventListener("beforeunload", warn);
    const here = location.hash;
    mayLeave = async () => {
      if (dirty() && location.hash !== here) {
        const to = location.hash;
        history.replaceState(null, "", here);
        if (!await ask("Leave without saving?", "Your changes to " + path.split("/").pop() + " will be lost.", "Leave")) return false;
        history.replaceState(null, "", to);
      }
      mayLeave = async () => true;
      removeEventListener("beforeunload", warn);
      return true;
    };
    area.replaceChildren(...[path === "server.properties" && h("p.hint", {}, "BasaltOS sets server-port from the Settings page each time the server starts."),
      f.managed && h("p.hint", {}, "BasaltOS looks after this file, so you can read it but not change it."), text, err, h("div.row", {}, save,
        h("a.button", { href: link(path.split("/").slice(0, -1).join("/")) }, "Back to folder"))].filter(Boolean));
  };
  open();
}
