package htmlx

import (
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// Differential test: the tokenizer-based extractor against a DOM built by
// html.Parse. The DOM side collects the URL attributes the HTML standard
// defines (domAttrs, plus meta refresh) from the tree a browser would build;
// every such reference must also come out of Extract. What Extract finds
// beyond that (raw text, comments, heuristics, elements the tree builder
// drops) is logged, not judged.
//
// The two sides share the x/net/html tokenizer, so this does not test
// tokenization; it tests everything the extractor does without a tree:
// raw-text handling, foreign content, implied and dropped elements, base
// URL selection and reference clean-up.

const diffDocURL = "http://example.test/dir/page.html?q=1"

// domAttrs lists, per attribute, the elements on which it holds a URL.
var domAttrs = map[string][]string{
	"href":       {"a", "area", "link", "base", "image", "use"},
	"src":        {"img", "script", "iframe", "frame", "embed", "source", "track", "audio", "video", "input"},
	"action":     {"form"},
	"formaction": {"button", "input"},
	"data":       {"object"},
	"poster":     {"video"},
	"srcset":     {"img", "source"},
	"cite":       {"blockquote", "q", "del", "ins"},
	"background": {"body", "table", "td", "th"},
	"ping":       {"a", "area"},
	"manifest":   {"html"},
}

var domAttrIndex = func() map[string]bool {
	m := map[string]bool{}
	for attr, tags := range domAttrs {
		for _, tag := range tags {
			m[tag+"@"+attr] = true
		}
	}
	return m
}()

var diffRefreshRE = regexp.MustCompile(`(?is)^[\s]*[0-9.]*[\s]*[;,]?[\s]*(?:url[\s]*=[\s]*)?(.*)$`)

// domRefreshURL returns the URL part of a meta refresh content value.
func domRefreshURL(content string) string {
	m := diffRefreshRE.FindStringSubmatch(content)
	if m == nil {
		return ""
	}
	u := m[1]
	if u != "" && (u[0] == '\'' || u[0] == '"') {
		q := u[0]
		u = u[1:]
		if i := strings.IndexByte(u, q); i >= 0 {
			u = u[:i]
		}
	}
	return u
}

// domSrcset returns the URLs of a srcset value, split as the standard says:
// a candidate's URL runs to the next white space; commas end a candidate
// only at the end of the URL or after its descriptors.
func domSrcset(v string) []string {
	var out []string
	isWS := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r' }
	i := 0
	for {
		for i < len(v) && (isWS(v[i]) || v[i] == ',') {
			i++
		}
		if i >= len(v) {
			return out
		}
		start := i
		for i < len(v) && !isWS(v[i]) {
			i++
		}
		u := v[start:i]
		if trimmed := strings.TrimRight(u, ","); trimmed != u {
			u = trimmed
		} else {
			depth := 0
			for i < len(v) && (v[i] != ',' || depth > 0) {
				switch v[i] {
				case '(':
					depth++
				case ')':
					depth--
				}
				i++
			}
		}
		if u != "" {
			out = append(out, u)
		}
	}
}

// domResolve cleans and resolves one reference the way a browser would, and
// reports whether it is an http(s) URL other than a bare fragment.
func domResolve(base *url.URL, ref string) (string, bool) {
	ref = strings.TrimFunc(ref, func(r rune) bool { return r <= 0x20 })
	ref = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(ref)
	if ref == "" || ref[0] == '#' {
		return "", false
	}
	u, err := base.Parse(ref)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	u.Fragment, u.RawFragment = "", ""
	return u.String(), true
}

func domAttr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val, true // the first of duplicated attributes wins
		}
	}
	return "", false
}

