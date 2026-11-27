package htmlx

import (
	"bytes"
	"net/url"
	"strings"
	"testing"
)

func FuzzExtract(f *testing.F) {
	seeds := []string{
		``,
		`<html><head><base href="/b/"><link rel=stylesheet href=s.css></head><body><a href="x" ping="/p q">t</a></body></html>`,
		`<img src=a.png srcset="a.png 1x, b,c.png 2x, d.png calc(1,2)w"><picture><source srcset=",x ,y"></picture>`,
		`<form action=/f method=post enctype=multipart/form-data><input name=a value=b><select name=s><option selected>v</option></select><textarea name=t>x</textarea><button formaction=/g>`,
		`<noscript>Please enable JavaScript <a href=/n>n</a><noscript><!-- <a href=/c> --></noscript>`,
		`<!-- <a href="/old">x</a> https://c.example/p /root/rel?x=1 <!-- nested -->`,
		`<script type="application/json">{"a":"\/api\/v1","b":["https:\/\/x.example\/y",{"c":"./d"}]}</script>`,
		`<script type=importmap>{"imports":{"a":"/a.js"},"scopes":{"/s/":{"b":"./b.js"}}}</script>`,
		`<script id=__NEXT_DATA__>{"page":"/p"}</script><script>var x = "</scr" + "ipt>";</script>`,
		`<meta http-equiv=refresh content="0; url='/r'"><meta property=og:image content=/i.png>`,
		`<a href="java&#10;script:alert(1)" onclick="f()">x</a><a href="https:\\h\p?q=\x">y</a><a href="%zz/%">z</a>`,
		`<div id=root></div><app-root></app-root><div hx-post=/h data-url=u.html data-foo=/heur style="background:url(/bg.png)">`,
		`<svg><a xlink:href=/s><image href=/i /><use href=/u#x /></svg><iframe srcdoc="<a href=/sd>x</a>"></iframe>`,
		`<script type=text/template><a href=/t><script type=text/template><a href=/t2></script>`,
		strings.Repeat("<div>", 50) + `<a href=//h.example/x>` + strings.Repeat("</div>", 50),
		"<a href=\"ws://h.example/s\">\x00\xff\xfe<plaintext><a href=/never>",
		`<base href="http://[::1]:99999/"><a href="x">`, `<base href="//"><a href=":x">`, `<base href="?"><a href="//">`,
	}
	for _, s := range seeds {
		f.Add([]byte(s), "https://example.com/dir/page?x=1")
	}
	f.Add([]byte(`<a href="rel">x</a><form></form>`), "")
	f.Add([]byte(`<a href="rel">x</a>`), "mailto:a@b.example")
	f.Fuzz(func(t *testing.T, data []byte, base string) {
		b, err := url.Parse(base)
		if err != nil {
			b = nil
		}
		res, err := Extract(bytes.NewReader(data), b, Options{MaxTokens: 50_000, MaxBuf: 1 << 20})
		if res == nil {
			t.Fatal("nil result")
		}
		if err != nil {
			t.Fatalf("unexpected error from an in-memory reader: %v", err)
		}
		type key struct{ url, tag, attr, method string }
		seen := map[key]bool{}
		for _, c := range res.Candidates {
			u, err := url.Parse(c.URL)
			if err != nil {
				t.Fatalf("candidate %q does not parse: %v", c.URL, err)
			}
			switch u.Scheme {
			case "http", "https", "ws", "wss":
			default:
				t.Fatalf("candidate %q has scheme %q", c.URL, u.Scheme)
			}
			if u.Host == "" || u.Fragment != "" || strings.Contains(c.URL, "#") {
				t.Fatalf("candidate %q: empty host or fragment", c.URL)
			}
			if c.Source == "" || c.Kind == "" {
				t.Fatalf("candidate %+v lacks provenance", c)
			}
			k := key{c.URL, c.Tag, c.Attr, c.Method}
			if seen[k] {
				t.Fatalf("duplicate candidate %+v", c)
			}
			seen[k] = true
		}
		for _, fm := range res.Forms {
			if fm.Method == "" || fm.Enctype == "" {
				t.Fatalf("form %+v lacks method or enctype", fm)
			}
		}
		if res.TextBytes < 0 || res.ScriptBytes < 0 || res.Anchors < 0 {
			t.Fatal("negative stats")
		}
	})
}
