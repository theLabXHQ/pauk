package meta

import (
	"net/url"
	"testing"
)

func TestSitemapNewestFirst(t *testing.T) {
	base, _ := url.Parse("https://a.test/")
	body := []byte(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:image="http://www.google.com/schemas/sitemap-image/1.1">
<url><loc>https://a.test/old</loc><lastmod>2019-03-01</lastmod></url>
<url><lastmod>2026-11-20</lastmod><loc>https://a.test/new</loc><image:image><image:loc>https://cdn.test/x.png</image:loc></image:image></url>
<url><loc>https://a.test/undated</loc></url>
<url><loc>https://a.test/mid</loc><lastmod>2024-06-01T10:00:00Z</lastmod></url>
</urlset>`)
	var got []string
	for _, c := range Sitemap(body, base, 100) {
		got = append(got, c.URL)
	}
	want := []string{"https://a.test/new", "https://a.test/mid", "https://a.test/old", "https://cdn.test/x.png", "https://a.test/undated"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	// All alike: the order is left alone.
	same := []byte(`<urlset><url><loc>https://a.test/b</loc><lastmod>2026-01-01</lastmod></url><url><loc>https://a.test/a</loc><lastmod>2026-01-01</lastmod></url></urlset>`)
	if cs := Sitemap(same, base, 10); cs[0].URL != "https://a.test/b" {
		t.Errorf("equal dates reordered: %v", cs)
	}
}
