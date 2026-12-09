// Small page behaviours shared by every page. Each feature is a data attribute,
// so the HTML works without JavaScript and gains polish with it. (The studio
// also loads htmx for its live panels; everything here works with or without it.)
(function () {
  "use strict";

  // Copy to clipboard: <button data-copy="#id"> or data-copy-text="...".
  document.addEventListener("click", function (e) {
    var btn = e.target.closest("[data-copy], [data-copy-text]");
    if (!btn) return;
    var text = btn.getAttribute("data-copy-text");
    if (text === null) {
      var el = document.querySelector(btn.getAttribute("data-copy"));
      text = el ? el.textContent.trim() : "";
    }
    copyText(text).then(function () {
      var label = btn.textContent;
      btn.textContent = "Copied";
      setTimeout(function () { btn.textContent = label; }, 1400);
    }).catch(function () {});
  });

  // navigator.clipboard exists only on https and localhost; a site reached
  // over plain http (say, from a phone on the local network) copies through
  // a hidden textarea instead.
  function copyText(text) {
    if (navigator.clipboard && window.isSecureContext) return navigator.clipboard.writeText(text);
    return new Promise(function (resolve, reject) {
      var ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      var ok = false;
      try { ok = document.execCommand("copy"); } catch (e) {}
      document.body.removeChild(ta);
      if (ok) resolve(); else reject(new Error("copy failed"));
    });
  }

  // Reveal blurred secrets: <div class="secret"> ... <button data-reveal>.
  document.addEventListener("click", function (e) {
    var btn = e.target.closest("[data-reveal]");
    if (!btn) return;
    var box = btn.closest(".secret");
    if (!box) return;
    var shown = box.classList.toggle("revealed");
    btn.textContent = shown ? "Hide" : "Show";
  });

  // Confirm destructive submits: <form data-confirm="..."> or a submit
  // <button data-confirm="..."> when only one button in a form is destructive.
  document.addEventListener("submit", function (e) {
    var btn = e.submitter;
    var msg = (btn && btn.getAttribute("data-confirm")) ||
      (e.target.getAttribute && e.target.getAttribute("data-confirm"));
    if (msg && !window.confirm(msg)) e.preventDefault();
  });

  // Theme toggle.
  document.addEventListener("click", function (e) {
    if (!e.target.closest("[data-theme-toggle]")) return;
    var root = document.documentElement;
    var current = root.getAttribute("data-theme") ||
      (window.matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark");
    var next = current === "light" ? "dark" : "light";
    root.setAttribute("data-theme", next);
    try { localStorage.setItem("theme", next); } catch (err) {}
  });

  // Close the mobile menu after navigating within the page.
  document.addEventListener("click", function (e) {
    var link = e.target.closest(".menu-panel a");
    if (link) { var d = link.closest("details"); if (d) d.open = false; }
  });

  // all finds matches within root, including root itself.
  function all(root, sel) {
    var found = Array.prototype.slice.call(root.querySelectorAll(sel));
    if (root.matches && root.matches(sel)) found.unshift(root);
    return found;
  }

  // enhance applies per-element touches to a page, and to content htmx swaps in.
  function enhance(root) {
    // Server timestamps in the viewer's own timezone: <time data-local datetime="...">.
    all(root, "time[data-local]").forEach(function (t) {
      var d = new Date(t.getAttribute("datetime"));
      if (!isNaN(d)) t.textContent = d.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
    });
    // Flash messages fade after a while.
    all(root, ".flash").forEach(function (f) {
      setTimeout(function () { f.hidden = true; }, 8000);
    });
  }
  enhance(document);
  document.addEventListener("htmx:load", function (e) {
    if (e.target !== document.body) enhance(e.target);
  });

  // Show/hide fields that depend on a select: <div data-show-when="access=members">.
  function syncConditional() {
    document.querySelectorAll("[data-show-when]").forEach(function (el) {
      var parts = el.getAttribute("data-show-when").split("=");
      var input = document.querySelector('[name="' + parts[0] + '"]:checked, select[name="' + parts[0] + '"]');
      el.hidden = !input || input.value !== parts[1];
    });
  }
  document.addEventListener("change", syncConditional);
  syncConditional();
})();
