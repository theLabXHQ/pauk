package htmlx

import (
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/theLabXHQ/pauk/internal/discover"
)

const testBase = "https://example.com/dir/page.html?x=1#frag"

func mustURL(t testing.TB, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func ex(t testing.TB, doc string) *discover.Result {
	t.Helper()
	res, err := Extract(strings.NewReader(doc), mustURL(t, testBase), Options{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if res == nil {
		t.Fatal("nil result")
	}
	return res
}

func find(res *discover.Result, u, tag, attr string) *discover.Candidate {
	for i := range res.Candidates {
		c := &res.Candidates[i]
		if c.URL == u && c.Tag == tag && c.Attr == attr {
			return c
		}
	}
	return nil
}

func urls(res *discover.Result) []string {
	out := make([]string, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		out = append(out, c.URL)
	}
	return out
}

func dump(res *discover.Result) string {
	var sb strings.Builder
	for _, c := range res.Candidates {
		sb.WriteString("\n  " + c.URL + " [" + c.Tag + " " + c.Attr + " " + string(c.Kind) + " " + c.Source + " " + c.Conf.String() + " " + c.Method + "]")
	}
	return sb.String()
}

func fld(name, typ, value string) discover.Field {
	return discover.Field{Name: name, Type: typ, Value: value}
}

type want struct {
	url, tag, attr string
	kind           discover.Kind
	source         string
	conf           discover.Confidence
	method         string
}

func check(t *testing.T, res *discover.Result, ws ...want) {
	t.Helper()
	for _, w := range ws {
		c := find(res, w.url, w.tag, w.attr)
		if c == nil {
			t.Errorf("missing %s (%s %s); got:%s", w.url, w.tag, w.attr, dump(res))
			continue
		}
		src := w.source
		if src == "" {
			src = "html"
		}
		if c.Kind != w.kind || c.Source != src || c.Conf != w.conf || c.Method != w.method {
			t.Errorf("%s (%s %s): got kind=%s source=%s conf=%s method=%q, want kind=%s source=%s conf=%s method=%q",
				w.url, w.tag, w.attr, c.Kind, c.Source, c.Conf, c.Method, w.kind, src, w.conf, w.method)
		}
	}
}

const (
	D = discover.Declared
	I = discover.Inferred
	h = "https://example.com"
)

func TestTagAttributeFamilies(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []want
	}{
		{"a href ping", `<a href="/a" ping="/p1 https://t.example/p2">x</a>`, []want{
			{h + "/a", "a", "href", kL, "", D, ""},
			{h + "/p1", "a", "ping", kL, "", D, ""},
			{"https://t.example/p2", "a", "ping", kL, "", D, ""}}},
		{"area", `<map><area href="area.html" ping="/ap"></map>`, []want{
			{h + "/dir/area.html", "area", "href", kL, "", D, ""},
			{h + "/ap", "area", "ping", kL, "", D, ""}}},
		{"link rel", `<link rel="stylesheet" href="/s.css"><link rel="shortcut ICON" href="/f.ico">
			<link rel=preload href="/font.woff2" as=font><link rel=manifest href="/site.webmanifest">
			<link rel=canonical href="/canon"><link rel=alternate href="/feed.xml">
			<link rel=modulepreload href="/m.js"><link rel=preload as=script href="/p.js">
			<link rel=preload as=image imagesrcset="/i1.png 1x, /i2.png 2x">`, []want{
			{h + "/s.css", "link", "href", kR, "", D, ""},
			{h + "/f.ico", "link", "href", kR, "", D, ""},
			{h + "/font.woff2", "link", "href", kR, "", D, ""},
			{h + "/site.webmanifest", "link", "href", kM, "", D, ""},
			{h + "/canon", "link", "href", kL, "", D, ""},
			{h + "/feed.xml", "link", "href", kL, "", D, ""},
			{h + "/m.js", "link", "href", kS, "", D, ""},
			{h + "/p.js", "link", "href", kS, "", D, ""},
			{h + "/i1.png", "link", "imagesrcset", kR, "", D, ""},
			{h + "/i2.png", "link", "imagesrcset", kR, "", D, ""}}},
		{"script src", `<script src="/app.js"></script><script src=/b.js />`, []want{
			{h + "/app.js", "script", "src", kS, "", D, ""},
			{h + "/b.js", "script", "src", kS, "", D, ""}}},
		{"media src", `<img src="i.png" dynsrc="/dyn.avi" lowsrc="/low.png" longdesc="/desc.html" usemap="#m">
			<picture><source src="/s.webp" srcset="/s1.webp 1x"></picture>
			<video src="/v.mp4" poster="/poster.jpg"><track src="/subs.vtt"></video>
			<audio src="/a.mp3"></audio><embed src="/e.swf"><iframe src="/frame.html"></iframe>
			<frameset><frame src="/fr.html"></frameset><input type="IMAGE" src="/btn.png"><input type=text src="/no.png">`, []want{
			{h + "/dir/i.png", "img", "src", kR, "", D, ""},
			{h + "/dyn.avi", "img", "dynsrc", kR, "", D, ""},
			{h + "/low.png", "img", "lowsrc", kR, "", D, ""},
			{h + "/desc.html", "img", "longdesc", kL, "", D, ""},
			{h + "/s.webp", "source", "src", kR, "", D, ""},
			{h + "/s1.webp", "source", "srcset", kR, "", D, ""},
			{h + "/v.mp4", "video", "src", kR, "", D, ""},
			{h + "/poster.jpg", "video", "poster", kR, "", D, ""},
			{h + "/subs.vtt", "track", "src", kR, "", D, ""},
			{h + "/a.mp3", "audio", "src", kR, "", D, ""},
			{h + "/e.swf", "embed", "src", kR, "", D, ""},
			{h + "/frame.html", "iframe", "src", kL, "", D, ""},
			{h + "/fr.html", "frame", "src", kL, "", D, ""},
			{h + "/btn.png", "input", "src", kR, "", D, ""}}},
		{"object applet", `<object data="/o.pdf" codebase="/cb/" archive="/a1.jar /a2.jar"><param name=movie value="/movie.swf"></object>
			<applet codebase="/acb/" archive="x.jar, /y.jar"></applet>`, []want{
			{h + "/o.pdf", "object", "data", kR, "", D, ""},
			{h + "/cb/", "object", "codebase", kR, "", D, ""},
			{h + "/a1.jar", "object", "archive", kR, "", D, ""},
			{h + "/a2.jar", "object", "archive", kR, "", D, ""},
			{h + "/movie.swf", "param", "value", kL, "", I, ""},
			{h + "/acb/", "applet", "codebase", kR, "", D, ""},
			{h + "/dir/x.jar", "applet", "archive", kR, "", D, ""},
			{h + "/y.jar", "applet", "archive", kR, "", D, ""}}},
		{"cite", `<blockquote cite="/c1"></blockquote><q cite="/c2"></q><del cite="/c3"></del><ins cite="/c4"></ins>`, []want{
			{h + "/c1", "blockquote", "cite", kL, "", D, ""}, {h + "/c2", "q", "cite", kL, "", D, ""},
			{h + "/c3", "del", "cite", kL, "", D, ""}, {h + "/c4", "ins", "cite", kL, "", D, ""}}},
		{"background manifest", `<html manifest="/cache.appcache"><body background="/bg.png"><table background="/t.png"><tr><td background="/td.png"></td></tr></table>`, []want{
			{h + "/cache.appcache", "html", "manifest", kM, "", D, ""},
			{h + "/bg.png", "body", "background", kR, "", D, ""},
			{h + "/t.png", "table", "background", kR, "", D, ""},
			{h + "/td.png", "td", "background", kR, "", D, ""}}},
		{"svg", `<svg><a xlink:href="/svg-a"><image href="/img.svg" xlink:href="/img2.svg"/></a><use href="/sprite.svg#icon"/><use xlink:href="#local"/><script href="/svg.js"/></svg>`, []want{
			{h + "/svg-a", "a", "xlink:href", kL, "", D, ""},
			{h + "/img.svg", "image", "href", kR, "", D, ""},
			{h + "/img2.svg", "image", "xlink:href", kR, "", D, ""},
			{h + "/sprite.svg", "use", "href", kR, "", D, ""},
			{h + "/svg.js", "script", "href", kS, "", D, ""}}},
		{"data attributes", `<div data-href="/dh" data-url="du.html" data-src="/ds.png" data-link="/dl" data-action="/da" data-target-url="/dt"
			data-srcset="/l1.png 1x, /l2.png 2x"></div><span data-action="click->ctrl#go" data-url="word"></span>`, []want{
			{h + "/dh", "div", "data-href", kL, "", D, ""},
			{h + "/dir/du.html", "div", "data-url", kL, "", D, ""},
			{h + "/ds.png", "div", "data-src", kR, "", D, ""},
			{h + "/dl", "div", "data-link", kL, "", D, ""},
			{h + "/da", "div", "data-action", kL, "", D, ""},
			{h + "/dt", "div", "data-target-url", kL, "", D, ""},
			{h + "/l1.png", "div", "data-srcset", kR, "", D, ""},
			{h + "/l2.png", "div", "data-srcset", kR, "", D, ""}}},
		{"htmx", `<button hx-get="/h/get" hx-post="/h/post"></button><div hx-put="/h/put"></div><div hx-patch="/h/patch"></div><a hx-delete="/h/del"></a><i data-hx-post="/h/dpost"></i>`, []want{
			{h + "/h/get", "button", "hx-get", kA, "", D, ""},
			{h + "/h/post", "button", "hx-post", kA, "", D, "POST"},
			{h + "/h/put", "div", "hx-put", kA, "", D, "PUT"},
			{h + "/h/patch", "div", "hx-patch", kA, "", D, "PATCH"},
			{h + "/h/del", "a", "hx-delete", kA, "", D, "DELETE"},
			{h + "/h/dpost", "i", "data-hx-post", kA, "", D, "POST"}}},
		{"heuristic", `<div data-foo="/heur/x" route="./rel" x-nav="../up" data-abs="https://other.example/z" v="//cdn.example.net/lib.js"></div>
			<my-el href="custom.html"></my-el><option value="/en/">`, []want{
			{h + "/heur/x", "div", "data-foo", kL, "", I, ""},
			{h + "/dir/rel", "div", "route", kL, "", I, ""},
			{h + "/up", "div", "x-nav", kL, "", I, ""},
			{"https://other.example/z", "div", "data-abs", kL, "", I, ""},
			{"https://cdn.example.net/lib.js", "div", "v", kL, "", I, ""},
			{h + "/dir/custom.html", "my-el", "href", kL, "", D, ""},
			{h + "/en/", "option", "value", kL, "", I, ""}}},
		{"meta props", `<meta property="og:url" content="https://example.com/og"><meta property="OG:IMAGE" content="/og.png">
			<meta name="twitter:image" content="https://cdn.example.com/tw.png"><meta name="generator" content="https://gen.example/">
			<meta name=description content="/not a url"><meta name="twitter:image" content="just text">`, []want{
			{h + "/og", "meta", "content", kL, "", D, ""},
			{h + "/og.png", "meta", "content", kR, "", D, ""},
			{"https://cdn.example.com/tw.png", "meta", "content", kR, "", D, ""},
			{"https://gen.example/", "meta", "content", kL, "", I, ""}}},
		{"style", `<div style="background: url('/bg1.png')"></div><style>@import "/imp.css"; a{background:url(/bg2.png)} b{background:URL( "bg3.png" )}</style>`, []want{
			{h + "/bg1.png", "div", "style", kR, "", D, ""},
			{h + "/imp.css", "style", "", kR, "", D, ""},
			{h + "/bg2.png", "style", "", kR, "", D, ""},
			{h + "/dir/bg3.png", "style", "", kR, "", D, ""}}},
		{"legacy", `<isindex action="/isindex"><import implementation="/impl.htc"><iframe srcdoc="&lt;a href=&quot;/in-srcdoc&quot;&gt;x&lt;/a&gt;"></iframe>`, []want{
			{h + "/isindex", "isindex", "action", kF, "", D, ""},
			{h + "/impl.htc", "import", "implementation", kL, "", D, ""},
			{h + "/in-srcdoc", "a", "href", kL, "", D, ""}}},
		{"websocket", `<a href="wss://example.com/socket">x</a><div data-url="ws://example.com/ws"></div>`, []want{
			{"wss://example.com/socket", "a", "href", discover.KindWebSocket, "", D, ""},
			{"ws://example.com/ws", "div", "data-url", discover.KindWebSocket, "", D, ""}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := ex(t, tc.doc)
			check(t, res, tc.want...)
			if t.Failed() {
				return
			}
			switch tc.name {
			case "media src":
				if find(res, h+"/no.png", "input", "src") != nil {
					t.Error("input[type=text] src must not be extracted")
				}
				if len(res.Candidates) != len(tc.want) {
					t.Errorf("extra candidates:%s", dump(res))
				}
			case "data attributes", "meta props", "svg", "heuristic":
				if len(res.Candidates) != len(tc.want) {
					t.Errorf("want %d candidates, got:%s", len(tc.want), dump(res))
				}
			}
		})
	}
}

func TestHeuristicConservative(t *testing.T) {
	res := ex(t, `<div class="/c" id="/i" title="/t" alt="/a" aria-label="/l" data-x="/has space" data-y="//" data-z="/"
		onfoo="/x" xmlns="http://www.w3.org/1999/xhtml" xmlns:xlink="http://www.w3.org/1999/xlink" itemtype="https://schema.org/Thing"
		data-n="/123" data-t="/a/{id}" data-w="word" data-m="text/html"></div>`)
	if len(res.Candidates) != 0 {
		t.Errorf("want none, got:%s", dump(res))
	}
}

// Start tags outside the tag table are pre-screened on their raw bytes; the
// screen must not hide anything a rule would match.
func TestPrescreen(t *testing.T) {
	res := ex(t, `<DIV CLASS=x ID="root"></DIV><div class="a" DATA-URL="&#47;ent&#46;html"></div><p class=y ONCLICK="f()">t</p>
		<span HX-GET=search></span><i DATA-HX-POST=save></i><b class=z STYLE="background:URL(bg)"></b><u data-href=x&#x2e;php></u>
		<div	id=app></div><div class="icon button hidden grid" title="plain"></div><em data-x=y/></em>`)
	check(t, res,
		want{h + "/ent.html", "div", "data-url", kL, "", D, ""},
		want{h + "/dir/search", "span", "hx-get", kA, "", D, ""},
		want{h + "/dir/save", "i", "data-hx-post", kA, "", D, "POST"},
		want{h + "/dir/bg", "b", "style", kR, "", D, ""},
		want{h + "/dir/x.php", "u", "data-href", kL, "", D, ""})
	if len(res.Candidates) != 5 || !res.EmptyMount || len(res.InlineScripts) != 1 {
		t.Errorf("mount=%v scripts=%d got:%s", res.EmptyMount, len(res.InlineScripts), dump(res))
	}
	for raw, want := range map[string]bool{
		`<div class="card card--product">`: false, `<span class=a hidden>`: false, `<br class=x/>`: false,
		`<div class="icon button">`: false, `<div data-x="a/b">`: true, `<div ng-app>`: true, `<div x id=a>`: true,
		`<div class=a.b>`: true, `<x hx-get=a>`: true, `<x onclick=a>`: true, `<x a="&amp;">`: true,
	} {
		if got := mayMatter([]byte(raw)); got != want {
			t.Errorf("mayMatter(%s) = %v, want %v", raw, got, want)
		}
	}
}

func TestSrcset(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"a.png 1x, b.png 2x", []string{"a.png", "b.png"}},
		{"a.png", []string{"a.png"}},
		{"  a.png  ", []string{"a.png"}},
		{"a.png, b.png", []string{"a.png", "b.png"}},
		{"a.png,b.png 2x", []string{"a.png,b.png"}}, // no whitespace after the comma: one URL
		{"/img?w=100,h=200&f=a,b 1x, /img?w=200,h=400 2x", []string{"/img?w=100,h=200&f=a,b", "/img?w=200,h=400"}},
		{"a.png 100w,b.png 200w", []string{"a.png", "b.png"}},
		{",, a.png ,", []string{"a.png"}},
		{"a.png 1x,\n\tb.png 2x,", []string{"a.png", "b.png"}},
		{"a.png calc(1, 2)x, b.png", []string{"a.png", "b.png"}},
		{"data:image/png;base64,AAAA 1x, c.png 2x", []string{"data:image/png;base64,AAAA", "c.png"}},
		{"", nil}, {" , ,", nil},
	}
	for _, tc := range tests {
		var got []string
		for i := 0; ; {
			c, next, ok := nextSrcset([]byte(tc.in), i)
			if !ok {
				break
			}
			got = append(got, string(c))
			i = next
		}
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("srcset %q: got %q want %q", tc.in, got, tc.want)
		}
	}
	res := ex(t, `<img srcset="/img?w=100,h=200 1x, data:image/png;base64,AAAA 2x, https://cdn.example.com/b,c.png 3x">`)
	check(t, res,
		want{h + "/img?w=100,h=200", "img", "srcset", kR, "", D, ""},
		want{"https://cdn.example.com/b,c.png", "img", "srcset", kR, "", D, ""})
	if len(res.Candidates) != 2 {
		t.Errorf("want 2, got:%s", dump(res))
	}
}