// domBase returns the document base URL: the first <base href> outside
// template content in a scripting-enabled parse, resolved against the
// document URL.
func domBase(t *testing.T, doc string, docURL *url.URL) *url.URL {
	root, err := html.Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("html.Parse: %v", err)
	}
	var find func(n *html.Node) *url.URL
	find = func(n *html.Node) *url.URL {
		if n.Type == html.ElementNode && n.Namespace == "" {
			if n.Data == "template" {
				return nil
			}
			if n.Data == "base" {
				if href, ok := domAttr(n, "href"); ok {
					if u, err := docURL.Parse(strings.TrimSpace(href)); err == nil && u.Host != "" {
						return u
					}
					return docURL
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if u := find(c); u != nil {
				return u
			}
		}
		return nil
	}
	if u := find(root); u != nil {
		return u
	}
	return docURL
}

// domRefs returns resolved URL -> "tag@attr" for every URL attribute in the
// tree. The document is parsed twice, with scripting on and off, and the
// results are merged: with scripting off the content of <noscript> is part
// of the tree.
func domRefs(t *testing.T, doc string) map[string]string {
	docURL, _ := url.Parse(diffDocURL)
	base := domBase(t, doc, docURL)
	out := map[string]string{}
	add := func(ref, where string, b *url.URL) {
		if u, ok := domResolve(b, ref); ok {
			if _, dup := out[u]; !dup {
				out[u] = where
			}
		}
	}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := n.Data
			seen := map[string]bool{}
			for _, a := range n.Attr {
				if seen[a.Key] {
					continue
				}
				seen[a.Key] = true
				where := tag + "@" + a.Key
				switch {
				case !domAttrIndex[where]:
				case tag == "base":
					add(a.Val, where, docURL)
				case a.Key == "srcset":
					for _, u := range domSrcset(a.Val) {
						add(u, where, base)
					}
				case a.Key == "ping":
					for _, u := range strings.Fields(a.Val) {
						add(u, where, base)
					}
				default:
					add(a.Val, where, base)
				}
			}
			if tag == "meta" {
				if he, _ := domAttr(n, "http-equiv"); strings.EqualFold(strings.TrimSpace(he), "refresh") {
					if content, ok := domAttr(n, "content"); ok {
						add(domRefreshURL(content), "meta@refresh", base)
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	for _, scripting := range []bool{true, false} {
		root, err := html.ParseWithOptions(strings.NewReader(doc), html.ParseOptionEnableScripting(scripting))
		if err != nil {
			t.Fatalf("html.Parse: %v", err)
		}
		walk(root)
	}
	return out
}

// extractRefs returns every URL Extract reports for doc: candidates and form
// actions.
func extractRefs(t *testing.T, doc string) map[string]string {
	docURL, _ := url.Parse(diffDocURL)
	res, err := Extract(strings.NewReader(doc), docURL, Options{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	out := map[string]string{}
	for _, c := range res.Candidates {
		if _, dup := out[c.URL]; !dup {
			out[c.URL] = c.Tag + "@" + c.Attr
		}
	}
	for _, f := range res.Forms {
		if _, dup := out[f.Action]; !dup {
			out[f.Action] = "form@action"
		}
	}
	return out
}

// diffCorpus is the document set, well-formed and malformed.
var diffCorpus = []struct{ name, doc string }{
	{"basic", `<!doctype html><html><head><title>t</title><link rel="stylesheet" href="/b/s.css"><script src="/b/app.js"></script></head>
<body><a href="/b/a.html">a</a> <a href="rel.html">rel</a> <a href="../up.html">up</a> <a href="?page=2">q</a> <a href="#top">frag</a>
<img src="/b/i.png" alt=""><area href="/b/area.html"><iframe src="/b/frame.html"></iframe></body></html>`},
	{"schemes", `<a href="mailto:a@example.test">m</a><a href="javascript:void(0)">j</a><a href="tel:+1">t</a><a href="data:text/html,x">d</a>
<a href="HTTP://EXAMPLE.TEST/sc/upper">u</a><a href="//example.test/sc/protorel">p</a><a href="https://example.test:8443/sc/port">s</a>
<a href="./sc/dot">.</a><a href="/sc/a%20b?x=%41">e</a><a href="/sc/frag#part">f</a><a href="http://other.test/sc/out">o</a>`},
	{"attr-syntax", `<a href=/as/unq>1</a><a href='/as/sq'>2</a><a href = "/as/space" >3</a><a
href="/as/nl">4</a><A HREF="/as/UPPER">5</A><a/href="/as/slash">6</a><a href="/as/q1"title="x">7</a><img/src="/as/img.png"/>
<a href=/as/trailing/>8</a><a href="/as/gt>inside">9</a><a title="x>y" href="/as/after-gt">10</a></a href="/as/endtag">`},
	{"attr-values", `<a href="  /av/trim  ">1</a><a href="/av/new
line">2</a><a href="/av/tab	bed">3</a><a href="/av/amp?x=1&amp;y=2">4</a><a href="/av/raw?x=1&y=2">5</a><a href="/av/ent&#x3f;z=1">6</a>
<a href="/av/copy?a=1&copy=2">7</a><a href>8</a><a href="">9</a><img src><a href="/av/dup1" href="/av/dup2">10</a><a href="/av/ünï">11</a>`},
	{"unclosed", `<html><body><p><a href="/u/1">one<a href="/u/2">two<div><span><a href="/u/3">three<li><a href=/u/4>four<b><i><a href="/u/5">five</b></i><a href="/u/6`},
	{"adoption", `<b><a href="/aa/1"><p>x</b><i>y</a><a href="/aa/2">z</i></p><a href="/aa/3"><a href="/aa/4"><button><a href="/aa/5"><button><a href="/aa/6">`},
	{"forms-nested", `<form action="/f/outer" method="post"><input name=a><form action="/f/inner"><input type=submit formaction="/f/fa-input">
<button formaction="/f/fa-button">go</button></form><input type="image" src="/f/image.png"></form><button formaction="/f/fa-loose">x</button>`},
	{"form-in-table", `<table><form action="/ft/form"><tr><td><input type=image src="/ft/img.png" formaction="/ft/fa"></td></tr></form></table>
<form action="/ft/second"><table><tr><form action="/ft/third"><td><input name=x></td></form></tr></table></form>`},
	{"table-stray", `<table background="/ts/table.png"><a href="/ts/foster">fostered</a><tr><td background="/ts/td.png"><img src=/ts/i.png></td>
<th background=/ts/th.png>h</th><div><a href="/ts/div">d</a></div></tr><caption><a href=/ts/caption>c</a></caption>text<a href="/ts/tail">t</a></table>
<table><td><table><tr><a href="/ts/inner">i</a><td><a href="/ts/cell">c</a></table><a href="/ts/outer-cell">o</a></table>`},
	{"select", `<select><option><a href="/sel/in-option">x</a></option><img src="/sel/img.png"></select><a href="/sel/after">a</a>
<select><optgroup><option>1<select><a href="/sel/after-nested">b</a>`},
	{"template", `<template><a href="/tpl/a">x</a><img src="/tpl/i.png"><template><a href="/tpl/nested">n</a></template></template>
<table><template><tr><td><a href="/tpl/in-table">t</a></td></tr></template></table><a href="/tpl/after">y</a>`},
	{"template-base", `<template><base href="/tplbase/"></template><a href="tb/rel.html">x</a>`},
	{"noscript-head", `<html><head><noscript><link rel="stylesheet" href="/nsh/s.css"><meta http-equiv="refresh" content="0; url=/nsh/refresh"></noscript>
</head><body><a href="/nsh/body">b</a></body></html>`},
	{"noscript-body", `<body><noscript><a href="/nsb/a">x</a><img src="/nsb/pixel.gif"><iframe src="/nsb/frame"></iframe></noscript><a href="/nsb/after">y</a>`},
	{"noscript-head-breakout", `<head><noscript><a href="/nsx/a">x</a></noscript><link rel=stylesheet href="/nsx/s.css"></head><body><a href="/nsx/b">`},
	{"base", `<html><head><a href="before.html">early</a><base href="/based/dir/"></head><body><a href="rel.html">r</a>
<a href="/abs.html">a</a><a href="?q=2">q</a><img src="img/i.png"><form action="post.php"></form></body></html>`},
	{"base-second", `<base href="/first/"><base href="/ignored/"><a href="rel.html">r</a>`},
	{"base-absolute", `<base href="http://other.test/x/y.html"><a href="rel.html">r</a><a href="/root.html">a</a><link rel=stylesheet href="s.css">`},
	{"base-late", `<body><a href="l/first.html">1</a><div><base href="/late/"></div><a href="l/second.html">2</a>`},
	{"base-no-href", `<base target="_blank"><base href="/bnh/"><a href="rel.html">r</a>`},
	{"base-in-noscript", `<head><noscript><base href="/nsbase/"></noscript></head><a href="bn/rel.html">r</a>`},
	{"svg", `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><a href="/svg/a"><image href="/svg/i.png"/></a>
<use xlink:href="/svg/sprite.svg#icon"/><image xlink:href="/svg/x.png"/><a xlink:href="/svg/xa"><text>t</text></a></svg><a href="/svg/after">z</a>`},
	{"svg-title", `<svg><title><a href="/fc/title">x</a></title></svg>`},
	{"svg-desc", `<svg><desc><a href="/fc/desc">x</a><img src="/fc/desc.png"></desc></svg>`},
	{"svg-foreignobject", `<svg><foreignObject><a href="/fc/fo">x</a><form action="/fc/fo-form"></form></foreignObject></svg>`},
	{"svg-style", `<svg><style><a href="/fc/style">x</a></style></svg>`},
	{"svg-script", `<svg><script><a href="/fc/script">x</a></script></svg>`},
	{"svg-textarea", `<svg><textarea><a href="/fc/textarea">x</a></textarea></svg>`},
	{"svg-iframe", `<svg><iframe><a href="/fc/iframe">x</a></iframe></svg>`},
	{"svg-noscript", `<svg><noscript><a href="/fc/noscript">x</a></noscript></svg>`},
	{"svg-xmp", `<svg><xmp><a href="/fc/xmp">x</a></xmp></svg>`},
	{"svg-plaintext", `<svg><plaintext><a href="/fc/plaintext">x</a></plaintext></svg><a href="/fc/plaintext-after">y</a>`},
	{"svg-unclosed-title", `<svg><title>t</svg><a href="/fc/after-unclosed-title">y</a>`},
	{"svg-breakout", `<svg><g><p><a href="/bo/p">x</a></p><image href="/bo/after.png"/></g></svg><svg><b><a href="/bo/b">`},
	{"math", `<math><mi><a href="/math/mi">x</a></mi><annotation-xml encoding="text/html"><a href="/math/axml">y</a><img src="/math/i.png"></annotation-xml>
<mtext><a href="/math/mtext">z</a></mtext><a href="/math/a">w</a></math>`},
	{"math-title", `<math><title><a href="/fc/math-title">x</a></title></math>`},
	{"srcset", `<img srcset="/ss/a.png 1x, /ss/b.png 2x" src="/ss/c.png"><picture><source srcset="/ss/d.webp 100w,/ss/e.webp 200w">
<source srcset="/ss/only.avif"><img src=/ss/f.png></picture><img srcset="/ss/g.png?crop=1,2 1x, /ss/h.png?x=1,2"><img srcset="  /ss/i.png  ,/ss/j.png 3x,">`},
	{"meta-refresh", `<meta http-equiv="refresh" content="5; url=/mr/a"><meta http-equiv="Refresh" content="0;URL='/mr/b'"><meta http-equiv=REFRESH content="3, /mr/c">
<meta http-equiv="refresh" content="0; /mr/d"><meta http-equiv="refresh" content='1;url="/mr/e"'><meta http-equiv="refresh" content="2;  URL = /mr/f"><meta http-equiv="refresh" content="30">
<body><meta http-equiv="refresh" content="0;url=/mr/body">`},
	{"media", `<video src="/md/v.mp4" poster="/md/poster.jpg"><source src="/md/v.webm"><track src="/md/subs.vtt"></video><audio src="/md/a.mp3"></audio>
<embed src="/md/e.swf"><object data="/md/o.pdf"><param name="movie" value="/md/param.swf"><embed src=/md/inner.swf></object><input type="image" src="/md/btn.png">`},
	{"frameset", `<html><head></head><frameset cols="50%,50%"><frame src="/fs/a.html"><frame src=/fs/b.html><frameset><frame src="/fs/c.html"></frameset>
<noframes><a href="/fs/noframes">n</a></noframes></frameset></html>`},
	{"cite-etc", `<html manifest="/m/app.appcache"><body background="/m/bg.png"><blockquote cite="/m/bq">b</blockquote><q cite="/m/q">q</q><del cite=/m/del>d</del>
<ins cite=/m/ins>i</ins><a href="/m/a" ping="/m/ping1 /m/ping2">a</a><area href="/m/area" ping="/m/ping3">`},
	{"body-merge", `<html><head></head><body><a href="/bm/a">a</a><body background="/bm/second-body.png"><html manifest="/bm/second-html"><a href="/bm/b">b</a>`},
	{"raw-text", `<script>var s = '<a href="/raw/script">';</script><style>a{background:url(/raw/style.png)}</style><textarea><a href="/raw/textarea"></textarea>
<title><a href="/raw/title"></title><xmp><a href="/raw/xmp"></xmp><noembed><a href="/raw/noembed"></noembed><iframe src="/raw/iframe-src"><a href="/raw/iframe"></iframe><a href="/raw/real">r</a>`},
	{"comments", `<!-- <a href="/c/commented">x</a> --><a href="/c/1">1</a><!--><a href="/c/2">2</a><!---><a href="/c/3">3</a><!-- a -- b > <a href="/c/in">x</a> --><a href="/c/4">4</a>
<![CDATA[ <a href="/c/cdata">x</a> ]]><a href="/c/5">5</a><?php echo '<a href="/c/pi">'; ?><a href="/c/6">6</a><!DOCTYPE x SYSTEM "/c/doctype"><a href="/c/7">7</a><!-- unclosed <a href="/c/eof">`},
	{"unclosed-script", `<a href="/us/before">x</a><script>var a = "</scr" + "ipt>"; var b = '<a href="/us/in-script">';`},
	{"script-comment-escape", `<script><!-- <script> var x = "</script>"; <a href="/sce/inside">x</a> --></script><a href="/sce/after">y</a>`},
	{"unclosed-title", `<title>never closed <a href="/ut/a">x</a>`},
	{"unclosed-textarea", `<a href="/uta/before">b</a><textarea>never closed <a href="/uta/a">x</a>`},
	{"plaintext", `<a href="/pt/before">x</a><plaintext><a href="/pt/after">y</a></plaintext><a href="/pt/more">`},
	{"image-alias", `<image src="/alias/i.png"><svg><image href="/alias/svg.png"/></svg>`},
	{"image-alias-srcset", `<image srcset="/alias/s.png 2x">`},
	{"links", `<link rel=stylesheet href=/l/s.css><link rel="alternate" type="application/rss+xml" href="/l/feed.xml"><link rel=icon href="/l/favicon.ico">
<link rel=preload as=script href=/l/p.js><link rel="canonical" href="http://example.test/l/canon"><link rel=manifest href="/l/site.webmanifest">
<link rel="next" href="/l/page2"><link href="/l/norel"><body><link rel=stylesheet href="/l/in-body.css">`},
	{"links-hints", `<link rel="dns-prefetch" href="//hint.test"><link rel=preconnect href="https://hint2.test/">`},
	{"head-body-switch", `<head><link rel=stylesheet href="/hb/1.css"><div><a href="/hb/a">a</a></div><link rel=stylesheet href="/hb/2.css"><script src="/hb/s.js"></script></head>
</body><a href="/hb/after-body">x</a></html><a href="/hb/after-html">y</a><script src="/hb/late.js"></script>`},
	{"nesting-limits", strings.Repeat("<div><span><b>", 100) + `<a href="/deep/a">x</a>` + strings.Repeat("<table><tr><td>", 30) + `<a href="/deep/table">y</a>`},
	{"entities-in-names", `<a href="/en/1" data-x="&quot;><a href='/en/fake'>">x</a><a title='"' href="/en/2">y</a><a href="/en/3" title="</a><a href='/en/fake2'>">z</a>`},
	{"nul-and-controls", "<a href=\"/nc/a\x00b\">x</a><a\x00 href=\"/nc/tagnul\">y</a><a href=\"/nc/ff\"\x0ctitle=x>z</a><a\x0chref=\"/nc/ffsep\">w</a>"},
	{"realistic", `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><base href="http://example.test/shop/"><title>Shop</title>
<link rel="stylesheet" href="css/main.css"><link rel="icon" href="/favicon.ico"><script src="js/vendor.js" defer></script></head>
<body background="img/bg.png"><nav><ul><li><a href="./">Home</a><li><a href="products/">Products</a><li><a href="cart?step=1&amp;ref=nav">Cart</a></ul></nav>
<main><article><h1>Item</h1><picture><source srcset="img/item.webp 1x, img/item@2x.webp 2x"><img src="img/item.jpg" alt=""></picture>
<blockquote cite="reviews/1">Good</blockquote><form action="cart/add" method="post"><input type="hidden" name="id" value="7">
<button formaction="wishlist/add">Wish</button><input type="submit" value="Add"></form>
<table><tr><td><a href="products/1">One</a><td><a href="products/2">Two</a></table></article></main>
<footer><a href="/about">About</a> <a href="mailto:shop@example.test">Mail</a><iframe src="//example.test/embed/map"></iframe></footer>
<script src="js/app.js"></script></body></html>`},
}

// knownGaps lists, per corpus document, the references the DOM has and the
// extractor is known to miss. A document listed here runs as known/<name> and
// fails when its misses differ from the list in either direction, so a fixed
// gap has to be removed from the map.
//
// It is empty: the thirteen gaps this test first found (markup inside raw-text
// elements of SVG and MathML, <base> inside <template>, the href of a <base>
// that is not the document base, <image srcset>) were fixed in the extractor.
var knownGaps = map[string][]string{}

func TestDiffAgainstDOM(t *testing.T) {
	names := map[string]bool{}
	for _, c := range diffCorpus {
		if names[c.name] {
			t.Fatalf("duplicate corpus name %q", c.name)
		}
		names[c.name] = true
		want, known := knownGaps[c.name]
		name := c.name
		if known {
			name = "known/" + c.name
		}
		t.Run(name, func(t *testing.T) {
			dom, got := domRefs(t, c.doc), extractRefs(t, c.doc)
			var missing, extra []string
			for u := range dom {
				if _, ok := got[u]; !ok {
					missing = append(missing, u)
				}
			}
			for u := range got {
				if _, ok := dom[u]; !ok {
					extra = append(extra, u)
				}
			}
			sort.Strings(missing)
			sort.Strings(extra)
			t.Logf("DOM %d, extractor %d, missing %d, extra %d", len(dom), len(got), len(missing), len(extra))
			for _, u := range extra {
				t.Logf("extra   %s (%s)", u, got[u])
			}
			if !known {
				for _, u := range missing {
					t.Errorf("missing %s (%s in the DOM)", u, dom[u])
				}
				return
			}
			for _, u := range missing {
				t.Logf("known gap: missing %s (%s in the DOM)", u, dom[u])
			}
			sort.Strings(want)
			if strings.Join(missing, "\n") != strings.Join(want, "\n") {
				t.Errorf("misses differ from knownGaps[%q]:\n got  %q\n want %q", c.name, missing, want)
			}
		})
	}
	for name := range knownGaps {
		if !names[name] {
			t.Errorf("knownGaps names %q, which is not in the corpus", name)
		}
	}
}

// TestDiffReferenceSide pins the DOM-side helpers, so that a bug there does
// not hide an extractor miss.
func TestDiffReferenceSide(t *testing.T) {
	if got := strings.Join(domSrcset(" /a.png 1x, /b.png?x=1,2 2x,/c.png,, /d.png 100w ,/e.png"), " "); got != "/a.png /b.png?x=1,2 /c.png /d.png /e.png" {
		t.Errorf("domSrcset: %q", got)
	}
	for in, want := range map[string]string{
		"5; url=/a": "/a", "0;URL='/b'": "/b", "3, /c": "/c", "0; /d": "/d", `1;url="/e"`: "/e", "2;  URL = /f": "/f", "30": "", " 0 ;url=/g ": "/g ",
	} {
		if got := domRefreshURL(in); got != want {
			t.Errorf("domRefreshURL(%q) = %q, want %q", in, got, want)
		}
	}
	refs := domRefs(t, `<base href="/x/"><a href="a">1</a><noscript><img src="n.png"></noscript><div href="/not-a-url-attr"><template><a href="t">2</a></template>`)
	var got []string
	for u, where := range refs {
		got = append(got, u+" "+where)
	}
	sort.Strings(got)
	want := []string{
		"http://example.test/x/ base@href", "http://example.test/x/a a@href",
		"http://example.test/x/n.png img@src", "http://example.test/x/t a@href",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("domRefs:\n got  %q\n want %q", got, want)
	}
}
