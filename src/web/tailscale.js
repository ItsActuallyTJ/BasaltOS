"use strict";

// The Tailscale part of the System page: join the person's own Tailscale
// network with an auth key, see the machine's address there, or leave.

function tailscaleSection() {
  const status = h("p"), err = h("p.error", { role: "alert" }), ips = h("div"), more = h("div"), secure = h("div");
  const name = h("input", { required: true, maxLength: 63, autocomplete: "off", spellcheck: false, value: "basalt" });
  const key = h("input", { type: "password", required: true, autocomplete: "off", placeholder: "tskey-auth-..." });
  const go = h("button.primary", { type: "submit" }, "Join Tailscale");
  const form = h("form.page", {
    onsubmit: async e => {
      e.preventDefault();
      go.disabled = true;
      try { await api("POST", "/tailscale/join", { key: key.value, name: name.value }); key.value = ""; }
      catch (x) { setText(err, x.message); }
      go.disabled = false;
    },
  }, h("label", {}, h("span", {}, "Name on your network"), name,
    h("p.hint", {}, "Other machines reach this one by this name. Letters, digits and dashes.")),
    h("label", {}, h("span", {}, "Auth key"), key,
      h("p.hint", {}, "Make one in the Tailscale admin console under Settings, Keys. BasaltOS uses it once to sign in and doesn't keep it.")),
    h("div.row", {}, go));
  const leave = h("button", {
    onclick: () => confirmBox("Leave Tailscale?", "This machine signs out of your Tailscale network. Anything that reaches it through Tailscale, such as a relay server, stops working.",
      "Leave Tailscale", false, () => api("POST", "/tailscale/leave")),
  }, "Leave Tailscale");
  let drawn = "";
  pollPath("/tailscale", 3, (st, e) => {
    if (e) { setText(err, e.message); return; }
    const sig = JSON.stringify(st);
    if (sig === drawn) return;
    drawn = sig;
    setText(err, st.error || "");
    const on = st.state === "connected" || st.state === "offline";
    setText(status, st.state === "working" ? st.working + "..."
      : st.state === "connected" ? "Connected" + (st.tailnet ? " to " + st.tailnet : "") + " as " + st.name + "."
      : st.state === "offline" ? "Set up, but not connected right now."
      : "Put this machine on your own Tailscale network, so a server you rent elsewhere can reach your game servers. Off until you set it up.");
    if (!form.contains(document.activeElement) && st.name) name.value = st.name;
    form.hidden = on || st.state === "working";
    more.replaceChildren(on || st.state === "needs-login" ? h("div.row", {}, leave) : "");
    ips.replaceChildren(...(st.ips || []).filter(a => !a.includes(":")).map(a => {
      const c = h("code", {}, a);
      return h("div.join", {}, h("span", {}, "Address on your Tailscale network"), c, h("button", { onclick: () => copyText(c) }, "Copy"),
        st.dnsName && h("span.hint", {}, "or " + st.dnsName));
    }));
    secure.replaceChildren(st.secure ? h("p", {}, "Secure address, trusted by browsers on your Tailscale devices: ",
      h("a", { href: "https://" + st.secure + "/", rel: "noopener" }, "https://" + st.secure)) : st.certProblem ? h("p.hint", {}, st.certProblem) : "");
  });
  return h("div", {}, status, err, ips, secure, form, more);
}