func TestBaseHref(t *testing.T) {
	t.Run("before and after", func(t *testing.T) {
		res := ex(t, `<html><head><link rel=stylesheet href="early.css"><base href="/base/"><base href="/second/"><script src="late.js"></script></head>
			<body><a href="x.html">x</a><a href="/abs">y</a><form></form></body>`)
		check(t, res,
			want{h + "/base/early.css", "link", "href", kR, "", D, ""},
			want{h + "/base/late.js", "script", "src", kS, "", D, ""},
			want{h + "/base/x.html", "a", "href", kL, "", D, ""},
			want{h + "/abs", "a", "href", kL, "", D, ""},
			want{h + "/base/", "base", "href", kL, "", D, ""},
			// A form without action goes to the document URL, not the base URL.
			want{h + "/dir/page.html?x=1", "form", "action", kF, "", D, ""})
		if res.Forms[0].Action != h+"/dir/page.html?x=1" {
			t.Errorf("form action %q", res.Forms[0].Action)
		}
	})
	t.Run("relative and cross origin", func(t *testing.T) {
		res := ex(t, `<base href="sub/"><a href="p">p</a>`)
		check(t, res, want{h + "/dir/sub/p", "a", "href", kL, "", D, ""}, want{h + "/dir/sub/", "base", "href", kL, "", D, ""})
		res = ex(t, `<a href="p">p</a><base href="//cdn.example.org/root/">`)
		check(t, res, want{"https://cdn.example.org/root/p", "a", "href", kL, "", D, ""})
	})
	t.Run("ignored", func(t *testing.T) {
		for _, doc := range []string{
			`<base href="javascript:alert(1)"><a href="p">p</a>`,
			`<base target="_blank"><a href="p">p</a>`,
			`<base href=""><base href="/later/"><a href="p">p</a>`,
			`<noscript><base href="/ns/"></noscript><a href="p">p</a>`,
			`<!-- <base href="/c/"> --><a href="p">p</a>`,
		} {
			res := ex(t, doc)
			if find(res, h+"/dir/p", "a", "href") == nil {
				t.Errorf("%s: got:%s", doc, dump(res))
			}
		}
	})
}

