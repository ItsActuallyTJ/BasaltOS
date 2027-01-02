"use strict";

// The Discord alerts part of the System page: a webhook the person pastes
// in, which messages to send, and a test. The page never sees the webhook
// again once it's saved, only its first digits.

function alertsSection(onState = () => {}) {
  const status = h("p"), err = h("p.error", { role: "alert" }), form = h("div"), actions = h("div.row");
  const kinds = [
    ["crashes", "A server crashes"],
    ["backups", "A backup fails, or the backup drive is missing"],
    ["disk", "A disk is nearly full, wearing out or failing"],
    ["updates", "An update to BasaltOS is ready"],
    ["players", "Players join and leave"],
  ];
  const boxes = Object.fromEntries(kinds.map(([k]) => [k, h("input", { type: "checkbox" })]));
  const hook = h("input", { type: "password", autocomplete: "off", spellcheck: false, placeholder: "https://discord.com/api/webhooks/..." });
  const hookRow = h("label", {}, h("span", {}, "Webhook link"), hook,
    h("p.hint", {}, "In Discord, open the channel's settings, then Integrations, Webhooks. Make a webhook and copy its URL. Anyone with the link can post in that channel, so BasaltOS keeps it private."));
  let on = false, editing = false, choosing = false, drawn = "";

  // Redraw at once after a change, not at the next poll.
  const refresh = async () => { try { last = await api("GET", "/alerts"); drawn = JSON.stringify(last) + editing; draw(last); } catch (x) { setText(err, x.message); } };
  const chosen = () => Object.fromEntries(kinds.map(([k]) => [k, boxes[k].checked]));
  const save = async (webhook) => {
    setText(err, "");
    try {
      await api("PUT", "/alerts", { webhook, ...chosen() });
      hook.value = "";
      editing = false;
      await refresh();
      return true;
    } catch (x) { setText(err, x.message); return false; }
  };
  for (const [k] of kinds) boxes[k].addEventListener("change", () => { if (on && !editing) save(""); });

  const turnOn = h("button.primary", {
    onclick: async () => { if (await save(hook.value)) toast("Discord alerts are on. Send a test message to check."); },
  }, "Turn on alerts");
  const saveHook = h("button.primary", { onclick: async () => { if (await save(hook.value)) toast("Saved the new webhook."); } }, "Save webhook");
  const test = h("button", {
    onclick: async () => {
      setText(err, "");
      test.disabled = true;
      try { await api("POST", "/alerts/test"); toast("Sent. Look in the Discord channel."); } catch (x) { setText(err, x.message); }
      test.disabled = false;
      refresh();
    },
  }, "Send a test");
  const change = h("button.quiet", { onclick: () => { editing = true; drawn = ""; draw(last); } }, "Change webhook");
  // Once it's on, the list of alerts stays folded away until asked for.
  const choose = h("button", { onclick: () => { choosing = !choosing; draw(last); } }, "Choose alerts");
  const off = h("button.quiet", {
    onclick: () => confirmBox("Turn off Discord alerts?", "BasaltOS stops sending messages and forgets the webhook. The webhook itself stays in Discord until you delete it there.",
      "Turn off", false, async () => { await api("DELETE", "/alerts"); setText(err, ""); refresh(); }),
  }, "Turn off");

  let last = null;
  function draw(v) {
    on = v.on;
    onState(v);
    if (document.activeElement?.type !== "checkbox") {
      for (const [k] of kinds) boxes[k].checked = on ? !!v[k] : k !== "players";
    }
    const picked = kinds.filter(([k]) => v[k]).map(([, label]) => { const t = label.split(",")[0]; return t[0].toLowerCase() + t.slice(1); });
    setText(status, !on ? "Get a message in a Discord channel when something needs you."
      : (picked.length ? "When " + (picked.length > 1 ? picked.slice(0, -1).join(", ") + " or " + picked.at(-1) : picked[0]) + "." : "No alerts chosen.") +
        (v.lastSent ? " The last message went " + ago(v.lastSent) + "." : ""));
    setText(err, v.problem || "");
    form.replaceChildren(!on || editing ? hookRow : "",
      !on || editing || choosing ? h("fieldset.alertkinds", {}, h("legend", {}, "Send a message when"), ...kinds.map(([k, label]) => h("label.check", {}, boxes[k], h("span", {}, label)))) : "");
    setText(choose, choosing ? "Done" : "Choose alerts");
    actions.replaceChildren(...(!on ? [turnOn] : editing ? [saveHook, h("button", { onclick: () => { editing = false; hook.value = ""; draw(last); } }, "Cancel")] : [choose, test, change, off]));
  }

  pollPath("/alerts", 5, (v, e) => {
    if (e) { setText(err, e.message); return; }
    last = v;
    const sig = JSON.stringify(v) + editing;
    if (sig === drawn) return;
    drawn = sig;
    draw(v);
  });
  return h("div", {}, status, form, err, actions);
}
