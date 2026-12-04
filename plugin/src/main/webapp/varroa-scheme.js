/*
 * Sets html[data-varroa-scheme] for the Varroa theme. header.jelly loads this
 * script only when the theme is on. The cookie preference wins. Otherwise the
 * browser setting decides, and a later browser change updates the page.
 */
(function () {
  var script = document.currentScript;
  var pref = script ? script.getAttribute('data-varroa-scheme-pref') : '';
  var root = document.documentElement;
  if (pref === 'light' || pref === 'dark') {
    root.setAttribute('data-varroa-scheme', pref);
    return;
  }
  if (!window.matchMedia) {
    root.setAttribute('data-varroa-scheme', 'light');
    return;
  }
  var query = window.matchMedia('(prefers-color-scheme: dark)');
  function apply() {
    root.setAttribute('data-varroa-scheme', query.matches ? 'dark' : 'light');
  }
  apply();
  if (query.addEventListener) {
    query.addEventListener('change', apply);
  } else if (query.addListener) {
    query.addListener(apply);
  }
})();