func TestNoscriptAndRawText(t *testing.T) {
	res := ex(t, `<head><noscript><link rel="stylesheet" href="/ns.css"></noscript></head><body>
		<noscript>You need to enable JavaScript to run this app. <a href="/nojs">basic</a><img src="/pixel.gif"></noscript>
		<noframes><a href="/noframes">nf</a></noframes><noembed><a href="/noembed">ne</a></noembed>
		<script type="text/template"><a href="/tmpl">t</a></script>
		<textarea><a href="/in-textarea">no</a></textarea><title><a href="/in-title"></title>`)
	check(t, res,
		want{h + "/ns.css", "link", "href", kR, "", D, ""},
		want{h + "/nojs", "a", "href", kL, "", D, ""},
		want{h + "/pixel.gif", "img", "src", kR, "", D, ""},
		want{h + "/noframes", "a", "href", kL, "", D, ""},
		want{h + "/noembed", "a", "href", kL, "", D, ""},
		want{h + "/tmpl", "a", "href", kL, "", D, ""})
	if !res.NoScriptJS {
		t.Error("NoScriptJS not set")
	}
	if len(res.Candidates) != 6 {
		t.Errorf("want 6, got:%s", dump(res))
	}
	if res.Anchors != 0 {
		t.Errorf("anchors in raw text must not count, got %d", res.Anchors)
	}
	for _, s := range []string{
		`<noscript>Please enable JavaScript</noscript>`,
		`<noscript><p>This site requires JavaScript.</p></noscript>`,
		`<noscript>JavaScript is required to view this page</noscript>`,
		`<noscript><strong>We're sorry but app doesn't work properly without JavaScript enabled.</strong></noscript>`,
		`<noscript>JAVASCRIPT seems to be disabled in your browser</noscript>`,
	} {
		if !ex(t, s).NoScriptJS {
			t.Errorf("NoScriptJS not set for %s", s)
		}
	}
	for _, s := range []string{
		`<noscript><img src="https://t.example/p.gif?id=1" height=1 width=1></noscript>`,
		`<noscript><iframe src="https://www.googletagmanager.com/ns.html?id=GTM-X"></iframe></noscript>`,
		`<p>enable JavaScript</p>`,
	} {
		if ex(t, s).NoScriptJS {
			t.Errorf("NoScriptJS set for %s", s)
		}
	}
}

