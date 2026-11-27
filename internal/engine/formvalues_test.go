package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/theLabXHQ/pauk/internal/discover"
)

func TestFieldValue(t *testing.T) {
	user := map[string]string{"email": "me@lab.test", "q": "shoes", "csrf": "x"}
	for _, c := range []struct {
		f    discover.Field
		want string
		ok   bool
	}{
		{discover.Field{Name: "q", Type: "search"}, "shoes", true},
		{discover.Field{Name: "user_email", Type: "email"}, "me@lab.test", true},
		{discover.Field{Name: "csrf_token", Type: "hidden", Value: "abc"}, "abc", true}, // contained name: hidden keeps its own
		{discover.Field{Name: "csrf", Type: "hidden", Value: "abc"}, "x", true},         // exact name wins
		{discover.Field{Name: "qty", Type: "number", Min: "5", Max: "9"}, "5", true},
		{discover.Field{Name: "neg", Type: "number", Max: "-3"}, "-3", true},
		{discover.Field{Name: "from", Type: "date", Min: "2024-02-01"}, "2024-02-01", true},
		{discover.Field{Name: "zip", Type: "text", MaxLen: 2}, "te", true},
		{discover.Field{Name: "name", Type: "text"}, "test", true},
		{discover.Field{Name: "pw", Type: "password"}, "", false},
	} {
		got, ok := fieldValue(c.f, user)
		if got != c.want || ok != c.ok {
			t.Errorf("%+v: got %q %v, want %q %v", c.f, got, ok, c.want, c.ok)
		}
	}
}

// A search form that answers results only for a real term: the user's
// value for the field reaches the result page, which links further.
func TestFormValuesReachResults(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.Path] = true
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage(`<form action="/search"><input name="query" type="search" maxlength="20"><input type="number" name="page" min="1"></form>`))
		case "/search":
			if r.URL.Query().Get("query") == "boots" {
				fmt.Fprint(w, htmlPage(`<a href="/product/77">p</a>`))
			} else {
				fmt.Fprint(w, htmlPage("no results"))
			}
		case "/product/77":
			fmt.Fprint(w, htmlPage("boot"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL+"/", func(c *Config) {
		c.KnownFiles, c.Soft404 = false, false
		c.SubmitGET = true
		c.FormValues = map[string]string{"query": "boots"}
	})
	mu.Lock()
	defer mu.Unlock()
	if !asked["/product/77"] {
		t.Errorf("the result behind the user's search term was not reached: %v", asked)
	}
}

func TestNameWords(t *testing.T) {
	for in, want := range map[string]string{"billing[userEmail]": "billing_user_email", "user-email": "user_email", "qty": "qty", "Q": "q", "a__b": "a_b"} {
		if got := nameWords(in); got != want {
			t.Errorf("nameWords(%q) = %q, want %q", in, got, want)
		}
	}
}

// RFC 9727: with --api-docs the host's API catalogue is read, and the API
// description it names is fetched.
func TestAPICatalog(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.Path] = true
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, htmlPage("home"))
		case "/.well-known/api-catalog":
			w.Header().Set("Content-Type", "application/linkset+json")
			fmt.Fprint(w, `{"linkset":[{"anchor":"https://api.example/v7","service-desc":[{"href":"/specs/orders-v7.json","type":"application/json"}],"service-doc":[{"href":"/manuals/orders"}]}]}`)
		case "/specs/orders-v7.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"openapi":"3.0.0","info":{"title":"o","version":"1"},"paths":{"/v7/orders/{id}":{"get":{}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	crawl(t, srv.URL+"/", func(c *Config) { c.APIDocs = true })
	mu.Lock()
	defer mu.Unlock()
	if !asked["/specs/orders-v7.json"] || !asked["/manuals/orders"] {
		t.Errorf("the catalogue's links were not followed: %v", asked)
	}
}
