// Go live from the browser over WHIP: camera, screen or microphone, no
// encoder software. Publishes to /ingest/whip/<slug> with the stream key as a
// bearer token, exactly as OBS's WHIP output would.
(function () {
  "use strict";
  var root = document.querySelector("[data-golive]");
  if (!root) return;

  var endpoint = root.dataset.endpoint;
  var key = root.dataset.key;
  var video = root.querySelector("video");
  var source = root.querySelector("[name=source]");
  var quality = root.querySelector("[name=quality]");
  var previewBtn = root.querySelector("[data-preview]");
  var goBtn = root.querySelector("[data-go]");
  var stopBtn = root.querySelector("[data-stop]");
  // The status badge sits in the page heading, outside the widget.
  var status = document.querySelector("[data-golive-status]");
  var stream = null, pc = null, session = null;

  var sizes = { "1080": [1920, 1080], "720": [1280, 720], "480": [854, 480] };

  function say(text, live) {
    status.textContent = text;
    status.classList.toggle("badge-live", !!live);
  }

  function stopTracks() {
    if (stream) stream.getTracks().forEach(function (t) { t.stop(); });
    stream = null;
  }

  function capture() {
    stopTracks();
    var size = sizes[quality.value] || sizes["720"];
    var vc = { width: { ideal: size[0] }, height: { ideal: size[1] }, frameRate: { ideal: 30 } };
    var audio = { echoCancellation: false, noiseSuppression: false, autoGainControl: false };
    if (source.value === "screen") {
      return navigator.mediaDevices.getDisplayMedia({ video: vc, audio: true }).then(function (screen) {
        return navigator.mediaDevices.getUserMedia({ audio: audio }).then(function (mic) {
          mic.getAudioTracks().forEach(function (t) { screen.addTrack(t); });
          return screen;
        }, function () { return screen; });
      });
    }
    if (source.value === "audio") return navigator.mediaDevices.getUserMedia({ audio: audio });
    return navigator.mediaDevices.getUserMedia({ video: vc, audio: audio });
  }

  function preview() {
    return capture().then(function (s) {
      stream = s;
      video.srcObject = s;
      video.muted = true;
      video.play().catch(function () {});
      goBtn.disabled = false;
      say("Preview — not live yet");
    }).catch(function (err) {
      say("Couldn't access your " + (source.value === "screen" ? "screen" : "camera or microphone") + ": " + err.message);
    });
  }

  // H.264 plays in every browser's HLS stack; VP8 does not. Prefer it when
  // the browser lets us choose.
  function preferH264(pc) {
    if (!window.RTCRtpSender || !RTCRtpSender.getCapabilities) return;
    var caps = RTCRtpSender.getCapabilities("video");
    if (!caps) return;
    var h264 = caps.codecs.filter(function (c) { return /h264/i.test(c.mimeType); });
    var rest = caps.codecs.filter(function (c) { return !/h264/i.test(c.mimeType); });
    pc.getTransceivers().forEach(function (t) {
      if (t.sender.track && t.sender.track.kind === "video" && t.setCodecPreferences && h264.length) {
        t.setCodecPreferences(h264.concat(rest));
      }
    });
  }

  function waitForIce(pc) {
    return new Promise(function (resolve) {
      if (pc.iceGatheringState === "complete") return resolve();
      var t = setTimeout(resolve, 2000);
      pc.addEventListener("icegatheringstatechange", function () {
        if (pc.iceGatheringState === "complete") { clearTimeout(t); resolve(); }
      });
    });
  }

  function goLive() {
    if (!stream) return;
    goBtn.disabled = true;
    say("Connecting…");
    pc = new RTCPeerConnection();
    stream.getTracks().forEach(function (t) { pc.addTransceiver(t, { direction: "sendonly", streams: [stream] }); });
    preferH264(pc);
    pc.onconnectionstatechange = function () {
      if (pc.connectionState === "connected") { say("On air", true); stopBtn.hidden = false; goBtn.hidden = true; }
      if (pc.connectionState === "failed") { say("Connection lost. Check your network and go live again."); reset(); }
    };
    pc.createOffer().then(function (o) { return pc.setLocalDescription(o); })
      .then(function () { return waitForIce(pc); })
      .then(function () {
        return fetch(endpoint, { method: "POST", headers: { "Content-Type": "application/sdp", Authorization: "Bearer " + key },
          body: pc.localDescription.sdp, credentials: "same-origin" });
      })
      .then(function (r) {
        if (!r.ok) return r.text().then(function (t) { throw new Error(t || ("HTTP " + r.status)); });
        session = r.headers.get("Location");
        return r.text();
      })
      .then(function (answer) { return pc.setRemoteDescription({ type: "answer", sdp: answer }); })
      .catch(function (err) { say("Couldn't go live: " + err.message); reset(); });
  }

  function reset() {
    if (pc) { pc.close(); pc = null; }
    goBtn.hidden = false;
    goBtn.disabled = !stream;
    stopBtn.hidden = true;
  }

  function stop() {
    if (session) fetch(session, { method: "DELETE", headers: { Authorization: "Bearer " + key } }).catch(function () {});
    session = null;
    reset();
    say("Ended");
  }

  previewBtn.addEventListener("click", preview);
  goBtn.addEventListener("click", goLive);
  stopBtn.addEventListener("click", stop);
  source.addEventListener("change", function () { if (stream) preview(); });
  quality.addEventListener("change", function () { if (stream) preview(); });
  window.addEventListener("beforeunload", function (e) {
    if (pc && pc.connectionState === "connected") { e.preventDefault(); e.returnValue = ""; }
  });
})();
