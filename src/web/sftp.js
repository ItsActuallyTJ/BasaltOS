"use strict";

// SFTP on the System page (owners), and each person's keys on their Account page.

function sftpSection(onState = () => {}) {
  const box = h("div");
  const draw = async () => {
    let v;
    try { v = await api("GET", "/sftp"); } catch (e) { box.replaceChildren(h("p.error", {}, e.message)); return; }
    onState(v);
    const save = async body => {
      try { await api("PUT", "/sftp", body); } catch (e) { toast(e.message); }
      draw();
    };
    const on = h("input", { type: "checkbox", checked: v.on, onchange: () => save({ on: on.checked }) });
    const pw = h("input", {
      type: "checkbox", checked: v.passwords, disabled: !v.on,
      onchange: async () => {
        const want = pw.checked;
        pw.checked = !want;
        if (want && !await ask("Allow BasaltOS passwords for SFTP?",
          "Anyone who can reach this machine could try to guess them. Keys can't be guessed, so they're safer. Wrong guesses still count toward the same lockout as the sign-in page.", "Allow passwords")) return;
        save({ passwords: want });
      },
    });
    const address = "sftp://" + location.hostname + ":" + v.port;
    // replaceChildren would show a false as text, so leave those out.
    box.replaceChildren(...[
      h("p.hint", {}, "Open your servers' files in FileZilla, WinSCP or Cyberduck. Owners reach every server, admins only theirs."),
      h("label.check", {}, on, h("span", {}, "Turn on SFTP", h("span.hint", {}, "At home and over Tailscale only, never through your router or BasaltOS Relay."))),
      v.on && h("dl.sftpinfo", {},
        h("dt", {}, "Address"), h("dd", {}, h("code", {}, address)),
        h("dt", {}, "Port"), h("dd", {}, String(v.port)),
        h("dt", {}, "Fingerprint"), h("dd", {}, h("code.wrap", {}, v.fingerprint),
          h("span.hint", {}, " Your file client shows this the first time it connects. If it shows anything else, don't connect."))),
      h("label.check", {}, pw, h("span", {}, "Let people sign in with their BasaltOS password",
        h("span.hint", {}, "Off is safer. With it off, people sign in with a key they add on their Account page."))),
      h("p", {}, h("a", { href: "#/account" }, "Add your key on your Account page"))].filter(Boolean));
  };
  draw();
  return box;
}

function keysSection() {
  const box = panel("Keys for SFTP");
  const list = h("div"), err = h("p.error", { role: "alert" });
  const paste = h("textarea.key", { rows: 3, spellcheck: false, placeholder: "ssh-ed25519 AAAA… you@computer", ariaLabel: "Public key" });
  const howTo = h("div.sftphow");
  const draw = v => {
    if (!v.allowed && !v.keys.length) {
      box.body.replaceChildren(h("p", {}, "SFTP is for owners and admins, so you don't need a key."));
      return;
    }
    if (v.port) howTo.replaceChildren(...sftpHowTo(v, v.keys.length > 0));
    list.replaceChildren(...(v.keys.length ? v.keys.map(k => h("div.keyrow", {},
      h("div", {}, h("b", {}, k.name), h("code.wrap", {}, k.fingerprint), h("span.hint", {}, "Added " + new Date(k.added).toLocaleDateString())),
      h("button.small", {
        onclick: () => confirmBox("Remove this key?", "A file client using " + k.name + " can't sign in any more, and any session it has open ends.", "Remove", false,
          async () => draw(await api("DELETE", "/account/keys?fingerprint=" + encodeURIComponent(k.fingerprint)))),
      }, "Remove"))) : [h("p.hint", {}, "No keys yet.")]));
  };
  const add = async text => {
    setText(err, "");
    try { draw(await api("POST", "/account/keys", { key: text })); paste.value = ""; toast("Key added"); return true; }
    catch (e) { setText(err, e.message); return false; }
  };
  const make = h("button", {
    onclick: async () => {
      try {
        const { pub, priv } = await makeEd25519Key(person.name + "@basaltos");
        if (!await add(pub)) return;
        const a = h("a", { href: URL.createObjectURL(new Blob([priv], { type: "application/octet-stream" })), download: "basaltos-key" });
        document.body.append(a);
        a.click();
        a.remove();
        toast("Key made. Keep the downloaded file safe: it's your sign-in.");
      } catch (e) { setText(err, "This browser can't make keys. Make one with your file client or ssh-keygen and paste the public half here."); }
    },
  }, "Make a key for me");
  box.body.append(
    h("p", {}, "A key lets your file client sign in without a password. Paste the public half (the .pub file), or let this page make a key: the private half downloads to this computer and never leaves it."),
    howTo, list, h("label", {}, h("span", {}, "Add a public key"), paste),
    err, h("div.row", {}, h("button.primary", { onclick: () => add(paste.value) }, "Add key"), make),
    h("p.hint", {}, "In FileZilla, add the downloaded file under Settings, SFTP. In WinSCP, choose it under Advanced, SSH, Authentication."));
  api("GET", "/account/keys").then(draw).catch(e => setText(err, e.message));
  return box;
}