func TestComments(t *testing.T) {
	res := ex(t, `<!-- <a href="/old-admin">old</a> <form action="/old-form" method=post><input name=q></form> -->
		<!-- TODO: remove https://staging.example.com/api/v2/debug. Also see /internal/status?verbose=1, and/or 3 / 4 -->
		<!--[if lt IE 9]><script src="/html5shiv.js"></script><![endif]-->
		<!-- plain words only -->`)
	check(t, res,
		want{h + "/old-admin", "a", "href", kL, "comment", I, ""}, // commented out: a guess
		want{h + "/old-form", "form", "action", kF, "comment", D, "POST"},
		want{"https://staging.example.com/api/v2/debug", "#comment", "", kL, "comment", I, ""},
		want{h + "/internal/status?verbose=1", "#comment", "", kL, "comment", I, ""},
		want{h + "/html5shiv.js", "script", "src", kS, "comment", D, ""})
	for _, c := range res.Candidates {
		if c.Source != "comment" {
			t.Errorf("source %q for %s", c.Source, c.URL)
		}
		if strings.HasSuffix(c.URL, "/or") || strings.HasSuffix(c.URL, "/4") {
			t.Errorf("false positive %s", c.URL)
		}
	}
	// Source is restored after the comment.
	res = ex(t, `<!-- <a href="/c">c</a> --><a href="/live">l</a>`)
	check(t, res, want{h + "/live", "a", "href", kL, "html", D, ""})
}

