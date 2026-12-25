"use strict";

// Scheduled messages and commands, on a server's Settings tab. The whole
// list is saved at once, and the machine sends back what it kept, with
// line breaks and other invisible characters taken out.

const scheduleDays = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
const scheduleMax = 20;

// scheduleWhen says how often an item runs: "Every day at 20:00".
function scheduleWhen(it) {
  if (it.every === "interval") {
    if (it.minutes % 60) return "Every " + it.minutes + " minutes";
    return it.minutes === 60 ? "Every hour" : "Every " + it.minutes / 60 + " hours";
  }
  if (it.every === "daily" || (it.days || []).length === 7) return "Every day at " + it.at;
  const names = it.days.map(d => scheduleDays[d]);
  return "Every " + (names.length > 1 ? names.slice(0, -1).join(", ") + " and " + names.at(-1) : names[0]) + " at " + it.at;
}

// scheduleLine is what goes into the console, as the console shows it.
function scheduleLine(it) { return it.kind === "message" ? "say " + it.text : it.text; }

function scheduleSection(server) {
  const path = serverPath(server.id);
  let items = server.schedule || [], drawn = "";
  const list = h("div"), add = h("button", { type: "button", onclick: () => edit(null) }, "Add a message or command");
  const full = h("p.hint", { hidden: true }, "A server can have up to " + scheduleMax + " scheduled items. Delete one to add another.");

  const save = async (next, said) => {
    const r = await api("PUT", path + "/schedule", { items: next });
    items = r.items;
    draw();
    toast(said);
  };

  function draw() {
    drawn = JSON.stringify(items);
    full.hidden = items.length < scheduleMax;
    add.disabled = !full.hidden;
    list.replaceChildren(!items.length ? h("p.hint", {}, "Nothing scheduled.") : h("ul.rows", {}, items.map((it, i) => {
      const flip = async () => {
        try { await save(items.map((x, j) => j === i ? { ...x, on: !x.on } : x), it.on ? "Turned off" : "Turned on: " + scheduleWhen(it).toLowerCase()); }
        catch (x) { toast(x.message); }
      };
      return h("li", {},
        h("div.grow", {}, h("b", {}, scheduleWhen(it) + ": "), h("span.said", {}, scheduleLine(it)), !it.on && h("span.off", {}, "Off"),
          it.playersOnly && h("div.hint", {}, "Only when players are online")),
        h("button.small", { type: "button", onclick: flip }, it.on ? "Turn off" : "Turn on"),
        h("button.small", { type: "button", onclick: () => edit(i) }, "Edit"),
        h("button.small.danger", {
          type: "button",
          onclick: () => confirmBox("Delete this scheduled " + (it.kind === "message" ? "message" : "command") + "?", scheduleWhen(it) + ": " + scheduleLine(it), "Delete", false,
            async () => { await save(items.filter((_, j) => j !== i), "Deleted"); }),
        }, "Delete"));
    })));
  }

  // edit opens the form for item i, or for a new one.
  function edit(i) {
    const it = i === null ? { kind: "message", text: "", every: "interval", minutes: 60, at: "20:00", days: [], playersOnly: false, on: true } : items[i];
    const kind = h("select", {}, h("option", { value: "message", selected: it.kind === "message" }, "A message to everyone"),
      h("option", { value: "command", selected: it.kind === "command" }, "A command"));
    const text = h("input", { value: it.text, required: true, autocomplete: "off", spellcheck: false });
    const textName = h("span"), textHint = h("p.hint");
    const every = h("select", {}, [["interval", "Every few minutes or hours"], ["daily", "Every day"], ["weekly", "On days I choose"]]
      .map(([v, t]) => h("option", { value: v, selected: it.every === v }, t)));
    const hours = it.every === "interval" && it.minutes % 60 === 0;
    const count = h("input.short", { type: "number", min: 1, max: 10080, required: true, value: it.every === "interval" ? (hours ? it.minutes / 60 : it.minutes) : 1, "aria-label": "How many" });
    const unit = h("select", { "aria-label": "Minutes or hours" }, h("option", { value: "60", selected: hours || it.every !== "interval" }, "hours"),
      h("option", { value: "1", selected: it.every === "interval" && !hours }, "minutes"));
    const at = h("input.short", { type: "time", step: 60, required: true, value: it.at || "20:00" });
    // Monday first, as most calendars show it.
    const dayBoxes = [1, 2, 3, 4, 5, 6, 0].map(d => [d, h("input", { type: "checkbox", checked: (it.days || []).includes(d) })]);
    const players = h("input", { type: "checkbox", checked: !!it.playersOnly });

    const intervalRow = h("div.every", {}, h("span", {}, "Every"), count, unit);
    const atRow = h("label", {}, h("span", {}, "At"), at, h("p.hint", {}, "In your time zone, like daily restarts."));
    const daysRow = h("fieldset.days", {}, h("legend", {}, "On"), ...dayBoxes.map(([d, box]) => h("label.check", {}, box, h("span", {}, scheduleDays[d].slice(0, 3)))));
    const show = () => {
      const msg = kind.value === "message";
      setText(textName, msg ? "Message" : "Command");
      text.maxLength = msg ? 256 : 500;
      text.placeholder = msg ? "Join our Discord: discord.gg/..." : "weather clear";
      setText(textHint, msg ? "Players see it in chat, from [Server]." : "It runs as if typed on the Console tab. Leave out the slash.");
      intervalRow.hidden = every.value !== "interval";
      atRow.hidden = every.value === "interval";
      daysRow.hidden = every.value !== "weekly";
    };
    kind.addEventListener("change", show);
    every.addEventListener("change", show);
    show();

    const box = confirmBox(i === null ? "Schedule a message or command" : "Change this scheduled item", "", "Save", false, async () => {
      const minutes = +count.value * +unit.value;
      if (every.value === "interval" && !(minutes >= 5 && minutes <= 10080)) throw new Error("Choose every 5 minutes or longer, up to once a week.");
      const days = dayBoxes.filter(([, b]) => b.checked).map(([d]) => d);
      if (every.value === "weekly" && !days.length) throw new Error("Choose at least one day.");
      const item = { id: it.id || "", kind: kind.value, text: text.value, every: every.value, minutes, at: at.value, days, playersOnly: players.checked, on: it.on };
      const next = i === null ? [...items, item] : items.map((x, j) => j === i ? item : x);
      await save(next, (i === null ? "Scheduled: " : "Saved: ") + scheduleWhen(item).toLowerCase());
    });
    box.classList.add("schedbox");
    box.querySelector("form > p").replaceWith(h("div.schedform", {},
      h("label", {}, h("span", {}, "What to send"), kind),
      h("label", {}, textName, text, textHint),
      h("label", {}, h("span", {}, "How often"), every),
      intervalRow, atRow, daysRow,
      h("label.check", {}, players, h("span", {}, "Only when players are online", h("span.hint", {}, "Otherwise it's skipped that time.")))));
    text.focus();
  }

  draw();
  const section = h("section", {}, h("h2", {}, "Scheduled messages and commands"),
    h("p.hint", {}, "Send a message or run a command on a timetable, such as a reminder every hour or a weather change every evening. They run only while the server runs; ones missed while it's stopped are skipped."),
    list, full, h("div.row", {}, add));
  // The settings page calls this with each new look at the server.
  section.update = s => {
    const now = JSON.stringify(s.schedule || []);
    if (now !== drawn && !document.querySelector("dialog.schedbox")) { items = s.schedule || []; draw(); }
  };
  return section;
}
