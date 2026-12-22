"use strict";

// The file browser and editor of one server.

// upload sends a file and reports progress, which fetch cannot do. Each one
// shows in a corner of the page with a Cancel button, whichever page it was
// started from, and leaving the page while one runs asks first.
const uploading = new Set();
addEventListener("beforeunload", e => { if (uploading.size) e.preventDefault(); });

function uploadsBox() {
  let box = document.getElementById("uploads");
  if (!box) { box = h("div", { id: "uploads", role: "status" }); document.body.append(box); }
  return box;
}

function upload(method, path, file, progress) {
  return new Promise((ok, fail) => {
    const x = new XMLHttpRequest();
    const label = h("span", {}, "Uploading " + file.name), bar = h("progress", { max: 100, value: 0 });
    const row = h("div.upload", {}, label, bar, h("button.small", { type: "button", onclick: () => x.abort() }, "Cancel"));
    uploadsBox().append(row);
    uploading.add(x);
    const end = () => { uploading.delete(x); row.remove(); };
    x.open(method, "/api" + path);
    x.setRequestHeader("X-Basalt", "1");
    x.upload.onprogress = e => {
      if (!e.lengthComputable || !e.total) return;
      const p = Math.round(e.loaded / e.total * 100);
      bar.value = p;
      setText(label, (p === 100 ? "Finishing " : "Uploading ") + file.name + (p === 100 ? "" : ", " + p + "%"));
      progress(p);
    };
    // The machine removes the half-written file when the upload stops.
    x.onabort = () => { end(); fail(Object.assign(new Error("The upload of " + file.name + " was cancelled."), { cancelled: true })); };
    x.onerror = () => { end(); fail(new Error("The upload was interrupted.")); };
    x.onload = () => {
      end();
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
const isArchive = name => /\.(zip|tar\.gz|tgz|tar)$/i.test(name);
const editable = f => f.size <= 1048576 && !/\.(jar|zip|gz|dat|dat_old|mca|mcc|nbt|png|jpg|db|sqlite|lock|disabled)$/i.test(f.name);

// fileClip holds what was cut or copied until it's pasted, across folders.
let fileClip = null; // { server, dir, names, cut }
const DRAG = "application/x-basalt-files";
const countText = n => n === 1 ? "1 item" : n + " items";

// pickFolder lets the person walk the server's folders and pick one.
function pickFolder(server, title, action, start, skip) {
  return new Promise(done => {
    let at = start, chosen = null;
    const crumbs = h("nav.crumbs"), list = h("ul.rows.folders"), err = h("p.error", { role: "alert" });
    const go = h("button.primary", { type: "submit" }, action);
    const show = async p => {
      let items;
      try { items = await api("GET", serverPath(server.id) + "/files?path=" + encodeURIComponent(p || ".")); } catch (e) { setText(err, e.message); return; }
      at = p;
      setText(err, "");
      crumbs.replaceChildren(h("a", { href: "", onclick: e => { e.preventDefault(); show(""); } }, server.name));
      p.split("/").filter(Boolean).forEach((part, i, all) => crumbs.append(" / ",
        h("a", { href: "", onclick: e => { e.preventDefault(); show(all.slice(0, i + 1).join("/")); } }, part)));
      const dirs = items.filter(f => f.dir && !skip.includes(joinPath(p, f.name)));
      list.replaceChildren(...(dirs.length ? dirs.map(f => h("li", {}, h("button.link", { type: "button", onclick: () => show(joinPath(p, f.name)) },
        h("i.dir"), f.name))) : [h("li.hint", {}, "No folders inside.")]));
    };
    const box = h("dialog", { onclose: () => { box.remove(); done(chosen); } }, h("form", {
      onsubmit: e => { e.preventDefault(); chosen = at; box.close(); },
    }, h("h2", {}, title), crumbs, list, err,
      h("div.row", {}, go, h("button", { type: "button", onclick: () => box.close() }, "Cancel"))));
    document.body.append(box);
    box.showModal();
    show(start);
  });
}

function filesTab(body, server, path) {
  const base = serverPath(server.id) + "/files", me = visit;
  // useWorld swaps the server's world for the one in an archive in its folder.
  const useWorld = async (p, remove) => {
    await api("POST", serverPath(server.id) + "/world?path=" + encodeURIComponent(p) + (remove ? "&remove=1" : ""));
    toast("Putting in the new world. The console shows how it's going.");
    location.hash = "#/server/" + server.id + "/console";
  };
  // unpackBox asks where an archive goes: here, a new folder or another
  // folder, and whether to leave out the one folder it keeps everything in.
  const unpackBox = async (name, p) => {
    let info;
    try { info = await api("GET", url("/archive", p)); } catch (e) { toast(e.message); return; }
    const stem = name.replace(/\.(zip|tar\.gz|tgz|tar)$/i, "");
    const here = path || ".";
    const choice = v => h("input", { type: "radio", name: "unpack-where", value: v, checked: v === "here" });
    const other = h("input", { value: path, placeholder: "Top of the server", spellcheck: false, autocomplete: "off", ariaLabel: "Folder to unpack into" });
    const strip = h("input", { type: "checkbox", checked: !!info.top });
    const stripBox = info.top && h("label.check", {}, strip, h("span", {}, "Leave out the folder \u201c" + info.top + "\u201d",
      h("span.hint", {}, "Everything in the archive is inside it, so its contents go straight into the folder you chose.")));
    const pick = h("div.access", {}, h("fieldset", {}, h("legend", {}, "Where"),
      h("label.check", {}, choice("here"), h("span", {}, "Here, in " + (path ? path.split("/").pop() : server.name))),
      h("label.check", {}, choice("new"), h("span", {}, "In a new folder named \u201c" + stem + "\u201d")),
      h("label.check", {}, choice("other"), h("span", {}, "In another folder", h("span.hint", {}, "A folder of this server, such as mods or world/datapacks.")))),
      other, stripBox);
    const where = () => pick.querySelector("input[name=unpack-where]:checked").value;
    const sync = () => { other.hidden = where() !== "other"; if (stripBox) stripBox.hidden = where() === "new"; };
    pick.addEventListener("change", sync);
    sync();
    const go = async replace => {
      const w = where();
      let q = url("/unpack", p);
      if (w !== "new") q += "&to=" + encodeURIComponent(w === "here" ? here : other.value.trim().replace(/^\/+|\/+$/g, "") || ".") + (info.top && strip.checked ? "&strip=1" : "") + (replace ? "&replace=1" : "");
      toast("Unpacking " + name);
      try { return await api("POST", q); } catch (e) {
        if (!e.data || !e.data.count || replace) throw e;
        const n = e.data.count, list = e.data.names.join(", ") + (n > e.data.names.length ? " and " + (n - e.data.names.length) + " more" : "");
        if (!await ask("Replace " + (n === 1 ? "a file" : n + " files") + "?", "Already there: " + list + ". The rest of what's there stays as it is.", "Replace")) throw new Error("Nothing was unpacked.");
        return go(true);
      }
    };
    const box = confirmBox("Unpack " + name, "", "Unpack", false, async () => {
      const r = await go(false);
      toast("Unpacked into " + (r.folder === "." ? server.name : r.folder.split("/").pop()));
      open();
    });
    box.querySelector("form > p").replaceWith(h("p.hint", {}, info.files + (info.files === 1 ? " file, " : " files, ") + fileSize(info.size) + " unpacked."), pick);
  };
  const worldText = "BasaltOS backs the server up first, then swaps its world for the one in the archive. The old world's nether and end go too, since they wouldn't match. " +
    "The server has to be stopped. A world zipped from .minecraft/saves works as it is.";
  const url = (kind, p) => base + kind + "?path=" + encodeURIComponent(p);
  const link = p => "#/server/" + server.id + "/files" + p.split("/").filter(Boolean).map(x => "/" + encodeURIComponent(x)).join("");

  // shift moves or copies names from dir into to, asking before it replaces
  // anything or copies a world that's being played.
  const shift = async (copy, dir, names, to, opts = {}) => {
    try {
      const r = await api("POST", url(copy ? "/copy" : "/move", dir || "."), { names, to: to || ".", ...opts });
      const where = to ? to.split("/").pop() : server.name;
      toast((copy ? "Copied " : "Moved ") + countText(names.length) + " to " + where +
        (r.skipped ? ". Left out " + r.skipped + (r.skipped === 1 ? " link or special file." : " links or special files.") : ""));
      return true;
    } catch (e) {
      const d = e.data || {};
      if (d.world && !opts.evenIfRunning) {
        if (await ask(copy ? "Copy while the server runs?" : "Move while the server runs?", d.error, copy ? "Copy anyway" : "Move anyway"))
          return shift(copy, dir, names, to, { ...opts, evenIfRunning: true });
      } else if (d.count && !opts.replace) {
        const list = d.names.join(", ") + (d.count > d.names.length ? " and " + (d.count - d.names.length) + " more" : "");
        if (await ask("Replace " + (d.count === 1 ? "it" : d.count + " items") + "?", "Already in that folder: " + list + ". Replacing deletes what's there now.", "Replace"))
          return shift(copy, dir, names, to, { ...opts, replace: true });
      } else toast(e.message);
      return false;
    }
  };
  const readDrag = e => { try { return JSON.parse(e.dataTransfer.getData(DRAG)); } catch { return null; } };
  // dropTarget lets files dragged from this page be dropped into folder p.
  const dropTarget = (el, p) => {
    el.addEventListener("dragover", e => {
      if (!e.dataTransfer.types.includes(DRAG)) return;
      e.preventDefault();
      e.stopPropagation();
      e.dataTransfer.dropEffect = "move";
      el.classList.add("target");
    });
    el.addEventListener("dragleave", () => el.classList.remove("target"));
    el.addEventListener("drop", async e => {
      if (!e.dataTransfer.types.includes(DRAG)) return;
      e.preventDefault();
      e.stopPropagation();
      el.classList.remove("target");
      const d = readDrag(e);
      if (!d || d.server !== server.id || d.dir === p || d.names.some(n => joinPath(d.dir, n) === p)) return;
      if (await shift(false, d.dir, d.names, p)) open();
    });
  };

  const crumbs = h("nav.crumbs", { ariaLabel: "Folder" }, h("a", { href: link("") }, server.name));
  path.split("/").filter(Boolean).forEach((part, i, all) => crumbs.append(" / ", h("a", { href: link(all.slice(0, i + 1).join("/")) }, part)));
  [...crumbs.querySelectorAll("a")].forEach((a, i, all) => { if (i < all.length - 1 || !path) dropTarget(a, path.split("/").filter(Boolean).slice(0, i).join("/")); });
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
      let replace = false, sent = 0;
      try {
        const made = new Set();
        for (const [name] of items) name.split("/").slice(0, -1).forEach((_, i, p) => made.add(p.slice(0, i + 1).join("/")));
        for (const d of made) await api("POST", url("/folder", joinPath(path, d)));
        for (const [i, [name, file]] of items.entries()) {
          const go = () => upload("PUT", url("/upload", joinPath(path, name)) + (replace ? "&replace=1" : ""), file, () => {});
          try { await go(); } catch (e) {
            if (e.status !== 412) throw e;
            if (!await ask("Replace files?", name + " is already there. Replace it" + (items.length > 1 ? ", and any others that are too?" : "?"), "Replace")) { toast("Upload stopped"); break; }
            replace = true;
            await go();
          }
          sent++;
          if (i === items.length - 1) toast(items.length === 1 ? name + " uploaded" : items.length + " files uploaded");
        }
      } catch (e) {
        toast(e.cancelled && items.length > 1 ? "Upload stopped. " + sent + " of " + items.length + " files got there." : e.message);
      }
      if (me === visit) open();
    };
    files.addEventListener("change", () => send([...files.files].map(f => [f.name, f])));
    // A world arrives as an archive, is put in place, and the archive goes.
    const world = h("input", { type: "file", accept: ".zip,.tar.gz,.tgz,.tar", hidden: true });
    world.addEventListener("change", async () => {
      const file = world.files[0];
      world.value = "";
      if (!file) return;
      try {
        const s = (await api("GET", "/overview")).servers.find(x => x.id === server.id);
        if (s && !["stopped", "crashed"].includes(s.status)) throw new Error("Stop the server first. A world can't be swapped while it's being played.");
        if (!await ask("Use " + file.name + " as the world?", worldText, "Upload and use")) return;
        // Its own name, so the console names it; another if that's taken.
        let name = file.name.replace(/[\/\\\x00-\x1f]/g, "-").replace(/^\.+/, "") || "world.zip";
        const put = () => upload("PUT", url("/upload", name), file, () => {});
        try { await put(); } catch (e) {
          if (e.status !== 412) throw e;
          name = "uploaded-" + Date.now() + "-" + name;
          await put();
        }
        await useWorld(name, true);
      } catch (e) { toast(e.message); }
    });
    tree.addEventListener("change", () => send([...tree.files].map(f => [f.webkitRelativePath || f.name, f])));

    const sel = new Set(), boxes = new Map();
    const row = f => {
      const p = joinPath(path, f.name);
      const name = f.dir || editable(f) ? h("a", { href: link(p) }, f.name) : h("span", {}, f.name);
      const pick = h("input", { type: "checkbox", disabled: f.managed, ariaLabel: "Select " + f.name,
        onchange: () => { if (pick.checked) sel.add(f.name); else sel.delete(f.name); picked(); } });
      if (!f.managed) boxes.set(f.name, pick);
      const tr = h("tr", { draggable: !f.managed }, h("td.pick", {}, h("label.pickbox", {}, pick)), h("td.name", {}, h(f.dir ? "i.dir" : "i.file"), name, f.managed && h("span.hint", {}, " looked after by BasaltOS")),
        h("td.size", {}, f.dir ? "" : fileSize(f.size)), h("td.when", {}, new Date(f.modified).toLocaleString([], { dateStyle: "medium", timeStyle: "short" })),
        h("td.do", {}, h("a.button.small", { href: "/api" + url(f.dir ? "/zip" : "/download", p), download: f.dir ? f.name + ".zip" : f.name,
          title: f.dir ? "Download this folder as a .zip" : null }, "Download"),
          !f.dir && isArchive(f.name) && h("button.small", { onclick: () => unpackBox(f.name, p) }, "Unpack"),
          !f.dir && isArchive(f.name) && h("button.small", {
            onclick: () => confirmBox("Use " + f.name + " as the world?", worldText, "Use as the world", false, () => useWorld(p, false)),
          }, "Use as the world"),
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
      // Dragging a selected row takes the whole selection along.
      tr.addEventListener("dragstart", e => {
        const names = sel.has(f.name) ? [...sel] : [f.name];
        e.dataTransfer.setData(DRAG, JSON.stringify({ server: server.id, dir: path, names }));
        e.dataTransfer.effectAllowed = "move";
      });
      if (f.dir) dropTarget(tr, p);
      return tr;
    };

    // What's selected, and what can be done with it.
    const selBar = h("div.row.selbar", { hidden: true });
    const all = h("input", { type: "checkbox", ariaLabel: "Select everything in this folder",
      onchange: () => { for (const [n, b] of boxes) { b.checked = all.checked; if (all.checked) sel.add(n); else sel.delete(n); } picked(); } });
    const clip = cut => { fileClip = { server: server.id, dir: path, names: [...sel], cut }; toast(countText(sel.size) + (cut ? " cut. " : " copied. ") + "Open a folder and press Paste."); clear(); };
    const clear = () => { sel.clear(); for (const b of boxes.values()) b.checked = false; picked(); };
    const picked = () => {
      all.checked = boxes.size > 0 && sel.size === boxes.size;
      all.indeterminate = sel.size > 0 && sel.size < boxes.size;
      selBar.hidden = !sel.size;
      if (!sel.size) return;
      const names = [...sel], skip = names.map(n => joinPath(path, n));
      const to = async copy => {
        const dest = await pickFolder(server, (copy ? "Copy " : "Move ") + countText(names.length) + " to", copy ? "Copy here" : "Move here", path, copy ? [] : skip);
        if (dest !== null && (copy || dest !== path) && await shift(copy, path, names, dest)) open();
      };
      selBar.replaceChildren(h("b", {}, countText(sel.size) + " selected"),
        h("button.small", { onclick: () => clip(true) }, "Cut"), h("button.small", { onclick: () => clip(false) }, "Copy"),
        h("button.small", { onclick: () => to(false) }, "Move to…"), h("button.small", { onclick: () => to(true) }, "Copy to…"),
        h("a.button.small", { href: "/api" + url("/zip", path || ".") + names.map(n => "&name=" + encodeURIComponent(n)).join(""), download: "" }, "Download as .zip"),
        h("button.small", {
          onclick: async () => {
            try { const r = await api("POST", url("/zip", path || "."), { names }); toast("Made " + r.name); open(); } catch (e) { toast(e.message); }
          },
        }, "Make a .zip"),
        h("button.small.danger", {
          onclick: () => confirmBox("Delete " + (names.length === 1 ? names[0] : countText(names.length)) + "?",
            "Folders are deleted with everything inside. There is no undo.", "Delete", false,
            async () => { await api("POST", url("/delete", path || "."), { names }); open(); }),
        }, "Delete"),
        h("button.small.quiet", { onclick: clear }, "Clear"));
    };
    // Paste what was cut or copied, here.
    const pasteable = fileClip && fileClip.server === server.id && !(fileClip.cut && fileClip.dir === path);
    const paste = pasteable && h("button", {
      onclick: async () => {
        const c = fileClip;
        if (await shift(!c.cut, c.dir, c.names, path)) {
          if (c.cut) fileClip = null;
          open();
        }
      },
    }, "Paste " + countText(fileClip.names.length));
    const create = (title, action, run) => h("button", { onclick: () => askText(title, "Name", "", action, async n => { if (n.includes("/")) throw new Error("A name can't contain a slash."); await run(joinPath(path, n)); }) }, title);
    const drop = h("div.drop", {}, h("div.row.filebar", {}, h("button.primary", { onclick: () => files.click() }, "Upload files"), h("button", { onclick: () => tree.click() }, "Upload folder"),
      create("New folder", "Create", async p => { await api("POST", url("/folder", p)); open(); }),
      create("New file", "Create", async p => { await api("PUT", url("/text", p), { text: "", modified: 0 }); location.hash = link(p); }),
      !path && h("button", { onclick: () => world.click(), title: "A .zip of a world, such as one from .minecraft/saves" }, "Upload a world"),
      h("a.button", { href: "/api" + url("/zip", path || "."), download: (path.split("/").pop() || server.name) + ".zip" }, "Download as .zip"), paste, files, tree, world),
      selBar,
      !list.length ? h("p.hint", {}, "This folder is empty. Drop files here to upload them.") :
        h("div.scroll", {}, h("table.files", {}, h("thead", {}, h("tr", {}, h("th.pick", {}, h("label.pickbox", {}, all)), ["Name", "Size", "Changed", ""].map(t => h("th", {}, t)))), h("tbody", {}, list.map(row)))));
    // Files dragged in from the computer are uploaded. Files dragged within
    // the page are handled by the folder they're dropped on.
    const fromPage = e => e.dataTransfer.types.includes(DRAG);
    drop.addEventListener("dragover", e => { if (fromPage(e)) return; e.preventDefault(); drop.classList.add("over"); });
    drop.addEventListener("dragleave", e => { if (!drop.contains(e.relatedTarget)) drop.classList.remove("over"); });
    drop.addEventListener("drop", e => {
      if (fromPage(e)) return;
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