func TestScripts(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		res := ex(t, `<script type="application/json">{"api":"\/api\/v1\/users","n":5,"nested":[{"u":"https:\/\/api.example.com\/v2"},"plain text","/x y"],
			"/route/as/key":{"rel":"./chunk.js","up":"../up.json","mime":"text/html","cdn":"//cdn.example.com/a.js"}}</script>
			<script type="application/ld+json; charset=utf-8">{"@id":"https://example.com/#org","logo":"https://example.com/logo.png"}</script>
			<script id="__NEXT_DATA__">{"page":"/products/[id]","buildId":"abc","assetPrefix":"/_next/static"}</script>`)
		check(t, res,
			want{h + "/api/v1/users", "script", "", kL, "json", I, ""},
			want{"https://api.example.com/v2", "script", "", kL, "json", I, ""},
			want{h + "/route/as/key", "script", "", kL, "json", I, ""},
			want{h + "/dir/chunk.js", "script", "", kL, "json", I, ""},
			want{h + "/up.json", "script", "", kL, "json", I, ""},
			want{"https://cdn.example.com/a.js", "script", "", kL, "json", I, ""},
			want{h + "/", "script", "", kL, "json", I, ""},
			want{h + "/logo.png", "script", "", kL, "json", I, ""},
			want{h + "/products/[id]", "script", "", kL, "json", I, ""},
			want{h + "/_next/static", "script", "", kL, "json", I, ""})
		if len(res.Candidates) != 10 {
			t.Errorf("want 10, got:%s", dump(res))
		}
		if len(res.InlineScripts) != 0 {
			t.Errorf("JSON must not go to InlineScripts: %q", res.InlineScripts)
		}
	})
	t.Run("broken json falls back to regexp", func(t *testing.T) {
		res := ex(t, `<script type="application/json">{"a":"\/api\/broken", "b": "https://x.example/y", oops}</script>`)
		check(t, res,
			want{h + "/api/broken", "script", "", kL, "json", I, ""},
			want{"https://x.example/y", "script", "", kL, "json", I, ""})
		if len(res.Candidates) != 2 {
			t.Errorf("want 2, got:%s", dump(res))
		}
	})
	t.Run("hydration id holding javascript", func(t *testing.T) {
		res := ex(t, `<script id="__INITIAL_STATE__">window.s = {"a":"/api/x"}</script>`)
		if len(res.Candidates) != 0 || len(res.InlineScripts) != 1 {
			t.Errorf("want JS fallback, got:%s scripts=%d", dump(res), len(res.InlineScripts))
		}
	})
	t.Run("importmap", func(t *testing.T) {
		res := ex(t, `<script type="importmap">{"imports":{"vue":"https://cdn.example.com/vue.js","app":"./app.js","bare":"lodash"},"scopes":{"/legacy/":{"vue":"/old/vue.js"}}}</script>`)
		check(t, res,
			want{"https://cdn.example.com/vue.js", "script", "importmap", kS, "json", D, ""},
			want{h + "/dir/app.js", "script", "importmap", kS, "json", D, ""},
			want{h + "/old/vue.js", "script", "importmap", kS, "json", D, ""})
		if len(res.Candidates) != 3 {
			t.Errorf("want 3, got:%s", dump(res))
		}
	})
	t.Run("inline javascript and handlers", func(t *testing.T) {
		js1, js2 := `fetch("/api/a")`, `import "/m.js"`
		res := ex(t, `<script>`+js1+`</script><script type="module">`+js2+`</script><script src="/ext.js">ignored()</script>
			<script>   </script><a href="javascript:void(doIt('%20'))" onclick="track('/t')">x</a>
			<a href=" java&#9;script:second()">y</a><body onload="init()" onboarding="true"><form action="javascript:submitIt()"></form>`)
		got := make([]string, 0, len(res.InlineScripts))
		for _, s := range res.InlineScripts {
			got = append(got, string(s))
		}
		wantS := []string{js1, js2, "void(doIt(' '))", "track('/t')", "second()", "init()", "submitIt()"}
		if strings.Join(got, "|") != strings.Join(wantS, "|") {
			t.Errorf("InlineScripts:\n got %q\nwant %q", got, wantS)
		}
		if res.ScriptBytes != len(js1)+len(js2) {
			t.Errorf("ScriptBytes = %d, want %d", res.ScriptBytes, len(js1)+len(js2))
		}
		check(t, res, want{h + "/ext.js", "script", "src", kS, "", D, ""})
		for _, c := range res.Candidates {
			if strings.Contains(c.URL, "javascript") || strings.Contains(c.URL, "/api/a") {
				t.Errorf("unexpected candidate %s", c.URL)
			}
		}
	})
}

