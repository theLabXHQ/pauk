package render

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	htmlx "github.com/theLabXHQ/pauk/internal/extract/html"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// urlCorpus are link values as pages write them, the tidy and the odd.
var urlCorpus = []string{
	"page.html", "./page.html", "../up.html", "../../too/far.html", "/abs/path", "//other.test/x", "?q=1", "#frag", "",
	"a/b/../c", "a/./b", "/a/b/../../c", "/a//b", "/a/b/", "..", ".", "./", "../", "/..", "/./x",
	"path with space", "path%20encoded", "p%2Fq", "p%2fq", "café", "%E2%9C%93", "a?b c=d e", "a?x=%41&y=%zz", "a?x=1#f?g",
	"HTTP://EXAMPLE.TEST/Upper", "http://example.test:80/default-port", "https://example.test:443/default-port", "http://example.test:8080/p",
	"http://EXAMPLE.test./trailing-dot", "http://user:pw@example.test/with-userinfo", "http://example.test", "http://example.test?q",
	"http:relative-with-scheme", "http:/one-slash", "https:///three", "\\back\\slash", "/a\\b", "http:\\\\example.test\\x",
	" /leading-space", "/trailing-space ", "/tab\there", "/new\nline", "/a;params", "/a;p=1/b", "/a,b", "/a:b", "a:b", "/a@b", "/~user", "/a+b", "/a%2Bb",
	"/a?", "/a#", "/a?#", "/?a=1&a=2", "/?a[]=1", "/?q=a+b", "/?q=a%20b", "/x?y=http://z.test/", "/x#/route", "/x#!/route",
	"javascript:void(0)", "mailto:a@b.test", "tel:+123", "data:text/plain,hi", "about:blank", "blob:http://example.test/1",
	"http://[::1]:8080/v6", "http://127.0.0.1/v4", "http://0x7f.1/hexhost", "http://xn--bcher-kva.test/idn", "http://bücher.test/idn",
	"/%", "/%4", "/%GG", "/a%00b", "/ nbsp", "///triple", "////quad", "/a/%2e%2e/b", "/a/%2E/b", "/a/.%2e/b",
}

// urlKnownGaps are the corpus entries where PAUK and the browser are known
// to disagree, with the reason. An entry that starts to agree, or one that
// disagrees without being listed, fails the test.
var urlKnownGaps = map[string]string{
	// A lone percent sign is escaped (%25) before the request; a browser
	// sends it as written. Servers answer both alike or refuse both.
	"/%": "stray percent", "/%4": "stray percent", "/%GG": "stray percent",
	// Numeric spellings of an address are not rewritten to dotted form. The
	// scope judges the name as written, the address guard the address dialled.
	"http://0x7f.1/hexhost": "numeric host",
}

// TestURLsResolveLikeTheBrowser compares, for every corpus entry, the URL
// the browser makes of <a href=ENTRY> with the one PAUK makes of it, after
// both have gone through PAUK's canonical form (so that spelling differences
// that name the same resource do not count). An entry counts as a
// disagreement when one side has a URL and the other has none, or when the
// two canonical URLs differ.
func TestURLsResolveLikeTheBrowser(t *testing.T) {
	b := launch(t, Options{PageTime: 10 * time.Second, Decide: func(*url.URL, string, string, bool) Verdict { return Block }})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tb, done, err := b.openTab(ctx)
	if err != nil {
		t.Skipf("no tab: %v", err)
	}
	defer done()
	const base = "http://example.test/dir/sub/doc.html?bq=1"
	in, _ := json.Marshal(urlCorpus)
	var hrefs []string
	js := `(() => { const out = []; for (const r of ` + string(in) + `) { try { const u = new URL(r, ` + "`" + base + "`" + `); out.push(/^https?:$/.test(u.protocol) ? u.href : ""); } catch (e) { out.push(""); } } return out; })()`
	if err := tb.eval(ctx, js, &hrefs); err != nil || len(hrefs) != len(urlCorpus) {
		t.Fatalf("browser: %v (%d answers)", err, len(hrefs))
	}
	bu, _ := url.Parse(base)
	canon := func(raw string) string {
		if raw == "" {
			return ""
		}
		u, err := urlx.Parse(raw)
		if err != nil {
			return ""
		}
		return urlx.Canonical(u, urlx.CanonOptions{})
	}
	var bad []string
	for i, ref := range urlCorpus {
		doc := `<html><body><a href="` + strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;").Replace(ref) + `">x</a></body></html>`
		res, _ := htmlx.Extract(strings.NewReader(doc), bu, htmlx.Options{})
		ours := ""
		for _, c := range res.Candidates {
			if c.Tag == "a" && c.Attr == "href" {
				ours = c.URL
			}
		}
		want, got := canon(hrefs[i]), canon(ours)
		// A fragment-only or empty reference names the document itself; the
		// crawler has it already and reports nothing.
		if got == "" && want == canon(base) {
			continue
		}
		_, known := urlKnownGaps[ref]
		if (want != got) != known {
			bad = append(bad, strings.TrimSpace(strings.Join([]string{"ref     " + strconvQuote(ref), "browser " + want, "pauk    " + got}, "\n    ")))
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("disagreement (or a listed gap that closed):\n    %s", b)
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
