"use strict";

// The Updates part of the System page: see whether a newer BasaltOS is out,
// download it, and restart into it. Nothing installs without the button.

function updatesSection() {
  const status = h("p"), done = h("p"), err = h("p.error", { role: "alert" }), actions = h("div.row");
  const bar = h("progress", { max: 100, value: 0, hidden: true });
  const test = h("input", { type: "checkbox" });
  let busy = false, drawn = "";

  const run = async (fn) => {
    if (busy) return;
    busy = true;
    setText(err, "");
    try { await fn(); } catch (x) { setText(err, x.message); }
    busy = false;
    drawn = "";
  };
  const check = h("button", { onclick: () => run(() => api("POST", "/update/check")) }, "Check for updates");
  test.addEventListener("change", () => run(async () => {
    try { await api("PUT", "/update/test", { on: test.checked }); }
    catch (x) { test.checked = !test.checked; throw x; }
    await api("POST", "/update/check");
  }));

  pollPath("/update", 2, (u, e) => {
    if (e) { setText(err, e.message); return; }
    const sig = JSON.stringify(u);
    if (sig === drawn) return;
    drawn = sig;
    if (document.activeElement !== test) test.checked = u.testUpdates;
    setText(done, !u.result ? "" : u.result.ok ? "Updated to BasaltOS " + u.result.version + "." : u.result.message);
    done.className = u.result && !u.result.ok ? "error" : "good";
    if (!busy) setText(err, u.problem || "");
    const name = "BasaltOS " + u.available + (u.test ? " (test version)" : "");
    bar.hidden = u.state !== "downloading";
    bar.value = u.progress;
    const whatsNew = u.page ? h("a", { href: u.page, target: "_blank", rel: "noopener" }, "What's new") : "";
    switch (u.state) {
      case "checking":
        setText(status, "Checking for updates...");
        actions.replaceChildren();
        break;
      case "downloading":
        setText(status, "Downloading " + name + ": " + u.progress + "%");
        actions.replaceChildren();
        break;
      case "ready":
        setText(status, name + " is downloaded and ready to install.");
        actions.replaceChildren(h("button.primary", {
          disabled: !u.canInstall,
          title: u.canInstall ? "" : "Updating works on a BasaltOS machine, not in dev mode.",
          onclick: () => confirmBox("Update to " + name + "?",
            "Every world is saved and the servers stop. The machine restarts, updates itself in a few minutes and starts again. " +
            "Servers that were running come back by themselves. Worlds and settings are not touched.",
            "Restart and update", false, async () => { await api("POST", "/update/install"); toast("Saving worlds, then restarting to update."); }),
        }, "Restart and update"), whatsNew);
        break;
      case "restarting":
        setText(status, "Restarting to update. This page comes back in a few minutes, and you'll need to sign in again.");
        actions.replaceChildren();
        break;
      default:
        if (u.available) {
          setText(status, name + " is available. You have " + u.current + ".");
          actions.replaceChildren(h("button.primary", { onclick: () => run(() => api("POST", "/update/download")) },
            "Download (" + gb(u.sizeMB) + ")"), whatsNew);
        } else {
          setText(status, "You have BasaltOS " + u.current + "." + (u.checked ? " It's the newest as of " +
            new Date(u.checked * 1000).toLocaleString([], { dateStyle: "medium", timeStyle: "short" }) + "." : ""));
          actions.replaceChildren(check);
        }
    }
  });
  return h("div", {}, done, status, bar, err, actions,
    h("p.hint", {}, "BasaltOS looks for a new version once a day, and only installs one when you press the button. Updates are checked against the project's signature before anything changes."),
    h("label.check", {}, test, h("span", {}, "Offer test versions", h("span.hint", {}, "Versions marked as test releases, for trying changes before everyone gets them."))));
}