func TestForms(t *testing.T) {
	res := ex(t, `<form id="login" action="/login" method="post" enctype="multipart/form-data">
		<input type="hidden" name="csrf" value="tok123"><input name="user"><input type="PASSWORD" name="pass">
		<input type="checkbox" name="remember" value="1" checked><input type="submit" value="no name">
		<select name="lang"><option value="en">English</option><option value="de" selected>Deutsch</option></select>
		<select name="plain"><option>First one</option><option>Second</option></select>
		<textarea name="note">hello &amp; bye</textarea>
		<button name="go" value="1" formaction="/login/sso" formmethod="get">Go</button>
		<button type="submit" name="alt" formaction="/login/alt">Alt</button>
	</form>
	<input name="outside" form="login" value="o"><input name="early" form="search">
	<form id="search"><input type="search" name="q"><input type="image" src="/go.png" name="img"></form>
	<form action="?page=2" method="DIALOG"></form><form action="#top" method="bogus"></form>
	<input name="orphan">`)
	if len(res.Forms) != 4 {
		t.Fatalf("want 4 forms, got %d: %+v", len(res.Forms), res.Forms)
	}
	f := res.Forms[0]
	if f.Action != h+"/login" || f.Method != "POST" || f.Enctype != "multipart/form-data" {
		t.Errorf("form 0: %+v", f)
	}
	wantFields := []discover.Field{
		fld("csrf", "hidden", "tok123"), fld("user", "text", ""), fld("pass", "password", ""), fld("remember", "checkbox", "1"),
		fld("lang", "select", "de"), fld("plain", "select", "First one"), fld("note", "textarea", "hello & bye"),
		fld("go", "submit", "1"), fld("alt", "submit", ""), fld("outside", "text", "o"),
	}
	if len(f.Fields) != len(wantFields) {
		t.Fatalf("fields: got %+v", f.Fields)
	}
	for i, w := range wantFields {
		if f.Fields[i] != w {
			t.Errorf("field %d: got %+v want %+v", i, f.Fields[i], w)
		}
	}
	s := res.Forms[1]
	if s.Action != h+"/dir/page.html?x=1" || s.Method != "GET" || s.Enctype != "application/x-www-form-urlencoded" {
		t.Errorf("form 1: %+v", s)
	}
	if len(s.Fields) != 3 || s.Fields[0] != fld("q", "search", "") || s.Fields[1].Name != "img" || s.Fields[2] != fld("early", "text", "") {
		t.Errorf("form 1 fields: %+v", s.Fields)
	}
	if res.Forms[2].Action != h+"/dir/page.html?page=2" || res.Forms[2].Method != "DIALOG" {
		t.Errorf("form 2: %+v", res.Forms[2])
	}
	if res.Forms[3].Action != h+"/dir/page.html?x=1" || res.Forms[3].Method != "GET" {
		t.Errorf("form 3: %+v", res.Forms[3])
	}
	check(t, res,
		want{h + "/login", "form", "action", kF, "", D, "POST"},
		want{h + "/login/sso", "button", "formaction", kF, "", D, ""},
		want{h + "/login/alt", "button", "formaction", kF, "", D, "POST"},
		want{h + "/dir/page.html?x=1", "form", "action", kF, "", D, ""},
		want{h + "/dir/page.html?page=2", "form", "action", kF, "", D, "DIALOG"},
		want{h + "/go.png", "input", "src", kR, "", D, ""})

	// Unclosed form at EOF, and a form closed implicitly by the next one.
	res = ex(t, `<form action="/a"><input name="x"><form action="/b"><input name="y">`)
	if len(res.Forms) != 2 || len(res.Forms[0].Fields) != 1 || len(res.Forms[1].Fields) != 1 || res.Forms[1].Fields[0].Name != "y" {
		t.Errorf("unclosed forms: %+v", res.Forms)
	}
}

func TestMetaRefresh(t *testing.T) {
	tests := []struct{ content, want string }{
		{"5; url=/next", h + "/next"},
		{"0;URL=/next", h + "/next"},
		{"0; url='/quoted'", h + "/quoted"},
		{`0; url="/dq" trailing`, h + "/dq"},
		{"3;/bare", h + "/bare"},
		{"3, /comma", h + "/comma"},
		{"0 /space", h + "/space"},
		{"  1.5 ;  UrL  =  https://other.example/x  ", "https://other.example/x"},
		{".5; url=rel.html", h + "/dir/rel.html"},
		{"0; url=urlish.html", h + "/dir/urlish.html"},
		{"0; url='/unterminated", h + "/unterminated"},
		{"5", ""}, {"5;", ""}, {"", ""}, {"abc; url=/x", ""}, {"5x; url=/x", ""}, {"0; url=javascript:alert(1)", ""},
	}
	for _, tc := range tests {
		res := ex(t, `<meta http-equiv="Refresh" content="`+strings.ReplaceAll(tc.content, `"`, "&quot;")+`">`)
		if tc.want == "" {
			if len(res.Candidates) != 0 {
				t.Errorf("refresh %q: want none, got:%s", tc.content, dump(res))
			}
			continue
		}
		if c := find(res, tc.want, "meta", "refresh"); c == nil || c.Kind != kL || c.Conf != D {
			t.Errorf("refresh %q: want %s, got:%s", tc.content, tc.want, dump(res))
		}
	}
}

func TestReferenceResolution(t *testing.T) {
	tests := []struct{ href, want string }{
		{"  /trim \n", h + "/trim"},
		{"/a\tb\nc\r/d", h + "/abc/d"},
		{"ht\ntps://exa\tmple.org/x", "https://example.org/x"},
		{`https:\\example.org\a\b?q=c:\d`, `https://example.org/a/b?q=c:\d`},
		{`\\cdn.example.org\x`, "https://cdn.example.org/x"},
		{`sub\file.html`, h + "/dir/sub/file.html"},
		{"HTTP://EXAMPLE.org/Path", "http://EXAMPLE.org/Path"},
		{"//proto.example.org/p", "https://proto.example.org/p"},
		{"?q=2", h + "/dir/page.html?q=2"},
		{"../up#frag", h + "/up"},
		{"/a b", h + "/a%20b"},
		{"/100%", h + "/100%25"},
		{"/ok%20x", h + "/ok%20x"},
		{"page.html#section", h + "/dir/page.html"},
		{"", ""}, {"   ", ""}, {"#", ""}, {"#top", ""}, {" #top", ""},
		{"javascript:alert(1)", ""}, {"JaVaScRiPt:alert(1)", ""}, {"data:text/plain,<a href=/x>", ""},
		{"mailto:a@example.com", ""}, {"tel:+123", ""}, {"blob:https://example.com/uuid", ""}, {"about:blank", ""},
		{"ftp://example.com/f", ""}, {"file:///etc/passwd", ""}, {"http://", ""}, {"http://[::1", ""},
		{"/ctl\x01char", ""},
		// The forms a browser reads its own way (see browserSlashes).
		{"https:relative", h + "/dir/relative"}, {"https:/rooted", h + "/rooted"},
		{"http:other-scheme.example.org/x", "http://other-scheme.example.org/x"}, {"http:///three.example.org/y", "http://three.example.org/y"},
		{"///slashes.example.org/z", "https://slashes.example.org/z"},
	}
	for _, tc := range tests {
		res, err := Extract(strings.NewReader(`<a href="`+tc.href+`">x</a>`), mustURL(t, testBase), Options{})
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if len(res.Candidates) > 0 {
			got = res.Candidates[0].URL
		}
		if got != tc.want || len(res.Candidates) > 1 {
			t.Errorf("href %q: got %q want %q (%d candidates)", tc.href, got, tc.want, len(res.Candidates))
		}
	}
}

