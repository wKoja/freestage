// The channel player. One element, [data-player], handles live HLS (hls.js,
// or Safari's native HLS), sub-second WebRTC playback (WHEP), the audio-only
// rendition, and replays, behind its own controls. It asks the server for a
// signed playback token, starts by itself the moment the channel goes live
// (server-sent events), and fetches a fresh token whenever the old one is
// refused.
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

  // clock formats seconds as 4:05 or 1:02:05.
  function clock(s) {
    s = Math.max(0, Math.floor(s || 0));
    var h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60, sec = s % 60;
    return (h ? h + ":" + (m < 10 ? "0" : "") : "") + m + ":" + (sec < 10 ? "0" : "") + sec;
  }

  function fullscreenElement() { return document.fullscreenElement || document.webkitFullscreenElement || null; }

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
    // A replay's timeline: each part's length in seconds, from the page,
    // because the recording streams without one. offset is where in the
    // current part the loaded file starts (seeking past what's downloaded
    // loads the part again from there).
    this.durations = (el.dataset.durations || "").split(",").filter(Boolean).map(Number);
    this.offset = 0;
    this.controls = el.querySelector("[data-controls]");
    this.hideTimer = null;
    this.scrubbing = false;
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
        if (self.mode === "replay" && (self.part > 0 || self.offset) && self.stateEl.dataset.state === "ended") return self.playPart(0, 0);
        self.video.play().then(function () { self.playing(); }).catch(function () {});
      }
      if (e.target.closest("[data-retry]")) {
        if (self.mode === "replay") self.playPart(self.part, self.offset); else self.start();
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
    this.initControls();
    if (this.mode === "replay") return this.playReplay();
    this.watch();
    if (this.status.live) this.start(); else this.show("offline");
  };

  Player.prototype.show = function (state) {
    this.el.classList.remove("is-playing", "is-buffering");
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
      // Whole segments only: low-latency HLS played with gaps and stalls
      // (deploy/mediamtx.yml). "Real-time" is the low-latency option.
      var hls = new window.Hls({ lowLatencyMode: false, backBufferLength: 30, manifestLoadingMaxRetry: 2 });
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
      if (self.part + 1 < self.parts) self.playPart(self.part + 1, 0, true); else self.show("ended");
    });
    this.playPart(0, 0);
  };

  // playPart loads part n from t seconds in. quiet (a seek, or the next
  // part) keeps the picture and controls up with a spinner, and stays paused
  // if it was.
  Player.prototype.playPart = function (n, t, quiet) {
    // A part that just ended counts as paused too, but the next one should play.
    var self = this, paused = this.video.paused && !this.video.ended && this.el.classList.contains("is-playing");
    this.part = n;
    this.offset = t > 0.05 ? t : 0;
    if (quiet && this.el.classList.contains("is-playing")) this.el.classList.add("is-buffering");
    else this.show("loading");
    this.token().then(function (urls) {
      if (self.destroyed) return;
      var q = [];
      if (n > 0) q.push("part=" + n);
      if (self.offset) q.push("t=" + self.offset.toFixed(3));
      self.video.src = urls.replay + self.broadcast + (q.length ? "?" + q.join("&") : "");
      if (quiet && paused) {
        // play() starts the load; with preload="none" nothing else would.
        self.video.preload = "auto";
        self.video.load();
      } else {
        self.autoplay();
      }
      self.renderTime();
    }).catch(function (err) {
      if (err.message !== "locked") self.show("error");
    });
  };

  // partStart is where part n begins on the replay's timeline.
  Player.prototype.partStart = function (n) {
    var s = 0;
    for (var i = 0; i < n; i++) s += this.durations[i] || 0;
    return s;
  };

  // total is the replay's length: the parts' durations, or, if the page
  // didn't know them, as much as the browser has worked out.
  Player.prototype.total = function () {
    var t = 0;
    for (var i = 0; i < this.parts; i++) {
      if (!this.durations[i]) {
        var d = this.video.duration;
        return isFinite(d) ? this.partStart(this.part) + this.offset + d : 0;
      }
      t += this.durations[i];
    }
    return t;
  };

  Player.prototype.position = function () {
    return this.partStart(this.part) + this.offset + (this.video.currentTime || 0);
  };

  // seekTo moves to T seconds into the replay: in place if that's already
  // downloaded, otherwise by loading its part again from there.
  Player.prototype.seekTo = function (T) {
    var total = this.total();
    if (!total) return;
    T = Math.max(0, Math.min(T, total - 0.25));
    var n = 0;
    while (n < this.parts - 1 && T >= this.partStart(n + 1)) n++;
    var t = T - this.partStart(n);
    if (n === this.part && t >= this.offset) {
      var local = t - this.offset, b = this.video.buffered;
      for (var i = 0; i < b.length; i++) {
        if (local >= b.start(i) && local <= b.end(i)) { this.video.currentTime = local; return; }
      }
    }
    this.playPart(n, t, true);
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

  // initControls wires the control strip to the video.
  Player.prototype.initControls = function () {
    var self = this, v = this.video, el = this.el, c = this.controls;
    if (!c) return;
    var seek = c.querySelector("[data-seek]");
    var volume = c.querySelector("[data-volume]");
    var pip = c.querySelector("[data-pip]");
    var fs = c.querySelector("[data-fullscreen]");
    var lastPointer = "mouse";

    v.volume = Math.min(1, Math.max(0, parseFloat(prefs.get("volume", "1")) || 0));
    v.muted = prefs.get("muted", "0") === "1";
    el.classList.add("is-paused");

    v.addEventListener("play", function () { self.renderPaused(); });
    v.addEventListener("pause", function () { self.renderPaused(); self.wake(); });
    v.addEventListener("waiting", function () { el.classList.add("is-buffering"); });
    v.addEventListener("seeking", function () { el.classList.add("is-buffering"); });
    ["playing", "canplay", "seeked", "pause"].forEach(function (n) {
      v.addEventListener(n, function () { if (n !== "seeked" || v.readyState > 2) el.classList.remove("is-buffering"); });
    });
    ["timeupdate", "durationchange", "progress", "seeked"].forEach(function (n) {
      v.addEventListener(n, function () { self.renderTime(); });
    });
    v.addEventListener("volumechange", function () { self.renderVolume(); });

    c.addEventListener("click", function (e) {
      var b = e.target.closest("button");
      if (!b) return;
      if (b.hasAttribute("data-toggle")) self.togglePlay();
      else if (b.hasAttribute("data-mute")) self.toggleMute();
      else if (b.hasAttribute("data-fullscreen")) self.toggleFullscreen();
      else if (b.hasAttribute("data-golive")) self.goLive();
      else if (b === pip) {
        if (document.pictureInPictureElement) document.exitPictureInPicture().catch(function () {});
        else v.requestPictureInPicture().catch(function () {});
      }
      self.wake();
    });

    if (volume) {
      volume.addEventListener("input", function () {
        v.volume = parseFloat(volume.value);
        v.muted = v.volume === 0;
      });
    }
    if (seek) {
      var tip = c.querySelector("[data-tip]");
      seek.addEventListener("input", function () {
        self.scrubbing = true;
        self.renderTime(parseFloat(seek.value));
      });
      seek.addEventListener("change", function () {
        self.scrubbing = false;
        self.seekTo(parseFloat(seek.value));
      });
      seek.parentNode.addEventListener("pointermove", function (e) {
        var r = seek.getBoundingClientRect(), f = Math.min(1, Math.max(0, (e.clientX - r.left) / r.width));
        tip.textContent = clock(f * self.total());
        seek.parentNode.style.setProperty("--x", (f * r.width) + "px");
      });
    }

    if (pip) pip.hidden = !(document.pictureInPictureEnabled && v.requestPictureInPicture);
    if (fs && !(el.requestFullscreen || el.webkitRequestFullscreen || v.webkitEnterFullscreen)) fs.hidden = true;
    this.onFullscreen = function () {
      var on = fullscreenElement() === el;
      el.classList.toggle("is-fullscreen", on);
      if (fs) fs.setAttribute("aria-label", on ? "Exit full screen" : "Full screen");
    };
    document.addEventListener("fullscreenchange", this.onFullscreen);
    document.addEventListener("webkitfullscreenchange", this.onFullscreen);

    // The pointer shows the controls; a click on the picture plays or
    // pauses, a double click goes full screen. On touch screens a tap
    // shows or hides the controls instead.
    el.addEventListener("pointermove", function (e) { if (e.pointerType === "mouse") self.wake(); });
    el.addEventListener("pointerleave", function (e) {
      if (e.pointerType === "mouse" && !self.scrubbing && !v.paused) self.sleep();
    });
    v.addEventListener("pointerdown", function (e) { lastPointer = e.pointerType; });
    v.addEventListener("click", function () {
      if (!el.classList.contains("is-playing")) return;
      if (lastPointer !== "mouse") {
        if (el.classList.contains("is-active")) self.sleep(); else self.wake();
        return;
      }
      self.togglePlay();
      self.wake();
    });
    v.addEventListener("dblclick", function () { if (lastPointer === "mouse") self.toggleFullscreen(); });
    c.addEventListener("focusin", function () { self.wake(); });

    el.addEventListener("keydown", function (e) {
      if (e.altKey || e.ctrlKey || e.metaKey || !el.classList.contains("is-playing")) return;
      var target = e.target, k = e.key;
      var onButton = target.closest && target.closest("button");
      var onRange = target.matches && target.matches("input[type=range]");
      if ((k === " " || k === "Enter") && onButton) return; // the button does it
      if (onRange && /^Arrow|^Home$|^End$|^Page/.test(k)) return; // the slider does
      switch (k) {
        case " ": case "k": case "K": self.togglePlay(); break;
        case "m": case "M": self.toggleMute(); break;
        case "f": case "F": self.toggleFullscreen(); break;
        case "ArrowLeft": if (self.mode !== "replay") return; self.seekTo(self.position() - 5); break;
        case "ArrowRight": if (self.mode !== "replay") return; self.seekTo(self.position() + 5); break;
        case "ArrowUp": v.volume = Math.min(1, v.volume + 0.1); v.muted = false; break;
        case "ArrowDown": v.volume = Math.max(0, v.volume - 0.1); break;
        default: return;
      }
      e.preventDefault();
      self.wake();
    });

    this.renderPaused();
    this.renderVolume();
    this.renderTime();
  };

  // wake shows the controls, and hides them again after a few still seconds
  // unless the video is paused or the pointer is on them.
  Player.prototype.wake = function () {
    var self = this;
    this.el.classList.add("is-active");
    clearTimeout(this.hideTimer);
    this.hideTimer = setTimeout(function () {
      if (self.scrubbing || (self.controls && self.controls.matches(":hover"))) return self.wake();
      self.sleep();
    }, 2500);
  };

  Player.prototype.sleep = function () {
    clearTimeout(this.hideTimer);
    this.el.classList.remove("is-active");
  };

  Player.prototype.togglePlay = function () {
    if (this.video.paused) this.video.play().catch(function () {});
    else this.video.pause();
  };

  Player.prototype.toggleMute = function () {
    var v = this.video;
    if (v.muted || v.volume === 0) {
      v.muted = false;
      if (v.volume === 0) v.volume = 0.5;
    } else {
      v.muted = true;
    }
  };

  Player.prototype.toggleFullscreen = function () {
    var el = this.el, v = this.video;
    if (fullscreenElement()) {
      (document.exitFullscreen || document.webkitExitFullscreen).call(document);
    } else if (el.requestFullscreen) {
      el.requestFullscreen().catch(function () {});
    } else if (el.webkitRequestFullscreen) {
      el.webkitRequestFullscreen();
    } else if (v.webkitEnterFullscreen) {
      v.webkitEnterFullscreen(); // iPhone: only the video itself can go full screen
    }
  };

  // goLive jumps back to the live edge after a pause or a stall.
  Player.prototype.goLive = function () {
    var v = this.video, s = v.seekable;
    if (this.hls && this.hls.liveSyncPosition) v.currentTime = this.hls.liveSyncPosition;
    else if (!v.srcObject && s.length) v.currentTime = Math.max(0, s.end(s.length - 1) - 3);
    v.play().catch(function () {});
  };

  Player.prototype.renderPaused = function () {
    var paused = this.video.paused, b = this.controls && this.controls.querySelector("[data-toggle]");
    this.el.classList.toggle("is-paused", paused);
    if (b) b.setAttribute("aria-label", paused ? "Play" : "Pause");
    this.renderTime();
  };

  Player.prototype.renderVolume = function () {
    var v = this.video, c = this.controls;
    if (!c) return;
    var muted = v.muted || v.volume === 0;
    this.el.classList.toggle("is-muted", muted);
    var b = c.querySelector("[data-mute]"), r = c.querySelector("[data-volume]");
    if (b) b.setAttribute("aria-label", muted ? "Unmute" : "Mute");
    if (r) {
      r.value = muted ? 0 : v.volume;
      r.style.setProperty("--pct", (muted ? 0 : v.volume * 100) + "%");
    }
    prefs.set("volume", String(v.volume));
    prefs.set("muted", v.muted ? "1" : "0");
  };

  // renderTime updates the clock and seek bar (or, live, whether playback is
  // behind the live edge). at previews a position while scrubbing.
  Player.prototype.renderTime = function (at) {
    var c = this.controls, v = this.video;
    if (!c) return;
    if (this.mode !== "replay") {
      var behind = v.paused;
      if (this.hls && this.hls.latency != null) behind = behind || this.hls.latency > (this.hls.targetLatency || 6) + 8;
      else if (!v.srcObject && v.seekable.length) behind = behind || v.seekable.end(v.seekable.length - 1) - v.currentTime > 20;
      this.el.classList.toggle("is-behind", behind);
      var g = c.querySelector("[data-golive]");
      if (g) g.setAttribute("aria-label", behind ? "Go live" : "Live");
      return;
    }
    if (this.scrubbing && at === undefined) return;
    var total = this.total(), pos = at !== undefined ? at : this.position();
    var now = c.querySelector("[data-now]"), all = c.querySelector("[data-total]"), seek = c.querySelector("[data-seek]");
    if (now) now.textContent = clock(pos);
    if (all) all.textContent = "/ " + clock(total);
    if (!seek) return;
    var buffered = 0, b = v.buffered;
    for (var i = 0; i < b.length; i++) {
      if (b.start(i) <= v.currentTime + 0.5 && b.end(i) >= v.currentTime) buffered = this.partStart(this.part) + this.offset + b.end(i);
    }
    seek.max = String(total || 0);
    if (!this.scrubbing) seek.value = String(Math.min(pos, total || 0));
    seek.disabled = !total;
    seek.setAttribute("aria-valuetext", clock(pos) + " of " + clock(total));
    seek.style.setProperty("--pct", (total ? Math.min(100, pos / total * 100) : 0) + "%");
    seek.style.setProperty("--buf", (total ? Math.min(100, buffered / total * 100) : 0) + "%");
  };

  // destroy releases the connection and media when the element goes away
  // (the studio's status panel swaps it out when a broadcast ends).
  Player.prototype.destroy = function () {
    this.destroyed = true;
    clearTimeout(this.retryTimer);
    clearTimeout(this.hideTimer);
    if (this.onFullscreen) {
      document.removeEventListener("fullscreenchange", this.onFullscreen);
      document.removeEventListener("webkitfullscreenchange", this.onFullscreen);
    }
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
