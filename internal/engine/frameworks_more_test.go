package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

func TestJunkAndNuxtTemplates(t *testing.T) {
	for u, want := range map[string]bool{
		"https://a.test/ROOT/{expr}":              true,
		"https://a.test/_nuxt/{proxyUri}?vfs={s}": true,
		"https://a.test/posts/{slug}":             false,
		"https://a.test/api/users/{id}/orders":    false,
	} {
		if junkTemplate(u) != want {
			t.Errorf("junkTemplate(%s) = %v", u, !want)
		}
	}
	e, err := New(Config{Seeds: []string{"https://a.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	e.nuxtDirs["https://a.test"] = "/_nuxt/"
	if got := e.nuxtAssetTemplate("https://a.test/builds/meta/{expr}.json"); got != "https://a.test/_nuxt/builds/meta/{expr}.json" {
		t.Errorf("nuxtAssetTemplate: %s", got)
	}
	if got := e.nuxtAssetTemplate("https://b.test/builds/meta/{expr}.json"); got != "https://b.test/builds/meta/{expr}.json" {
		t.Errorf("a host not known to be Nuxt changed: %s", got)
	}
}

// A shop's catalogue links every combination of six filters (63 sets of
// parameter names): at most facetCap sets are fetched, the rest listed.
func TestFacetCombinationsAreCapped(t *testing.T) {
	filters := []string{"color", "size", "brand", "price", "sort", "rating"}
	var mu sync.Mutex
	sets := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<a href="/catalog">c</a>`))
		case "/catalog":
			if r.URL.RawQuery != "" {
				var names []string
				for k := range r.URL.Query() {
					names = append(names, k)
				}
				sort.Strings(names)
				mu.Lock()
				sets[strings.Join(names, "&")] = true
				mu.Unlock()
			}
			var b strings.Builder
			for m := 1; m < 1<<len(filters); m++ {
				var q []string
				for i, f := range filters {
					if m&(1<<i) != 0 {
						q = append(q, f+"=1")
					}
				}
				fmt.Fprintf(&b, `<a href="/catalog?%s">f</a>`, strings.Join(q, "&"))
			}
			fmt.Fprint(w, htmlPage(r.URL.RawQuery+b.String()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) { c.KnownFiles, c.Soft404 = false, false })
	mu.Lock()
	n := len(sets)
	mu.Unlock()
	if n > facetCap {
		t.Errorf("%d sets of filter names fetched, want at most %d", n, facetCap)
	}
	listed := 0
	for _, r := range recs {
		if r.Reason == "facet-cap" && r.Printable() {
			listed++
		}
	}
	if listed == 0 {
		t.Error("the combinations past the cap were not listed")
	}
}
