// The channel player. One element, [data-player], handles live LL-HLS (hls.js,
// or Safari's native HLS), sub-second WebRTC playback (WHEP), the audio-only
// rendition, and replays. It asks the server for a signed playback token,
// starts by itself the moment the channel goes live (server-sent events), and
// fetches a fresh token whenever the old one is refused.
(function () {
  "use strict";

  var prefs = {
    get: function (k, d) { try { return localStorage.getItem("player." + k) || d; } catch (e) { return d; } },
    set: function (k, v) { try { localStorage.setItem("player." + k, v); } catch (e) {} },
  };

  function waitForIce(pc, ms) {
    return new Promise(function (resolve) {
      if (pc.iceGatheringState === "complete") return resolve();
      var t = setTimeout(resolve, ms);
      pc.addEventListener("icegatheringstatechange", function () {
        if (pc.iceGatheringState === "complete") { clearTimeout(t); resolve(); }
      });
    });
  }

  function Player(el) {
    this.el = el;
    this.slug = el.dataset.slug;
    this.mode = el.dataset.mode || "live";
    this.broadcast = el.dataset.broadcast;
    this.video = el.querySelector("video");
    this.stateEl = el.querySelector(".player-state");
    this.bar = document.querySelector('[data-player-bar="' + this.slug + '"]');
    this.status = JSON.parse(el.dataset.status || "{}");
    this.output = prefs.get("output", "video");
    this.transport = prefs.get("transport", "hls");
    this.urls = null;
    this.hls = null;
    this.pc = null;
    this.session = null;
    this.retries = 0;
    this.retryTimer = null;
    this.part = 0;
    this.parts = 1;
    this.es = null;
    this.pollTimer = null;
    this.polls = 0;
    // destroyed is set once the element is gone, so replies still in flight
    // (a status poll, a token) don't start playback on it.
    this.destroyed = false;
  }

  Player.prototype.init = function () {
    var self = this;
    this.video.addEventListener("playing", function () { self.playing(); });
    this.el.addEventListener("click", function (e) {
      if (e.target.closest("[data-play]")) {
        // Watching a replay in parts again starts from the first one.
        if (self.mode === "replay" && self.part > 0 && self.stateEl.dataset.state === "ended") return self.playPart(0);
        self.video.play().then(function () { self.playing(); }).catch(function () {});
      }
      if (e.target.closest("[data-retry]")) {
        if (self.mode === "replay") self.playPart(self.part); else self.start();
      }
    });
    if (this.bar) {
      this.bar.addEventListener("click", function (e) {
        var b = e.target.closest("[data-output],[data-transport]");
        if (!b || b.disabled) return;
        if (b.dataset.output) { self.output = b.dataset.output; prefs.set("output", self.output); }
        if (b.dataset.transport) { self.transport = b.dataset.transport; prefs.set("transport", self.transport); }
        self.renderBar();
        if (self.status.live) self.start();
      });
    }
    this.renderBar();
    if (this.mode === "replay") return this.playReplay();
    this.watch();
    if (this.status.live) this.start(); else this.show("offline");
  };

  Player.prototype.show = function (state) {
    this.el.classList.remove("is-playing");
    this.stateEl.dataset.state = state;
    this.stateEl.querySelectorAll("[data-when]").forEach(function (n) {
      n.hidden = n.dataset.when !== state;
    });
  };

  Player.prototype.playing = function () {
    this.retries = 0;
    this.el.classList.add("is-playing");
  };

  Player.prototype.token = function () {
    var self = this;
    if (this.urls && this.urls.expires * 1000 > Date.now() + 60000) return Promise.resolve(this.urls);
    return fetch("/api/channels/" + encodeURIComponent(this.slug) + "/play", {
      method: "POST", credentials: "same-origin", headers: { Accept: "application/json" },
    }).then(function (r) {
      if (r.status === 403) { self.show("locked"); throw new Error("locked"); }
      if (!r.ok) throw new Error("token request failed: " + r.status);
      return r.json();
    }).then(function (urls) {
      self.urls = urls;
      if (urls.status && self.mode === "live") { self.status = urls.status; self.renderBar(); }
      return urls;
    });
  };

  Player.prototype.wantsAudio = function () {
    return this.output === "audio" && !!this.urls && !!this.urls.audio_hls && !!this.status.audio;
  };

  Player.prototype.start = function () {
    var self = this;
    if (this.destroyed) return;
    clearTimeout(this.retryTimer);
    this.show("loading");
    this.token().then(function (urls) {
      if (self.destroyed) return;
      self.stop();
      var audio = self.wantsAudio();
      self.el.classList.toggle("is-audio", audio || self.status.video === false);
      if (self.transport === "rtc" && window.RTCPeerConnection) {
        return self.playRTC(audio ? urls.audio_whep : urls.whep, audio).catch(function () {
          // UDP blocked or WebRTC unavailable: fall back to HLS, which works anywhere.
          self.transport = "hls";
          self.renderBar();
          self.stop();
          self.playHLS(audio ? urls.audio_hls : urls.hls);
        });
      }
      self.playHLS(audio ? urls.audio_hls : urls.hls);
    }).catch(function (err) {
      if (err.message !== "locked") self.again();
    });
  };

  Player.prototype.stop = function () {
    if (this.hls) { this.hls.destroy(); this.hls = null; }
    if (this.pc) { this.pc.close(); this.pc = null; }
    if (this.session) {
      fetch(this.session, { method: "DELETE", credentials: "same-origin" }).catch(function () {});
      this.session = null;
    }
    this.video.srcObject = null;
    this.video.removeAttribute("src");
    this.video.load();
  };

  // again retries with backoff while the channel is live.
  Player.prototype.again = function (delay) {
    var self = this;
    if (this.destroyed) return;
    clearTimeout(this.retryTimer);
    if (this.mode === "live" && !this.status.live) { this.stop(); this.show("offline"); return; }
    this.retries++;
    if (this.retries > 8) { this.show("error"); return; }
    this.show("loading");
    this.retryTimer = setTimeout(function () { self.start(); },
      delay !== undefined ? delay : Math.min(1000 * Math.pow(2, this.retries - 1), 15000));
  };

  // autoplay starts playback, offering a play button if the browser refuses
  // to autoplay. Other rejections (a failed load, or a load() interrupting
  // play) are left to the error handlers and retries.
  Player.prototype.autoplay = function () {
    var self = this;
    var p = this.video.play();
    if (p && p.catch) p.catch(function (e) { if (e && e.name === "NotAllowedError") self.show("paused"); });
  };

  Player.prototype.playHLS = function (url) {
    var self = this, v = this.video;
    if (this.destroyed) return;
    if (window.Hls && window.Hls.isSupported()) {
      var hls = new window.Hls({ lowLatencyMode: true, backBufferLength: 30, manifestLoadingMaxRetry: 2 });
      this.hls = hls;
      hls.on(window.Hls.Events.MANIFEST_PARSED, function () { self.autoplay(); });
      hls.on(window.Hls.Events.ERROR, function (_, d) {
        if (!d.fatal) return;
        var code = d.response && d.response.code;
        if (code === 403) { self.urls = null; return self.again(300); }
        if (code === 503) return self.show("budget");
        if (d.type === window.Hls.ErrorTypes.MEDIA_ERROR) return hls.recoverMediaError();
        self.again();
      });
      hls.loadSource(url);
      hls.attachMedia(v);
    } else if (v.canPlayType("application/vnd.apple.mpegurl")) {
      // Safari's native HLS. The element has preload="none", so nothing
      // loads (and no loadedmetadata fires) until play() is called.
      v.addEventListener("error", function () { self.urls = null; self.again(); }, { once: true });
      v.src = url;
      self.autoplay();
    } else {
      this.show("error");
    }
  };

  // playRTC plays over WebRTC (WHEP). Audio-only asks for the audio track
  // alone, so no video is sent.
  Player.prototype.playRTC = function (url, audioOnly) {
    var self = this;
    if (this.destroyed) return Promise.reject(new Error("destroyed"));
    var pc = new RTCPeerConnection();
    this.pc = pc;
    var stream = new MediaStream();
    if (!audioOnly) pc.addTransceiver("video", { direction: "recvonly" });
    pc.addTransceiver("audio", { direction: "recvonly" });
    pc.ontrack = function (e) {
      stream.addTrack(e.track);
      if (self.video.srcObject !== stream) self.video.srcObject = stream;
    };
    pc.onconnectionstatechange = function () {
      if (pc !== self.pc) return;
      // Signalling worked but media can't flow, usually because UDP is
      // blocked. Retrying WebRTC would fail the same way, so switch to HLS.
      if (pc.connectionState === "failed") {
        self.transport = "hls";
        self.renderBar();
        self.again(0);
      }
    };
    this.video.addEventListener("loadedmetadata", function () { self.autoplay(); }, { once: true });
    return pc.createOffer().then(function (offer) {
      return pc.setLocalDescription(offer);
    }).then(function () {
      return waitForIce(pc, 1500);
    }).then(function () {
      return fetch(url, { method: "POST", credentials: "same-origin",
        headers: { "Content-Type": "application/sdp" }, body: pc.localDescription.sdp });
    }).then(function (r) {
      if (r.status === 403) { self.urls = null; throw new Error("forbidden"); }
      if (!r.ok) throw new Error("whep " + r.status);
      self.session = r.headers.get("Location");
      return r.text();
    }).then(function (answer) {
      return pc.setRemoteDescription({ type: "answer", sdp: answer });
    });
  };

  // playReplay plays a recorded broadcast. One whose encoder reconnected was
  // recorded in parts, which play one after another.
  Player.prototype.playReplay = function () {
    var self = this;
    this.parts = Math.max(1, parseInt(this.el.dataset.parts, 10) || 1);
    this.video.addEventListener("error", function () { self.show("error"); });
    this.video.addEventListener("ended", function () {
      if (self.part + 1 < self.parts) self.playPart(self.part + 1); else self.show("ended");
    });
    this.playPart(0);
  };

  Player.prototype.playPart = function (n) {
    var self = this;
    this.part = n;
    this.show("loading");
    this.token().then(function (urls) {
      if (self.destroyed) return;
      // play() starts the load; with preload="none" nothing else would.
      self.video.src = urls.replay + self.broadcast + (n > 0 ? "?part=" + n : "");
      self.autoplay();
    }).catch(function (err) {
      if (err.message !== "locked") self.show("error");
    });
  };

  // watch subscribes to live status so an offline page starts by itself.
  Player.prototype.watch = function () {
    var self = this;
    if (!window.EventSource) return this.poll();
    var es = new EventSource("/api/channels/" + encodeURIComponent(this.slug) + "/events");
    this.es = es;
    es.onmessage = function (e) {
      var s;
      try { s = JSON.parse(e.data); } catch (err) { return; }
      self.update(s);
    };
    es.onerror = function () {
      // A refused stream (too many connections from this address, say) is
      // closed for good rather than retried: poll instead.
      if (es.readyState === EventSource.CLOSED && self.es === es) {
        self.es = null;
        self.poll();
      }
    };
  };

  // poll checks live status every 15 seconds, for when the stream isn't
  // available, and tries the stream again every minute.
  Player.prototype.poll = function () {
    var self = this;
    clearTimeout(this.pollTimer);
    this.pollTimer = setTimeout(function () {
      if (self.destroyed) return;
      fetch("/api/channels/" + encodeURIComponent(self.slug) + "/status", { credentials: "same-origin" })
        .then(function (r) { return r.ok ? r.json() : null; })
        .then(function (s) { if (s) self.update(s); })
        .catch(function () {})
        .then(function () {
          if (self.destroyed) return;
          if (++self.polls % 4 === 0 && window.EventSource) self.watch();
          else self.poll();
        });
    }, 15000);
  };

  // update applies a new live status: start when the channel goes live (or a
  // new broadcast begins), stop a little after it ends.
  Player.prototype.update = function (s) {
    var self = this, was = this.status;
    if (this.destroyed) return;
    this.status = s;
    this.renderBar();
    if (s.live && (!was.live || s.broadcast !== was.broadcast)) {
      this.urls = null;
      this.retries = 0;
      this.start();
    } else if (s.live && was.live && s.audio !== was.audio && this.output === "audio") {
      this.start();
    } else if (!s.live && was.live) {
      // A broadcaster's encoder may be reconnecting; give it a moment.
      setTimeout(function () {
        if (!self.status.live) { self.stop(); self.show("offline"); }
      }, 6000);
    }
  };

  Player.prototype.renderBar = function () {
    if (!this.bar) return;
    var s = this.status, self = this;
    var lamp = this.bar.querySelector("[data-lamp]");
    var label = this.bar.querySelector("[data-live-label]");
    var viewers = this.bar.querySelector("[data-viewers]");
    if (lamp) lamp.className = "lamp " + (s.live ? "lamp-onair" : "");
    if (label) label.textContent = this.mode === "replay" ? "Replay" : (s.live ? "On air" : "Offline");
    if (viewers) {
      viewers.hidden = !s.live;
      viewers.textContent = (s.viewers || 0) + " watching";
    }
    this.bar.querySelectorAll("[data-output]").forEach(function (b) {
      b.setAttribute("aria-pressed", String(b.dataset.output === self.output));
      if (b.dataset.output === "audio") b.disabled = !!s.live && !s.audio;
    });
    this.bar.querySelectorAll("[data-transport]").forEach(function (b) {
      b.setAttribute("aria-pressed", String(b.dataset.transport === self.transport));
    });
  };

  // destroy releases the connection and media when the element goes away
  // (the studio's status panel swaps it out when a broadcast ends).
  Player.prototype.destroy = function () {
    this.destroyed = true;
    clearTimeout(this.retryTimer);
    clearTimeout(this.pollTimer);
    this.pollTimer = null;
    if (this.es) { this.es.close(); this.es = null; }
    this.stop();
  };

  function mount(root) {
    var els = root.matches && root.matches("[data-player]") ? [root] : root.querySelectorAll("[data-player]");
    Array.prototype.forEach.call(els, function (el) {
      if (el._player) return;
      el._player = new Player(el);
      el._player.init();
    });
  }

  mount(document);
  // Content swapped in by htmx.
  document.addEventListener("htmx:load", function (e) { mount(e.target); });
  document.addEventListener("htmx:beforeCleanupElement", function (e) {
    if (e.target._player) { e.target._player.destroy(); e.target._player = null; }
  });
})();
