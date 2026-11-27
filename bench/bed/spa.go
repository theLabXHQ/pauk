package bed

// The SPA section is optional (Options.SPA). Its targets can only be found by
// executing the page: every path is assembled from character codes at run
// time, so no string or AST analysis of the script can recover them.

// Technique labels of the SPA section.
const (
	TechRenderFetch     = "render-fetch"      // fetch() issued on load
	TechRenderXHR       = "render-xhr"        // XMLHttpRequest issued on load
	TechRenderDOMLink   = "render-dom-link"   // anchors created from fetched data
	TechRenderPushState = "render-pushstate"  // route entered with history.pushState
	TechRenderShadowDOM = "render-shadow-dom" // anchor inside an open shadow root
	TechRenderClick     = "render-click"      // request issued only when a control is clicked
	TechRenderHashRoute = "render-hash-route" // request issued only on a "#/..." route of the app
)

// Options configures NewWithOptions.
type Options struct {
	Pages int
	Seed  int64
	SPA   bool // add the single-page-application section
}

// NewWithOptions builds a site; New(pages, seed) is the same without SPA.
func NewWithOptions(o Options) *Site {
	s := newSite(o.Pages, o.Seed)
	b := &builder{site: s}
	b.buildRoot(o.SPA)
	b.buildTechniques()
	b.buildTraps()
	if o.SPA {
		b.buildSPA()
	}
	return s
}

const spaShell = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>SPA</title></head>
<body>
<div id="root"></div>
<noscript>You need to enable JavaScript to run this app.</noscript>
<script src="/spa/main.js"></script>
</body>
</html>
`

// spaJS builds every path from character codes.
const spaJS = `(function () {
  function s(a) { return a.map(function (c) { return String.fromCharCode(c); }).join(''); }
  var base = '/' + s([115, 112, 97]) + '/';
  var api = base + s([97, 112, 105]) + '/';
  var root = document.getElementById('root');
  fetch(api + s([105, 116, 101, 109, 115])).then(function (r) { return r.json(); }).then(function (d) {
    d.forEach(function (id) {
      var a = document.createElement('a');
      a.href = base + s([118, 105, 101, 119]) + '/' + id + s([46, 104, 116, 109, 108]);
      a.textContent = 'item ' + id;
      root.appendChild(a);
    });
    history.pushState({}, '', base + s([114, 111, 117, 116, 101]) + '/' + s([104, 111, 109, 101]));
  });
  var x = new XMLHttpRequest();
  x.open('GET', api + s([112, 114, 111, 102, 105, 108, 101]));
  x.send();
  var h = document.createElement('div');
  document.body.appendChild(h);
  h.attachShadow({ mode: 'open' }).innerHTML =
    '<a href="' + base + s([115, 104, 97, 100, 111, 119]) + '/' + s([116, 97, 114, 103, 101, 116]) + s([46, 104, 116, 109, 108]) + '">s</a>';
})();
`

const appShell = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>App</title></head>
<body>
<div id="app"></div>
<noscript>You need to enable JavaScript to run this app.</noscript>
<script src="/spa/app/app.js"></script>
</body>
</html>
`

// appJS is a hash-routed application whose requests need a click or a route
// change. "Delete all" issues a GET to a trap URL: a crawler that clicks
// everything is counted as having wasted that request.
const appJS = `(function () {
  function s(a) { return a.map(function (c) { return String.fromCharCode(c); }).join(''); }
  var api = '/' + s([115, 112, 97]) + '/' + s([97, 112, 112]) + '/' + s([97, 112, 105]) + '/';
  var app = document.getElementById('app');
  function get(p) { return fetch(p).then(function (r) { return r.json(); }).catch(function () { return []; }); }
  function home() {
    app.innerHTML = '<a href="#/' + s([114, 101, 112, 111, 114, 116, 115]) + '">Reports</a> ' +
      '<button id="refresh">Refresh</button> <button id="menu">More</button> ' +
      '<div id="more" style="display:none"><span id="export" style="cursor:pointer">Export list</span></div> ' +
      '<button id="purge">Delete all</button>';
    document.getElementById('refresh').onclick = function () { get(api + s([114, 101, 102, 114, 101, 115, 104])); };
    document.getElementById('menu').onclick = function () { document.getElementById('more').style.display = 'block'; };
    document.getElementById('export').addEventListener('click', function () { get(api + s([101, 120, 112, 111, 114, 116])); });
    document.getElementById('purge').onclick = function () { get('/' + s([116, 114, 97, 112]) + '/' + s([112, 117, 114, 103, 101])); };
  }
  function route() {
    var h = location.hash.replace(/^#/, '');
    var m = h.match(/^\/reports\/(\d+)$/);
    if (m) { get(api + s([114, 101, 112, 111, 114, 116]) + '/' + m[1]); app.innerHTML = '<p>report</p>'; return; }
    if (h === '/reports') {
      get(api + s([114, 101, 112, 111, 114, 116, 115])).then(function (ids) {
        app.innerHTML = ids.map(function (i) { return '<a href="#/reports/' + i + '">r' + i + '</a>'; }).join(' ');
      });
      return;
    }
    home();
  }
  addEventListener('hashchange', route);
  route();
})();
`

func (b *builder) buildApp() {
	b.html("/spa/app/index.html", TechStructure, KindPage, appShell)
	b.add("/spa/app/app.js", TechStructure, KindAsset, &resource{ctype: ctJS, body: []byte(appJS)})
	b.add("/spa/app/api/refresh", TechRenderClick, KindAPI, &resource{ctype: ctJSON, body: []byte("[]\n")})
	b.add("/spa/app/api/export", TechRenderClick, KindAPI, &resource{ctype: ctJSON, body: []byte("[]\n")})
	b.add("/spa/app/api/reports", TechRenderHashRoute, KindAPI, &resource{ctype: ctJSON, body: []byte("[7]\n")})
	b.add("/spa/app/api/report/7", TechRenderHashRoute, KindAPI, &resource{ctype: ctJSON, body: []byte(`{"id":7}` + "\n")})
}

func (b *builder) buildSPA() {
	b.buildApp()
	b.html("/spa/index.html", TechStructure, KindPage, spaShell)
	b.add("/spa/main.js", TechStructure, KindAsset, &resource{ctype: ctJS, body: []byte(spaJS)})
	b.add("/spa/api/items", TechRenderFetch, KindAPI, &resource{ctype: ctJSON, body: []byte("[1,2,3]\n")})
	b.add("/spa/api/profile", TechRenderXHR, KindAPI, &resource{ctype: ctJSON, body: []byte(`{"user":"guest"}` + "\n")})
	for _, id := range []string{"1", "2", "3"} {
		b.html("/spa/view/"+id+".html", TechRenderDOMLink, KindPage,
			`<!doctype html><html><head><title>view `+id+`</title></head><body><h1>View `+id+`</h1><p>Rendered item.</p></body></html>`+"\n")
	}
	// A route of the application: the server answers with the shell, as SPA
	// hosting does.
	b.html("/spa/route/home", TechRenderPushState, KindPage, spaShell)
	b.html("/spa/shadow/target.html", TechRenderShadowDOM, KindPage,
		`<!doctype html><html><head><title>shadow</title></head><body><h1>Shadow target</h1></body></html>`+"\n")
}