// sftpHowTo is the command that signs this person in from a terminal, with
// their name quoted when it has a space, and the address this page was
// opened at, which is one that reaches the machine from here.
function sftpHowTo(v, hasKey) {
  if (!v.on) return [h("p.notice", {}, person.role === "owner"
    ? "SFTP is off, so file clients can't connect yet. Turn it on under System, Connections."
    : "SFTP is off, so file clients can't connect yet. Ask an owner to turn it on.")];
  if (!hasKey) return [h("p.hint", {}, "Make or add a key below, and the command to sign in from a terminal shows here.")];
  const host = location.hostname.includes(":") ? "[" + location.hostname + "]" : location.hostname;
  const who = /\s/.test(person.name) ? '"' + person.name + "@" + host + '"' : person.name + "@" + host;
  const cmd = h("code.cmd", {}, "sftp -P " + v.port + " -i basaltos-key " + who);
  return [
    h("p", {}, "From a terminal on Windows, macOS or Linux:"),
    h("div.cmdrow", {}, cmd, h("button.small", { type: "button", onclick: () => copyText(cmd, "Command copied") }, "Copy")),
    h("p.hint", {}, "Run it in the folder with your key file, or put the key's full path after -i. A .ppk file is PuTTY's, which this command can't read. "
      + "The first time, check that the fingerprint it shows is " + v.fingerprint + "."),
  ];
}

// makeEd25519Key makes a key pair in the browser. The private half is
// written in OpenSSH's format, which FileZilla, WinSCP and ssh all read.
async function makeEd25519Key(comment) {
  const k = await crypto.subtle.generateKey({ name: "Ed25519" }, true, ["sign", "verify"]);
  const pub = new Uint8Array(await crypto.subtle.exportKey("raw", k.publicKey));
  const pkcs8 = new Uint8Array(await crypto.subtle.exportKey("pkcs8", k.privateKey));
  const seed = pkcs8.slice(pkcs8.length - 32);
  const enc = new TextEncoder();
  const u32 = n => new Uint8Array([n >>> 24, (n >>> 16) & 255, (n >>> 8) & 255, n & 255]);
  const str = b => { b = typeof b === "string" ? enc.encode(b) : b; return cat(u32(b.length), b); };
  const cat = (...parts) => { const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0)); let i = 0; for (const p of parts) { out.set(p, i); i += p.length; } return out; };
  const b64 = b => btoa(String.fromCharCode(...b));
  const blob = cat(str("ssh-ed25519"), str(pub));
  const check = crypto.getRandomValues(new Uint8Array(4));
  let secret = cat(check, check, str("ssh-ed25519"), str(pub), str(cat(seed, pub)), str(comment));
  const pad = [];
  for (let i = 1; (secret.length + pad.length) % 8; i++) pad.push(i);
  secret = cat(secret, new Uint8Array(pad));
  const body = cat(enc.encode("openssh-key-v1\0"), str("none"), str("none"), str(""), u32(1), str(blob), str(secret));
  const lines = b64(body).match(/.{1,70}/g).join("\n");
  return {
    pub: "ssh-ed25519 " + b64(blob) + " " + comment,
    priv: "-----BEGIN OPENSSH PRIVATE KEY-----\n" + lines + "\n-----END OPENSSH PRIVATE KEY-----\n",
  };
}
