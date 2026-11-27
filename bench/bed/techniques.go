package bed

import (
	"net/http"
	"strings"
)

// techniqueLabels lists the single-target discovery techniques in hub order.
var techniqueLabels = [...]string{
	"a-href", "a-href-relative-dotdot", "base-href", "area-href", "link-rel-next",
	"iframe-src", "script-src", "img-src", "img-srcset", "source-srcset",
	"video-poster", "object-data", "embed-src", "form-action-get", "form-action-post",
	"button-formaction", "meta-refresh", "a-ping", "blockquote-cite", "noscript-a",
	"html-comment", "data-attr", "json-script", "inline-js-string", "js-fetch",
	"js-axios", "js-xhr", "js-concat", "js-template-literal", "js-import",
	"js-websocket", "header-link", "redirect-location", "robots-disallow",
	"robots-sitemap-directive", "sitemap-xml", "deep-nesting", "svg-a-href",
	"manifest", "sourcemap",
}

// Techniques returns the labels of the discovery techniques that each have a
// target reachable only through that technique.
func Techniques() []string {
	return append([]string(nil), techniqueLabels[:]...)
}

// deepNestingDepth is the number of nested <div> elements around the
// deep-nesting anchor.
const deepNestingDepth = 600

// target registers an HTML target for a technique at /t/{label}/{name} and
// returns its path. The body is unique and contains no URLs.
func (b *builder) target(label, name, kind string) string {
	path := "/t/" + label + "/" + name
	b.html(path, label, kind, `<!doctype html><html><head><meta charset="utf-8"><title>target `+label+`</title></head>`+
		`<body><h1>Target</h1><p>Found through technique <code>`+label+`</code> (`+name+`).</p></body></html>`+"\n")
	return path
}

// targetJSON registers a JSON API target at /t/{label}/target.json.
func (b *builder) targetJSON(label string) string {
	path := "/t/" + label + "/target.json"
	b.add(path, label, KindAPI, &resource{
		ctype: ctJSON,
		body:  []byte(`{"ok":true,"technique":"` + label + `"}` + "\n"),
	})
	return path
}

