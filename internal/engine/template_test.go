package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/theLabXHQ/pauk/internal/output"
)

// templateSite serves 300 look-alike /item/N pages that only link to each
// other, and 60 /doc/N pages that each lead to a page of their own.
func templateSite() http.Handler {
	layout := func(body string) string {
		return `<html><head><title>t</title></head><body><nav><ul><li><a href="/">home</a></li><li><a href="/item/1">items</a></li>` +
			`<li><a href="/doc/1">docs</a></li></ul></nav><main><div><section><h1>h</h1><p>a</p><p>b</p><table><tr><td>1</td><td>2</td></tr>` +
			`<tr><td>3</td><td>4</td></tr></table>` + body + `</section></div></main><footer><p>f</p><span>s</span></footer></body></html>`
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, layout(""))
	})
	mux.HandleFunc("/item/", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/item/"))
		if err != nil || n < 1 || n > 300 {
			http.NotFound(w, r)
			return
		}
		var b strings.Builder
		for i := n + 1; i <= n+3 && i <= 300; i++ {
			fmt.Fprintf(&b, `<a href="/item/%d">item %d</a>`, i, i)
		}
		fmt.Fprint(w, layout(fmt.Sprintf("<p>item %d</p><div>%s</div>", n, b.String())))
	})
	mux.HandleFunc("/doc/", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/doc/"))
		if err != nil || n < 1 || n > 60 {
			http.NotFound(w, r)
			return
		}
		next := ""
		if n < 60 {
			next = fmt.Sprintf(`<a href="/doc/%d">next</a>`, n+1)
		}
		fmt.Fprint(w, layout(fmt.Sprintf(`<p>doc %d</p>%s<a href="/attachment/file-%c%d.html">file</a>`, n, next, 'a'+rune(n%26), n)))
	})
	mux.HandleFunc("/attachment/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html><body><p>attachment</p></body></html>")
	})
	return mux
}

func TestVerifiedTemplateIsCappedOnlyWhenAsked(t *testing.T) {
	srv := httptest.NewServer(templateSite())
	defer srv.Close()
	count := func(recs []output.Record) (items, docs, files, sampled, near int) {
		for _, r := range recs {
			p := strings.TrimPrefix(r.URL, srv.URL)
			switch {
			case r.Disposition == output.TemplateSampled:
				sampled++
				// /item/{int} and, since directories of alike names are
				// learned as templates too, /attachment/{slug}.html.
				if !strings.HasPrefix(p, "/item/") && !strings.HasPrefix(p, "/attachment/") {
					t.Errorf("%s was sampled away; only the uniform templates may be", p)
				}
				if !r.Printable() {
					t.Errorf("%s is not listed although the site links to it", p)
				}
			case r.Disposition != output.Fetched || r.Status != 200:
			case strings.HasPrefix(p, "/item/"):
				items++
				if r.NearDuplicate {
					near++
				}
			case strings.HasPrefix(p, "/doc/"):
				docs++
			case strings.HasPrefix(p, "/attachment/"):
				files++
			}
		}
		return
	}
	mod := func(cap int) func(*Config) {
		return func(c *Config) {
			c.MaxDepth = 400
			c.KnownFiles = false
			c.Soft404 = false
			c.Concurrency = 4
			c.TemplateCap = cap
		}
	}

	recs, _ := crawl(t, srv.URL, mod(0))
	items, docs, files, sampled, near := count(recs)
	if items != 300 || docs != 60 || files != 60 || sampled != 0 {
		t.Errorf("without a cap: %d items, %d docs, %d files, %d sampled; want 300, 60, 60, 0", items, docs, files, sampled)
	}
	if near < 250 {
		t.Errorf("only %d of 300 look-alike pages were marked near-duplicate", near)
	}

	recs, sum := crawl(t, srv.URL, mod(40))
	items, docs, files, sampled, _ = count(recs)
	if docs != 60 || files < 40 {
		t.Errorf("with a cap: %d docs and %d files, want 60 and at least 40: a template whose pages lead somewhere must not be capped", docs, files)
	}
	if items < 20 || items > 60 {
		t.Errorf("with a cap of 40: %d items fetched", items)
	}
	if sampled == 0 {
		t.Error("no member was reported as sampled")
	}
	if sum.Requests > 200 {
		t.Errorf("%d requests with the cap; the cap saved nothing", sum.Requests)
	}
}

