// Applies the saved theme before the page paints (no flash of the wrong colours). "dark" or "light" is a choice made in the
// Options menu; with nothing saved the page follows the system setting.
(function () {
  try {
    var t = localStorage.getItem("gmsg.theme");
    if (t === "dark" || t === "light") { document.documentElement.setAttribute("data-theme", t); }
  } catch (e) { /* storage may be blocked: follow the system */ }
})();
