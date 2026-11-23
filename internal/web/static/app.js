// Minimal seedmirage JS: light/dark theme toggle (no inline script: strict CSP).
(function () {
  "use strict";
  var KEY = "sm-theme";
  var root = document.documentElement;
  try {
    var saved = localStorage.getItem(KEY);
    if (saved === "light" || saved === "dark") {
      root.setAttribute("data-theme", saved);
    }
  } catch (e) {
    /* storage unavailable: keep the system theme */
  }
  // Hourly schedule (settings): the displayed value follows the slider, and a
  // preset fills the 24 sliders. Delegated listeners: the form is
  // replaced by htmx after each save.
  document.addEventListener("input", function (ev) {
    var el = ev.target;
    if (el && el.matches && el.matches("input[data-hour]")) {
      var out = el.parentNode.querySelector("output");
      if (out) {
        out.textContent = el.value;
      }
    }
  });
  document.addEventListener("click", function (ev) {
    var btn = ev.target && ev.target.closest ? ev.target.closest("[data-hourly-preset]") : null;
    if (!btn) {
      return;
    }
    var values = btn.getAttribute("data-hourly-preset").split(",");
    var sliders = btn.closest("div.flex-col").querySelectorAll("input[data-hour]");
    sliders.forEach(function (s, i) {
      if (i < values.length) {
        s.value = values[i];
        var out = s.parentNode.querySelector("output");
        if (out) {
          out.textContent = values[i];
        }
      }
    });
  });
  document.addEventListener("DOMContentLoaded", function () {
    var btn = document.querySelector("[data-theme-toggle]");
    if (!btn) {
      return;
    }
    btn.addEventListener("click", function () {
      var cur = root.getAttribute("data-theme");
      if (!cur) {
        cur = window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
      }
      var next = cur === "dark" ? "light" : "dark";
      root.setAttribute("data-theme", next);
      try {
        localStorage.setItem(KEY, next);
      } catch (e) {
        /* ignored */
      }
    });
  });
})();