func TestDeepNesting(t *testing.T) {
	doc := strings.Repeat("<div>", 600) + `<a href="/deep">deep</a>` + strings.Repeat("</div>", 600)
	res := ex(t, doc)
	check(t, res, want{h + "/deep", "a", "href", kL, "", D, ""})
	if res.Partial || res.Anchors != 1 || res.TextBytes != 4 {
		t.Errorf("partial=%v anchors=%d text=%d", res.Partial, res.Anchors, res.TextBytes)
	}
}

func TestLargeInlineScript(t *testing.T) {
	body := strings.Repeat("var a = 1; // filler line\n", 5<<20/26+1)
	res := ex(t, `<a href="/before">b</a><script>`+body+`</script><a href="/after">a</a>`)
	if res.Partial || len(res.InlineScripts) != 1 || len(res.InlineScripts[0]) != len(body) || res.ScriptBytes != len(body) {
		t.Fatalf("partial=%v scripts=%d bytes=%d want %d", res.Partial, len(res.InlineScripts), res.ScriptBytes, len(body))
	}
	check(t, res, want{h + "/before", "a", "href", kL, "", D, ""}, want{h + "/after", "a", "href", kL, "", D, ""})
}

func TestDuplicateSuppression(t *testing.T) {
	res := ex(t, `<a href="/x">1</a><a href="/x#a">2</a><a href="./../x">3</a><a href=" /x ">4</a>
		<img src="/x"><area href="/x"><div hx-get="/x" hx-post="/x"></div><div hx-post="/x"></div>`)
	wantN := 5 // a/href, img/src, area/href, div/hx-get, div/hx-post
	if len(res.Candidates) != wantN {
		t.Errorf("want %d, got:%s", wantN, dump(res))
	}
	if res.Anchors != 4 {
		t.Errorf("Anchors = %d, want 4 (duplicates still count)", res.Anchors)
	}
}

func TestStats(t *testing.T) {
	res := ex(t, `<html><head><title> Title </title><style>body{color:red}</style><script>var x=1;</script></head>
		<body><p>  hello  </p><a href="/1">one</a><a href="#f">two</a><a name="anchor">no</a>
		<div id="root"></div><noscript>ignored text</noscript><!-- comment text --></body></html>`)
	if want := len("Title") + len("hello") + len("one") + len("two") + len("no"); res.TextBytes != want {
		t.Errorf("TextBytes = %d, want %d", res.TextBytes, want)
	}
	if res.Anchors != 2 {
		t.Errorf("Anchors = %d, want 2", res.Anchors)
	}
	if res.ScriptBytes != len("var x=1;") {
		t.Errorf("ScriptBytes = %d", res.ScriptBytes)
	}
	if !res.EmptyMount || res.NoScriptJS || res.Partial {
		t.Errorf("EmptyMount=%v NoScriptJS=%v Partial=%v", res.EmptyMount, res.NoScriptJS, res.Partial)
	}
	for _, tc := range []struct {
		doc  string
		want bool
	}{
		{`<div id="app"></div>`, true},
		{`<div id="__next">  ` + "\n" + ` </div>`, true},
		{`<div id="__nuxt"><!-- ssr outlet --></div>`, true},
		{`<main id="svelte"></main>`, true},
		{`<app-root></app-root>`, true},
		{`<div ng-app></div>`, true},
		{`<body ng-app="shop"><div id="other"></div></body>`, false},
		{`<div id="root"><p>server rendered</p></div>`, false},
		{`<div id="root">text</div>`, false},
		{`<div id="app"><div id="root"></div></div>`, true},
		{`<div id="root"><span></span></div>`, false},
		{`<div id="rooted"></div>`, false},
		{`<div id="root">`, false},
		{`<noscript><div id="root"></div></noscript>`, false},
	} {
		if got := ex(t, tc.doc).EmptyMount; got != tc.want {
			t.Errorf("EmptyMount(%s) = %v, want %v", tc.doc, got, tc.want)
		}
	}
}

func TestLimits(t *testing.T) {
	doc := strings.Repeat(`<a href="/p">x</a>`, 100) + `<a href="/last">x</a>`
	res, err := Extract(strings.NewReader(doc), mustURL(t, testBase), Options{MaxTokens: 30})
	if err != nil || !res.Partial {
		t.Fatalf("MaxTokens: err=%v partial=%v", err, res.Partial)
	}
	if find(res, h+"/last", "a", "href") != nil || find(res, h+"/p", "a", "href") == nil {
		t.Errorf("MaxTokens: got:%s", dump(res))
	}
	// A token larger than MaxBuf stops extraction without an error.
	doc = `<a href="/first">x</a><script>` + strings.Repeat("x", 4096) + `</script><a href="/second">y</a>`
	res, err = Extract(strings.NewReader(doc), mustURL(t, testBase), Options{MaxBuf: 1024})
	if err != nil || !res.Partial || find(res, h+"/first", "a", "href") == nil || find(res, h+"/second", "a", "href") != nil {
		t.Errorf("MaxBuf: err=%v partial=%v got:%s", err, res.Partial, dump(res))
	}
	// Nested re-tokenization is depth limited and shares the token budget.
	deep := `<a href="/d0">x</a>`
	for i := 1; i <= 6; i++ {
		deep = `<!-- ` + strings.ReplaceAll(deep, "--", "- -") + ` -->`
	}
	res = ex(t, deep)
	if res.Partial {
		t.Error("depth limit must not set Partial")
	}
	// JSON tokens count against the budget.
	big := `<script type="application/json">[` + strings.Repeat(`"/p",`, 500) + `"/end"]</script>`
	res, err = Extract(strings.NewReader(big), mustURL(t, testBase), Options{MaxTokens: 100})
	if err != nil || !res.Partial {
		t.Errorf("JSON budget: err=%v partial=%v", err, res.Partial)
	}
}

type failReader struct {
	data string
	err  error
}

