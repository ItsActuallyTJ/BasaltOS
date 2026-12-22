"use strict";

// The getting-started list on the home page, for owners. Each step is ticked
// from what the machine knows, so it moves on by itself as things get done.

function checklistSection() {
  const box = h("section.checklist", { hidden: true, "aria-labelledby": "start-title" });
  let drawn = "";
  const answer = async body => {
    try { draw(await api("PUT", "/checklist", body)); } catch (e) { toast(e.message); }
  };
  const draw = v => {
    const sig = JSON.stringify(v);
    if (sig === drawn) return; // so a button isn't swapped out under the pointer
    drawn = sig;
    box.hidden = v.hidden;
    if (v.hidden) return;
    const done = v.steps.filter(s => s.done).length;
    const server = v.server && "#/server/" + v.server;
    const steps = {
      server: ["Make a server", "Pick a version and how much memory it gets, and BasaltOS sets it up.",
        h("a.button.small.primary", { href: "#/new" }, "New server")],
      backups: ["Keep backups off this machine", "Plug in a USB drive or turn on cloud backups, so a broken disk doesn't take your worlds with it.",
        h("a.button.small", { href: "#/backups" }, "Set up backups")],
      whitelist: ["Choose who can play", "Turn on the whitelist so only the players you add can join.", server && [
        h("a.button.small", { href: server + "/players" }, "Open the Players tab"),
        h("button.small", { onclick: () => answer({ noWhitelist: true }) }, "Leave it open")]],
      share: ["Tell your friends how to join", v.server
        ? "At home they join at " + joinAddress(v.port) + ". For friends elsewhere, choose \u201cThrough my router\u201d or BasaltOS Relay under Who can join."
        : "Once there's a server, its address is on its page.", server && [
        h("a.button.small", { href: server + "/settings" }, "Who can join"),
        h("button.small", { onclick: () => answer({ shared: true }) }, "Done")]],
    };
    box.replaceChildren(
      h("div.listhead", {}, h("h2", { id: "start-title" }, done === v.steps.length ? "You're all set" : "Getting started"),
        h("span.hint", {}, done + " of " + v.steps.length + " done")),
      h("ol.steps", {}, v.steps.map(s => {
        const [title, text, act] = steps[s.id];
        return h("li" + (s.done ? ".done" : ""), {}, h("span.tick", { ariaHidden: "true" }),
          h("div", {}, h("b", {}, title), s.done ? h("span.hint", {}, " Done") : h("p.hint", {}, text),
            !s.done && act && h("div.row", {}, act)));
      })),
      h("button.small.quiet", {
        onclick: async () => { await answer({ hidden: true }); toast("Hidden. The System page can bring it back."); },
      }, "Hide this list"));
  };
  pollPath("/checklist", 10, (v, e) => { if (v) draw(v); else if (e) box.hidden = true; });
  return box;
}

// For the System page: brings the list back once it's been hidden.
function checklistReturn() {
  const box = h("div");
  api("GET", "/checklist").then(v => {
    if (!v.hidden) return;
    box.replaceChildren(h("section", {}, h("h2", {}, "Getting started"),
      h("p", {}, "The list of first steps is hidden from the home page."),
      h("button", { onclick: async () => { await api("PUT", "/checklist", { hidden: false }); location.hash = "#/"; } }, "Show it again")));
  }).catch(() => {});
  return box;
}