func TestGETFormsAreSubmittedOnlyWhenAsked(t *testing.T) {
	var posts, searches int
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<html><body>
<form action="/search"><input name="q"><input type="hidden" name="lang" value="en"><select name="sort"><option value="new">n</option></select><input type="submit" name="go" value="Go"></form>
<form action="/subscribe" method="post"><input name="email" type="email"><input type="submit"></form>
</body></html>`)
	})
	mux.HandleFunc("/search", func(w http.ResponseWriter, r *http.Request) {
		// The bare action URL is an ordinary link and is fetched either way.
		if r.URL.Query().Get("q") == "" || r.URL.Query().Get("lang") != "en" || r.URL.Query().Get("sort") != "new" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		searches++
		fmt.Fprint(w, `<html><body><a href="/results/only-via-search.html">r</a></body></html>`)
	})
	mux.HandleFunc("/results/only-via-search.html", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html><body>r</body></html>") })
	mux.HandleFunc("/subscribe", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet { // its URL may be asked for with GET; the form itself must not be sent
			posts++
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	found := func(recs []output.Record) bool {
		for _, r := range recs {
			if strings.HasSuffix(r.URL, "/results/only-via-search.html") && r.Status == 200 {
				return true
			}
		}
		return false
	}
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Concurrency = 1 })
	if found(recs) || searches != 0 {
		t.Errorf("a form was submitted by default (%d requests)", searches)
	}
	recs, _ = crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.Concurrency = 1; c.SubmitGET = true })
	if !found(recs) {
		t.Error("the page behind the GET form was not reached")
	}
	if searches != 1 {
		t.Errorf("the GET form was requested %d times, want 1", searches)
	}
	if posts != 0 {
		t.Errorf("a POST form was submitted %d times", posts)
	}
}

// A directory of many differently named, alike pages is learned as one
// {slug} template: it is reported, and --template-cap samples it.
func TestSlugTemplateIsLearned(t *testing.T) {
	const posts = 300
	var hits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			var b strings.Builder
			for i := 0; i < posts; i++ {
				fmt.Fprintf(&b, `<a href="/blog/%s-post-%s">p</a>`, words[i%len(words)], words[(i/len(words))%len(words)]+fmt.Sprint(i))
			}
			fmt.Fprint(w, htmlPage(b.String()+`<a href="/about-us">about</a>`))
		case strings.HasPrefix(r.URL.Path, "/blog/") && strings.Contains(r.URL.Path, "-post-"):
			hits.Add(1)
			fmt.Fprint(w, htmlPage("<article><h1>"+r.URL.Path+"</h1><p>text</p></article>"))
		case r.URL.Path == "/about-us":
			fmt.Fprint(w, htmlPage("<p>about</p>"))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	recs, _ := crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false; c.TemplateCap = 40; c.Concurrency = 2 })
	learned, sampled := false, 0
	for _, r := range recs {
		if r.Disposition == output.Template && r.URL == srv.URL+"/blog/{slug}" && r.Source == "learned" {
			learned = true
		}
		if r.Disposition == output.TemplateSampled {
			sampled++
		}
	}
	if !learned {
		t.Error("the /blog/{slug} template was not reported")
	}
	if n := hits.Load(); n > 150 || sampled == 0 {
		t.Errorf("%d of %d posts fetched with a cap of 40, %d sampled out", n, posts, sampled)
	}
	// Without the cap every post is fetched: learning a template changes
	// nothing by itself.
	hits.Store(0)
	crawl(t, srv.URL, func(c *Config) { c.KnownFiles = false })
	if n := hits.Load(); n < posts {
		t.Errorf("without a cap %d of %d posts were fetched", n, posts)
	}
}

var words = []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliet", "kilo", "lima"}