func (f *failReader) Read(p []byte) (int, error) {
	if f.data == "" {
		return 0, f.err
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}

func TestReaderErrorAndNilInputs(t *testing.T) {
	boom := errors.New("boom")
	res, err := Extract(&failReader{`<a href="/ok">x</a><a href="/also`, boom}, mustURL(t, testBase), Options{})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if res == nil || !res.Partial || find(res, h+"/ok", "a", "href") == nil {
		t.Errorf("want partial result with /ok, got %+v", res)
	}
	if res, err := Extract(nil, nil, Options{}); res == nil || err != nil {
		t.Errorf("nil reader: %v %v", res, err)
	}
	res, err = Extract(strings.NewReader(`<a href="/rel">r</a><a href="https://abs.example/x">a</a><form></form>`), nil, Options{})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].URL != "https://abs.example/x" || len(res.Forms) != 1 {
		t.Errorf("nil base: %v %+v", err, res)
	}
	if res, err := Extract(&failReader{"", io.ErrUnexpectedEOF}, nil, Options{}); res == nil || err == nil {
		t.Errorf("immediate error: %v %v", res, err)
	}
}

func TestMalformed(t *testing.T) {
	for _, doc := range []string{
		"", "<", "<a", "<a href", `<a href="`, `<a href="/x`, "</", "<!--", "<!-- <a href='/x'", "<script>", "<script>var a",
		"<noscript><noscript><a href=/x>", "<select><option>", "<textarea name=x>", "<form><select name=s><option selected>",
		"<meta http-equiv=refresh content>", "<base>", "<base href>", "\x00<a\x00 href=\x00/x>", "<a href=/x/>",
		`<img srcset=",,,">`, `<script type=importmap>[1,2]</script>`, `<script type="application/json"></script>`,
		`<script type="application/json">"/just/a/string"</script>`, `<option value=x>`, `</select></form></textarea>`,
	} {
		res, err := Extract(strings.NewReader(doc), mustURL(t, testBase), Options{})
		if res == nil || err != nil {
			t.Errorf("%q: res=%v err=%v", doc, res, err)
		}
	}
}

func TestCrawlMazeGaps(t *testing.T) {
	base, _ := url.Parse("https://example.com/dir/page.html")
	doc := `<!DOCTYPE html SYSTEM "/dtd/private.found">
<meta http-equiv="Content-Security-Policy" content="script-src 'self' https://cdn.example.net; report-uri /csp/report.found">
<meta name="copyright" content="<img src='/meta/markup.found'>">
<img src="data:image/svg+xml,<svg%20xmlns='http://www.w3.org/2000/svg'><image%20xlink:hr%65f='/data/svg.found'></image></svg>">
<p>See ../up/dotdot.found and ./here/dot.found, or /files/report.pdf. Full: https://example.com/text/url.found.</p>
<p>Not paths: 1/2 cup, and/or, w/o.</p>`
	res, err := Extract(strings.NewReader(doc), base, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, c := range res.Candidates {
		got[c.URL] = true
	}
	for _, want := range []string{
		"https://example.com/dtd/private.found",
		"https://example.com/csp/report.found",
		"https://cdn.example.net",
		"https://example.com/meta/markup.found",
		"https://example.com/data/svg.found",
		"https://example.com/up/dotdot.found",
		"https://example.com/dir/here/dot.found",
		"https://example.com/files/report.pdf",
		"https://example.com/text/url.found",
	} {
		if !got[want] {
			t.Errorf("missing %s", want)
		}
	}
	for u := range got {
		if strings.Contains(u, "cup") || strings.HasSuffix(u, "/or") || strings.HasSuffix(u, "/o") {
			t.Errorf("false positive from prose: %s", u)
		}
	}

	// A root-relative path in text is also tried under the <base> path.
	res, _ = Extract(strings.NewReader(`<base href="/docs/guide"><p>Download /manual.pdf now</p>`), base, Options{})
	got = map[string]bool{}
	for _, c := range res.Candidates {
		got[c.URL] = true
	}
	if !got["https://example.com/manual.pdf"] || !got["https://example.com/docs/guide/manual.pdf"] {
		t.Errorf("base-joined text path: %v", got)
	}
}

// Markup inside an attribute value (an SVG image written as a data: URL) is
// read by a nested pass. That pass must not disturb the attributes of the
// tag being read: it once did, and the page was lost to a panic.
func TestMarkupInsideAnAttributeValue(t *testing.T) {
	doc := `<html><body>
<img src="data:image/svg+xml,<svg xmlns='http://www.w3.org/2000/svg' width='200' height='60'><rect width='200' fill='%233a7bd5'/><text x='100' y='38'>Click</text></svg>" usemap="#m" width="200" height="60" alt="x">
<map name="m"><area shape="rect" coords="0,0,200,60" href="/reached/by/the/map" alt="a"></map>
<a href="/after">after</a></body></html>`
	res := ex(t, doc)
	if find(res, h+"/reached/by/the/map", "area", "href") == nil || find(res, h+"/after", "a", "href") == nil {
		t.Errorf("got:%s", dump(res))
	}
}

func TestCodeAndJSONInAttributes(t *testing.T) {
	doc := `<div x-data="{rows:[]}" x-init="fetch('/api/alpine-x').then(r => r.json())"></div>
<button @click="load('/api/vue-click')">x</button>
<div data-props="{&quot;api&quot;:{&quot;list&quot;:&quot;/api/from-json-attr&quot;}}"></div>
<astro-island props="{&quot;endpoint&quot;:[0,&quot;/api/astro-prop&quot;]}"></astro-island>
<div x-text="'not code /nope'"></div>`
	res := ex(t, doc)
	var all strings.Builder
	for _, s := range res.InlineScripts {
		all.Write(s)
		all.WriteByte('\n')
	}
	for _, want := range []string{"/api/alpine-x", "/api/vue-click", "/api/from-json-attr", "/api/astro-prop"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("%s not handed to the script analysis:\n%s", want, all.String())
		}
	}
	if strings.Contains(all.String(), "/nope") {
		t.Error("an x-text expression was taken for code")
	}
}
