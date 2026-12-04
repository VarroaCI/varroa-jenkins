/*
 * Varroa bar for Jenkins controllers. Styles come from varroa-tokens.css and
 * varroa-bar.css, which header.jelly links. This script sets no style and
 * no colour. It builds every node with DOM calls.
 */
(function () {
  if (document.getElementById('varroa-banner')) return;

  var script = document.currentScript;
  if (!script) return;
  var configURL = script.getAttribute('data-varroa-config');
  if (!configURL) return;

  var params = new URL('https://x/' + configURL).searchParams;
  var controller = params.get('controller') || '';
  var namespace = params.get('namespace') || '';
  var back = params.get('back') || '';
  var cluster = (back.match(/\/controllers\/([^/]+)\//) || [])[1] || '';
  var userId = script.getAttribute('data-user-id') || '';
  var userName = script.getAttribute('data-user-name') || '';
  var email = script.getAttribute('data-user-email') || '';
  var role = script.getAttribute('data-user-role') || '';
  var groups = (script.getAttribute('data-user-groups') || '').split(',').filter(Boolean);
  var rootUrl = (script.getAttribute('data-root-url') || '').replace(/\/+$/, '');
  var crumbField = script.getAttribute('data-crumb-field') || '';
  var crumbValue = script.getAttribute('data-crumb-value') || '';
  var headless = script.getAttribute('data-headless') === 'true';

  var SVGNS = 'http://www.w3.org/2000/svg';

  function el(tag, cls, text) {
    var node = document.createElement(tag);
    if (cls) node.className = cls;
    if (text) node.textContent = text;
    return node;
  }

  function icon(cls, paths, strokeWidth) {
    var s = document.createElementNS(SVGNS, 'svg');
    s.setAttribute('viewBox', '0 0 24 24');
    s.setAttribute('fill', 'none');
    s.setAttribute('stroke', 'currentColor');
    s.setAttribute('stroke-width', strokeWidth || '1.7');
    s.setAttribute('aria-hidden', 'true');
    s.setAttribute('class', cls);
    for (var i = 0; i < paths.length; i++) {
      var p = document.createElementNS(SVGNS, 'path');
      p.setAttribute('d', paths[i]);
      s.appendChild(p);
    }
    return s;
  }

  function initials(name, id) {
    var t = (name || id).trim().split(/\s+/);
    if (t.length >= 2) return (t[0].charAt(0) + t[1].charAt(0)).toUpperCase();
    return (name || id).substring(0, 2).toUpperCase();
  }

  var bar = el('nav');
  bar.id = 'varroa-banner';
  bar.setAttribute('aria-label', 'Varroa');

  // The brand is a link only when the banner URL names a dashboard.
  var brand = el(back ? 'a' : 'span', 'vb-brand');
  if (back) {
    brand.href = back;
    brand.setAttribute('aria-label', 'Varroa');
  }
  brand.appendChild(icon('vb-mark', [
    'M12 2.5 L20.5 7.25 L20.5 16.75 L12 21.5 L3.5 16.75 L3.5 7.25 Z',
    'M12 8 L15.5 10 L15.5 14 L12 16 L8.5 14 L8.5 10 Z'
  ]));
  brand.appendChild(el('span', 'vb-word', 'Varroa'));
  bar.appendChild(brand);
  bar.appendChild(el('span', 'vb-sep'));
  bar.appendChild(el('span', 'vb-name', controller));

  var pill = el('span', 'vb-pill');
  pill.id = 'varroa-mite-chip';
  pill.setAttribute('data-state', 'off');
  pill.setAttribute('title', 'Mite offline');
  pill.appendChild(el('span', 'vb-dot'));
  var pillLabel = el('span', 'vb-label', 'Mite offline');
  pill.appendChild(pillLabel);
  bar.appendChild(pill);

  // The break-glass marker carries no identity data. It is text only.
  if (headless) {
    var marker = el('span', 'vb-glass', 'Break-glass session — audited');
    marker.id = 'varroa-breakglass-marker';
    bar.appendChild(marker);
  }

  bar.appendChild(el('span', 'vb-spacer'));
  bar.appendChild(el('span', 'vb-scope', (cluster ? cluster + '/' : '') + namespace));

  if (back) {
    var open = el('a', 'vb-back');
    open.href = back;
    open.setAttribute('aria-label', 'Open this controller in Varroa');
    open.appendChild(icon('', ['M9 14 L4 9 L9 4', 'M4 9 H15 A5 5 0 0 1 15 19 H11'], '1.9'));
    open.appendChild(el('span', 'vb-label', 'Open in Varroa'));
    bar.appendChild(open);
  }

  var avatar = null;
  var menu = null;
  if (userId) {
    avatar = el('button', 'vb-avatar', initials(userName, userId));
    avatar.type = 'button';
    avatar.setAttribute('aria-expanded', 'false');
    avatar.setAttribute('aria-controls', 'varroa-profile-menu');
    avatar.setAttribute('aria-label', 'Account: ' + (userName || userId));

    menu = el('div', 'vb-menu');
    menu.id = 'varroa-profile-menu';
    menu.hidden = true;

    var head = el('div', 'vb-menu-head');
    head.appendChild(el('span', 'vb-avatar', initials(userName, userId)));
    var who = el('div');
    who.appendChild(el('div', 'vb-name', userName || userId));
    if (role) who.appendChild(el('div', 'vb-scope', role));
    if (email) who.appendChild(el('div', 'vb-scope', email));
    if (groups.length > 0) {
      var shown = groups.slice(0, 8).join(', ');
      who.appendChild(el('div', 'vb-scope', groups.length > 8 ? shown + ', +' + (groups.length - 8) + ' more' : shown));
    }
    head.appendChild(who);
    menu.appendChild(head);

    var userPath = rootUrl + '/user/' + encodeURIComponent(userId);
    var items = [
      ['View profile', userPath + '/'],
      ['Configure / API token', userPath + '/configure']
    ];
    if (back) items.push(['Back to Varroa dashboard', back]);
    for (var i = 0; i < items.length; i++) {
      var link = el('a', '', items[i][0]);
      link.href = items[i][1];
      menu.appendChild(link);
    }

    // Sign out is a POST form with the Jenkins crumb.
    var form = el('form');
    form.method = 'post';
    form.action = rootUrl + '/logout';
    if (crumbField) {
      var crumb = el('input');
      crumb.type = 'hidden';
      crumb.name = crumbField;
      crumb.value = crumbValue;
      form.appendChild(crumb);
    }
    var signOut = el('button', 'vb-item', 'Sign out');
    signOut.type = 'submit';
    form.appendChild(signOut);
    menu.appendChild(form);

    bar.appendChild(avatar);
    bar.appendChild(menu);

    var closeMenu = function () {
      menu.hidden = true;
      avatar.setAttribute('aria-expanded', 'false');
    };
    avatar.addEventListener('click', function (e) {
      e.stopPropagation();
      menu.hidden = !menu.hidden;
      avatar.setAttribute('aria-expanded', String(!menu.hidden));
    });
    document.addEventListener('click', function (e) {
      if (!menu.hidden && !menu.contains(e.target)) closeMenu();
    });
    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape' && !menu.hidden) {
        closeMenu();
        avatar.focus();
      }
    });
  }

  function install() {
    var header = document.getElementById('page-header');
    if (header && header.parentNode) {
      header.parentNode.insertBefore(bar, header);
    } else {
      document.body.insertBefore(bar, document.body.firstChild);
    }
  }
  // The header may parse after this script, so wait for the document.
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', install);
  } else {
    install();
  }

  function refresh() {
    fetch(rootUrl + '/userContent/varroa-operator-status.json?_=' + Date.now())
      .then(function (r) { return r.ok ? r.json() : null; })
      .then(function (d) {
        if (!d) return;
        var on = d.connected === true;
        var label = on ? 'Mite linked' : 'Mite offline';
        pill.setAttribute('data-state', on ? 'on' : 'off');
        pill.setAttribute('title', label);
        pillLabel.textContent = label;
      })
      .catch(function () {});
  }
  refresh();
  setInterval(refresh, 15000);
})();
