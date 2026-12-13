// Live chat for [data-chat]. Messages are built with textContent, never
// innerHTML, so nothing a chatter types is ever interpreted as markup.
(function () {
  "use strict";

  function el(tag, cls, text) {
    var n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined) n.textContent = text;
    return n;
  }

  function Chat(root) {
    this.root = root;
    this.slug = root.dataset.slug;
    this.log = root.querySelector(".chat-log");
    this.form = root.querySelector(".chat-form");
    this.input = this.form.querySelector("input");
    this.note = root.querySelector(".chat-note");
    this.canModerate = false;
    this.me = 0;
    this.backoff = 1000;
  }

  Chat.prototype.connect = function () {
    var self = this;
    var proto = location.protocol === "https:" ? "wss:" : "ws:";
    var ws = new WebSocket(proto + "//" + location.host + "/ws/chat/" + encodeURIComponent(this.slug));
    this.ws = ws;
    ws.onopen = function () { self.backoff = 1000; };
    ws.onmessage = function (e) {
      var m;
      try { m = JSON.parse(e.data); } catch (err) { return; }
      self.handle(m);
    };
    ws.onclose = function (e) {
      if (e.code === 4403) {
        // Turned away (access lost, chat switched off): say why, don't retry.
        self.setNote(e.reason || "Chat closed.");
        self.form.hidden = true;
        return;
      }
      self.setNote("Reconnecting…");
      self.form.hidden = true;
      setTimeout(function () { self.connect(); }, self.backoff);
      self.backoff = Math.min(self.backoff * 2, 30000);
    };
  };

  Chat.prototype.handle = function (m) {
    switch (m.type) {
      case "hello":
        this.log.textContent = "";
        this.canModerate = !!m.can_moderate;
        this.me = m.me || 0;
        (m.messages || []).forEach(this.append, this);
        // The empty-state line goes as soon as the first message arrives.
        this.empty = null;
        if (!m.messages || !m.messages.length) this.empty = this.system("No messages yet. Say hello!");
        if (m.can_chat) { this.form.hidden = false; this.setNote(""); }
        else { this.form.hidden = true; this.setNote(m.reason || "Chat is read-only for you."); }
        this.scroll(true);
        break;
      case "msg": this.append(m); this.scroll(); break;
      case "system": this.system(m.body); this.scroll(); break;
      case "delete":
        var n = this.log.querySelector('[data-id="' + m.id + '"]');
        if (n) n.remove();
        break;
      case "error": this.flashError(m.reason); break;
    }
  };

  Chat.prototype.append = function (m) {
    if (this.empty) { this.empty.remove(); this.empty = null; }
    var row = el("div", "chat-msg");
    row.dataset.id = m.id;
    var staff = m.user && m.user.role !== "member";
    if (this.canModerate) {
      var mod = el("span", "mod");
      var del = el("button", "", "Delete");
      del.type = "button";
      del.dataset.action = "delete";
      mod.appendChild(del);
      if (!staff && m.user && m.user.id !== this.me) {
        var to = el("button", "", "Timeout");
        to.type = "button";
        to.dataset.action = "ban";
        to.dataset.user = m.user.id;
        mod.appendChild(to);
      }
      row.appendChild(mod);
    }
    row.appendChild(el("span", "who" + (staff ? " staff" : ""), m.user ? m.user.name : "?"));
    row.appendChild(el("span", "body", m.body));
    this.log.appendChild(row);
    while (this.log.children.length > 300) this.log.firstChild.remove();
  };

  Chat.prototype.system = function (text) {
    var n = el("div", "chat-sys", text);
    this.log.appendChild(n);
    return n;
  };

  Chat.prototype.setNote = function (text) {
    if (!this.note) return;
    this.note.hidden = !text;
    this.note.textContent = "";
    if (text === "Sign in to chat.") {
      var a = el("a", "", "Log in");
      a.href = "/login?next=" + encodeURIComponent(location.pathname);
      this.note.appendChild(a);
      this.note.appendChild(document.createTextNode(" or "));
      var b = el("a", "", "create an account");
      b.href = "/signup?next=" + encodeURIComponent(location.pathname);
      this.note.appendChild(b);
      this.note.appendChild(document.createTextNode(" to chat."));
    } else {
      this.note.textContent = text;
    }
  };

  Chat.prototype.flashError = function (text) {
    var self = this;
    this.input.setCustomValidity(text || "Not sent");
    this.input.reportValidity();
    setTimeout(function () { self.input.setCustomValidity(""); }, 2500);
  };

  Chat.prototype.scroll = function (force) {
    var nearBottom = this.log.scrollHeight - this.log.scrollTop - this.log.clientHeight < 120;
    if (force || nearBottom) this.log.scrollTop = this.log.scrollHeight;
  };

  Chat.prototype.send = function (obj) {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) this.ws.send(JSON.stringify(obj));
  };

  Chat.prototype.init = function () {
    var self = this;
    this.form.addEventListener("submit", function (e) {
      e.preventDefault();
      var body = self.input.value.trim();
      if (!body) return;
      self.send({ type: "send", body: body });
      self.input.value = "";
    });
    this.log.addEventListener("click", function (e) {
      var b = e.target.closest("button[data-action]");
      if (!b) return;
      var row = b.closest(".chat-msg");
      if (b.dataset.action === "delete") self.send({ type: "delete", id: Number(row.dataset.id) });
      if (b.dataset.action === "ban" && confirm("Time this person out of chat for 10 minutes?")) {
        self.send({ type: "ban", user_id: Number(b.dataset.user), minutes: 10 });
      }
    });
    this.connect();
  };

  document.querySelectorAll("[data-chat]").forEach(function (root) { new Chat(root).init(); });
})();
