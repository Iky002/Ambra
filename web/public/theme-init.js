(function () {
  try {
    var themes = {
      'amber-obsidian': { mode: 'dark', color: '#09090d' },
      'midnight-ocean': { mode: 'dark', color: '#060c18' },
      'aurora-violet': { mode: 'dark', color: '#090714' },
      'emerald-forest': { mode: 'dark', color: '#060e0b' },
      'crimson-cinema': { mode: 'dark', color: '#0c0709' },
      'oled-pure': { mode: 'dark', color: '#000000' },
      'daylight-ivory': { mode: 'light', color: '#f5f4ef' }
    };

    function isDemoQuery() {
      var search = (window.location && window.location.search) || '';
      var hash = (window.location && window.location.hash) || '';
      var qIdx = hash.indexOf('?');
      var hashQuery = qIdx >= 0 ? hash.slice(qIdx) : '';
      var demoRe = /(?:^|[?&])demo=(?:1|true)(?:&|$)/i;
      return demoRe.test(search) || demoRe.test(hashQuery);
    }

    function readValidUserId(storageKey) {
      var raw = localStorage.getItem(storageKey);
      if (!raw) return '';
      try {
        var parsed = JSON.parse(raw);
        if (
          parsed &&
          typeof parsed.userId === 'string' &&
          parsed.userId.trim() &&
          typeof parsed.accessToken === 'string' &&
          parsed.accessToken.trim()
        ) {
          return parsed.userId.trim();
        }
      } catch (e) {}
      return '';
    }

    var demoPreferred = isDemoQuery();
    var uid = demoPreferred
      ? readValidUserId('ambra_demo_auth_v1')
      : readValidUserId('ambra_web_auth_v1') || readValidUserId('ambra_demo_auth_v1');

    var saved = uid
      ? localStorage.getItem('ambra_theme:' + uid)
      : localStorage.getItem('ambra_theme:last');

    var id = saved && themes[saved] ? saved : 'amber-obsidian';
    var meta = themes[id];
    var el = document.documentElement;
    el.dataset.theme = id;
    el.dataset.themeMode = meta.mode;
    el.classList.remove('dark', 'light');
    el.classList.add(meta.mode);
    var tc = document.querySelector('meta[name="theme-color"]');
    if (tc) tc.setAttribute('content', meta.color);
  } catch (e) {}
})();
