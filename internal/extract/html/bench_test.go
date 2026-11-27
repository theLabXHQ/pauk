package htmlx

import (
	"bytes"
	"fmt"
	"net/url"
	"testing"
)

// syntheticPage builds a page of roughly size bytes that resembles a
// server-rendered listing: head assets, navigation, cards with images and
// links, a form, a JSON blob, an inline script, comments and a noscript.
func syntheticPage(size int) []byte {
	var b bytes.Buffer
	b.WriteString(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Synthetic catalogue</title>
<base href="/shop/"><meta property="og:image" content="https://cdn.example.com/og.png">
<link rel="stylesheet" href="/static/css/main.3f2a.css"><link rel="icon" href="/favicon.ico">
<script src="/static/js/vendor.91c0.js" defer></script><script src="/static/js/app.77aa.js" defer></script>
<script type="application/ld+json">{"@context":"https://schema.org","@type":"Store","url":"https:\/\/example.com\/shop\/","logo":"\/static\/logo.png"}</script>
</head><body class="page page--listing"><nav class="nav">`)
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, `<a class="nav__item" href="/category/%d">Category %d</a>`, i, i)
	}
	b.WriteString(`</nav><form action="/search" method="get"><input type="search" name="q" placeholder="Search"><input type="hidden" name="src" value="hdr"><button type="submit">Go</button></form><main>`)
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, `<article class="card card--product" data-id="%d" data-url="/product/%d">
<a href="/product/%d" class="card__link"><img class="card__img" loading="lazy" src="/img/p/%d.jpg" srcset="/img/p/%d.jpg?w=320,q=80 320w, /img/p/%d.jpg?w=640,q=80 640w" alt="Product %d"></a>
<h3 class="card__title"><a href="/product/%d">Product number %d with a reasonably long name</a></h3>
<p class="card__text">Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor incididunt ut labore.</p>
<span class="price" style="color:#333">%d.99</span><button class="btn" hx-post="/cart/add/%d" onclick="track('add', %d)">Add</button>
</article>`, i, i, i, i, i, i, i, i, i, i%500, i, i)
		if i%25 == 0 {
			fmt.Fprintf(&b, `<!-- <a href="/legacy/product.php?id=%d">old</a> see https://staging.example.com/p/%d -->`, i, i)
		}
	}
	b.WriteString(`</main><noscript>Please enable JavaScript. <a href="/basic">Basic version</a></noscript>
<script>window.__cfg = {api: "/api/v1", cdn: "https://cdn.example.com"};</script></body></html>`)
	return b.Bytes()
}

func BenchmarkExtract(b *testing.B) {
	page := syntheticPage(200 << 10)
	base, _ := url.Parse("https://example.com/shop/list?page=1")
	res, err := Extract(bytes.NewReader(page), base, Options{})
	if err != nil || res.Partial {
		b.Fatalf("err=%v partial=%v", err, res.Partial)
	}
	b.Logf("page=%d bytes candidates=%d forms=%d inline=%d", len(page), len(res.Candidates), len(res.Forms), len(res.InlineScripts))
	b.SetBytes(int64(len(page)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := Extract(bytes.NewReader(page), base, Options{}); err != nil {
			b.Fatal(err)
		}
	}
}
