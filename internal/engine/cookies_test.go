package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestParseCookiesTxt(t *testing.T) {
	in := "# Netscape HTTP Cookie File\n\n.shop.test\tTRUE\t/\tTRUE\t0\tsess\tabc\n#HttpOnly_app.test\tFALSE\t/x\tFALSE\t1\tid\t\n"
	cs, err := ParseCookiesTxt(strings.NewReader(in))
	if err != nil || len(cs) != 2 {
		t.Fatalf("got %v %v", cs, err)
	}
	if c := cs[0]; c.Domain != "shop.test" || !c.Subdomains || !c.Secure || c.Name != "sess" || c.Value != "abc" || !c.Expires.IsZero() {
		t.Errorf("first: %+v", c)
	}
	if c := cs[1]; c.Domain != "app.test" || c.Subdomains || c.Path != "/x" || c.Name != "id" || c.Expires.IsZero() {
		t.Errorf("second: %+v", c)
	}
	if _, err := ParseCookiesTxt(strings.NewReader("a\tb\n")); err == nil {
		t.Error("a malformed line was accepted")
	}
}

// A session from a browser export opens the signed-in part of a site; the
// export's cookies for other hosts are not sent, and the session value is
// not printed.
func TestImportedCookiesOpenTheSession(t *testing.T) {
	const sess = "s3ss10n-value-0123456789"
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Cookie"))
		mu.Unlock()
		in := false
		if c, err := r.Cookie("sess"); err == nil && c.Value == sess {
			in = true
		}
		switch r.URL.Path {
		case "/":
			if in {
				fmt.Fprint(w, htmlPage(`<a href="/account/orders">orders</a>`))
			} else {
				fmt.Fprint(w, htmlPage(`<a href="/login">sign in</a>`))
			}
		case "/account/orders":
			if !in {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, htmlPage("orders "+sess))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	recs, _ := crawl(t, srv.URL+"/", func(c *Config) {
		c.KnownFiles, c.Soft404 = false, false
		c.Cookies = []ImportCookie{
			{Domain: u.Hostname(), Path: "/", Name: "sess", Value: sess},
			{Domain: "elsewhere.test", Path: "/", Name: "other", Value: "do-not-send-this-value"},
		}
	})
	ok := false
	for _, r := range recs {
		if strings.HasSuffix(r.URL, "/account/orders") && r.Status == 200 {
			ok = true
		}
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), sess) {
			t.Errorf("the session value was printed: %s", b)
		}
	}
	if !ok {
		t.Error("the signed-in page was not reached with the imported session")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, c := range seen {
		if strings.Contains(c, "other=") {
			t.Errorf("a cookie of another host was sent: %s", c)
		}
	}
}