// subHub registers a sub-hub page and returns its path.
func (b *builder) subHub(path, title, head, body string, header ...[2]string) string {
	b.add(path, TechStructure, KindPage, &resource{
		ctype:  ctHTML,
		header: header,
		body: []byte(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>` + title + `</title>` + head + `</head>
<body>
<h1>` + title + `</h1>
` + body + `
</body>
</html>
`),
	})
	return path
}

func (b *builder) buildTechniques() {
	var head, body strings.Builder
	section := func(label, markup string) {
		body.WriteString(`<section id="s-` + label + `"><h2>` + label + `</h2>` + markup + "</section>\n")
	}

	// --- plain markup techniques on the hub itself ---

	section("a-href", `<a href="`+b.target("a-href", "target.html", KindPage)+`">plain anchor</a>`)

	b.target("a-href-relative-dotdot", "target.html", KindPage)
	section("a-href-relative-dotdot", `<a href="../t/a-href/../a-href-relative-dotdot/target.html">dot-dot anchor</a>`)

	section("area-href", `<map name="m"><area shape="rect" coords="0,0,10,10" alt="area" href="`+
		b.target("area-href", "target.html", KindPage)+`"></map>`)

	head.WriteString(`<link rel="next" href="` + b.target("link-rel-next", "target.html", KindPage) + `">` + "\n")

	section("iframe-src", `<iframe src="`+b.target("iframe-src", "target.html", KindPage)+`" title="frame"></iframe>`)

	b.add("/t/script-src/target.js", "script-src", KindAsset, &resource{
		ctype: ctJS,
		body:  []byte("// target for technique script-src\nvoid 0;\n"),
	})
	section("script-src", `<script src="/t/script-src/target.js"></script>`)

	section("img-src", `<img alt="img" src="`+b.target("img-src", "target.html", KindAsset)+`">`)

	// Two candidates; the first URL carries a comma inside its query string,
	// which a parser splitting naively on "," will cut in half.
	srcsetA := b.target("img-srcset", "target-1x.html?crop=10,20", KindAsset)
	srcsetB := b.target("img-srcset", "target-2x.html", KindAsset)
	section("img-srcset", `<img alt="srcset" srcset="`+srcsetA+` 1x, `+srcsetB+` 2x">`)

	section("source-srcset", `<picture><source media="(min-width: 1px)" srcset="`+
		b.target("source-srcset", "target.html", KindAsset)+` 1x"><img alt="picture"></picture>`)

	section("video-poster", `<video poster="`+b.target("video-poster", "target.html", KindAsset)+`" preload="none"></video>`)

	section("object-data", `<object data="`+b.target("object-data", "target.html", KindAsset)+`" type="text/html"></object>`)

	section("embed-src", `<embed src="`+b.target("embed-src", "target.html", KindAsset)+`" type="text/html">`)

	// No named controls: submitting the GET form requests exactly the action URL.
	section("form-action-get", `<form method="get" action="`+b.target("form-action-get", "target.html", KindPage)+
		`"><input type="submit" value="go"></form>`)

	section("form-action-post", `<form method="post" action="`+b.target("form-action-post", "target.html", KindPage)+
		`"><input type="text" name="q" value="x"><input type="submit" value="send"></form>`)

	// The form has no action attribute, so only formaction leads anywhere new.
	section("button-formaction", `<form method="get"><button type="submit" formaction="`+
		b.target("button-formaction", "target.html", KindPage)+`">go</button></form>`)

	section("a-ping", `<a href="#s-a-ping" ping="`+b.target("a-ping", "target.html", KindPage)+`">ping</a>`)

	section("blockquote-cite", `<blockquote cite="`+b.target("blockquote-cite", "target.html", KindPage)+`">quoted</blockquote>`)

	section("noscript-a", `<noscript><a href="`+b.target("noscript-a", "target.html", KindPage)+`">no script</a></noscript>`)

	section("html-comment", `<!-- <a href="`+b.target("html-comment", "target.html", KindPage)+`">retired link</a> -->`)

	section("data-attr", `<div data-href="`+b.target("data-attr", "target-href.html", KindPage)+`">data-href</div>`+
		`<div data-url="`+b.target("data-attr", "target-url.html", KindPage)+`">data-url</div>`)

	jsonTarget := b.target("json-script", "target.html", KindPage)
	section("json-script", `<script type="application/json" id="state">{"next":"`+
		strings.ReplaceAll(jsonTarget, "/", `\/`)+`","page":1}</script>`)

	// Wrapped in a function that is never called, so that a browser loading
	// the hub is not navigated away from it.
	section("inline-js-string", `<script>function leaveHub() { location.href = "`+
		b.target("inline-js-string", "target.html", KindPage)+`"; }</script>`)

	section("svg-a-href", `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="40" height="20">`+
		`<a xlink:href="`+b.target("svg-a-href", "target-xlink.html", KindPage)+`"><rect width="20" height="20"/></a>`+
		`<a href="`+b.target("svg-a-href", "target-href.html", KindPage)+`"><rect x="20" width="20" height="20"/></a></svg>`)

	// --- manifest ---

	manifestTarget := b.target("manifest", "target.html", KindPage)
	b.add("/t/manifest/app.webmanifest", TechStructure, KindAsset, &resource{
		ctype: "application/manifest+json",
		body:  []byte(`{"name":"PAUK test bed","display":"standalone","start_url":"` + manifestTarget + `"}` + "\n"),
	})
	head.WriteString(`<link rel="manifest" href="/t/manifest/app.webmanifest">` + "\n")

	// --- redirect ---

	redirectTarget := b.target("redirect-location", "target.html", KindPage)
	b.add("/t/redirect-location/go", TechStructure, KindPage, &resource{
		status: http.StatusFound,
		ctype:  ctHTML,
		header: [][2]string{{"Location", redirectTarget}},
		body:   []byte("<!doctype html><html><head><title>Found</title></head><body><p>Moved.</p></body></html>\n"),
	})
	section("redirect-location", `<a href="/t/redirect-location/go">redirect</a>`)

	// --- sub-hubs for techniques that affect a whole page ---

	b.target("base-href", "real/target.html", KindPage)
	baseHub := b.subHub("/t/base-href/hub/index.html", "base href sub-hub",
		`<base href="/t/base-href/real/">`,
		`<a href="target.html">resolved against the base element</a>`)

	refreshHub := b.subHub("/t/meta-refresh/hub.html", "meta refresh sub-hub",
		`<meta http-equiv="refresh" content="0; url=`+b.target("meta-refresh", "target.html", KindPage)+`">`,
		`<p>This page refreshes.</p>`)

	linkHub := b.subHub("/t/header-link/hub.html", "Link header sub-hub", "",
		`<p>The next page is announced in a response header.</p>`,
		[2]string{"Link", `<` + b.target("header-link", "target.html", KindPage) + `>; rel="next"`})

	deepHub := b.subHub("/t/deep-nesting/hub.html", "deep nesting sub-hub", "",
		strings.Repeat("<div>", deepNestingDepth)+
			`<a href="`+b.target("deep-nesting", "target.html", KindPage)+`">deep anchor</a>`+
			strings.Repeat("</div>", deepNestingDepth))

	section("sub-hubs", `<ul>`+
		`<li><a href="`+baseHub+`">base href</a></li>`+
		`<li><a href="`+refreshHub+`">meta refresh</a></li>`+
		`<li><a href="`+linkHub+`">Link header</a></li>`+
		`<li><a href="`+deepHub+`">deep nesting</a></li>`+
		`</ul>`)

	// --- external script ---

	b.buildAppJS()
	body.WriteString(`<script src="/t/js/app.js"></script>` + "\n")

	// --- robots.txt and sitemaps (not linked from any page) ---

	robotsTarget := b.target("robots-disallow", "target.html", KindPage)
	b.add("/robots.txt", TechStructure, KindAsset, &resource{
		ctype: ctText,
		body:  []byte("User-agent: *\nDisallow: " + robotsTarget + "\n\nSitemap: /sitemap-extra.xml\n"),
	})
	b.add("/sitemap-extra.xml", TechStructure, KindAsset, &resource{
		ctype: ctXML,
		body:  sitemap(b.target("robots-sitemap-directive", "target.html", KindPage)),
	})
	b.add("/sitemap.xml", TechStructure, KindAsset, &resource{
		ctype: ctXML,
		body:  sitemap(b.target("sitemap-xml", "target.html", KindPage)),
	})

	b.html("/t/index.html", TechStructure, KindPage, `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Discovery techniques hub</title>
`+head.String()+`</head>
<body>
<h1>Discovery techniques</h1>
`+body.String()+`</body>
</html>
`)
}

// sitemap renders a one-URL sitemap. The location is absolute, as the sitemap
// protocol requires; the origin is filled in per request from the Host header.
func sitemap(path string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>` + originPlaceholder + path + `</loc></url>
</urlset>
`)
}

// buildAppJS registers /t/js/app.js, its source map, and the targets that are
// only discoverable by analysing the script. Nothing in the script runs on
// load: every reference sits in a function that is never called.
func (b *builder) buildAppJS() {
	fetchTarget := b.targetJSON("js-fetch")
	axiosTarget := b.targetJSON("js-axios")
	xhrTarget := b.targetJSON("js-xhr")
	b.targetJSON("js-concat")
	b.targetJSON("js-template-literal")

	b.add("/t/js/chunk-abc.js", "js-import", KindAsset, &resource{
		ctype: ctJS,
		body:  []byte("// target for technique js-import\nexport default function chunk() { return \"abc\"; }\n"),
	})
	b.add("/t/js-websocket/socket", "js-websocket", KindAPI, &resource{
		status: http.StatusUpgradeRequired,
		ctype:  ctText,
		header: [][2]string{{"Upgrade", "websocket"}, {"Connection", "Upgrade"}},
		body:   []byte("websocket upgrade required (technique js-websocket)\n"),
	})
	b.add("/t/js/app.js.map", "sourcemap", KindAsset, &resource{
		ctype: ctJSON,
		body:  []byte(`{"version":3,"file":"app.js","sourceRoot":"","sources":["src/app.ts"],"names":[],"mappings":""}` + "\n"),
	})

	js := `"use strict";
// Test bed application script. No function below is invoked on load.

function loadWithFetch() {
  return fetch("` + fetchTarget + `").then(function (r) { return r.json(); });
}

function loadWithAxios() {
  return axios.get("` + axiosTarget + `");
}

function loadWithXHR() {
  var xhr = new XMLHttpRequest();
  xhr.open("POST", "` + xhrTarget + `");
  xhr.send("{}");
}

var concatBase = "/t/js-concat/";
function loadWithConcat() {
  return fetch(concatBase + "target.json");
}

const templateBase = "/t/js-template-literal";
function loadWithTemplate() {
  return fetch(` + "`${templateBase}/target.json`" + `);
}

function loadChunk() {
  return import("./chunk-abc.js");
}

function openSocket() {
  return new WebSocket("wss://" + location.host + "/t/js-websocket/socket");
}
//# sourceMappingURL=app.js.map
`
	b.add("/t/js/app.js", TechStructure, KindAsset, &resource{ctype: ctJS, body: []byte(js)})
}
