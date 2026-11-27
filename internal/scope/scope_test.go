package scope

import (
	"net/url"
	"testing"
)

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}

func TestDecide(t *testing.T) {
	seeds := []*url.URL{mustURL("https://www.example.co.uk/")}
	cases := []struct {
		mode Mode
		u    string
		want bool
	}{
		{RegistrableDomain, "https://api.example.co.uk/x", true},
		{RegistrableDomain, "http://example.co.uk:8080/", true},
		{RegistrableDomain, "https://evilexample.co.uk/", false},
		{RegistrableDomain, "https://example.co.uk.evil.com/", false},
		{RegistrableDomain, "https://other.co.uk/", false},
		{Host, "https://www.example.co.uk:8443/x", true},
		{Host, "https://api.example.co.uk/x", false},
		{Origin, "https://www.example.co.uk/x", true},
		{Origin, "http://www.example.co.uk/x", false},
		{Origin, "https://www.example.co.uk:8443/x", false},
	}
	for _, c := range cases {
		s, err := New(c.mode, seeds, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, why := s.Decide(mustURL(c.u)); got != c.want {
			t.Errorf("%s %s = %v (%s), want %v", c.mode, c.u, got, why, c.want)
		}
	}
}

func TestIPAndSingleLabelSeeds(t *testing.T) {
	s, _ := New(RegistrableDomain, []*url.URL{mustURL("http://127.0.0.1:8080/"), mustURL("http://intranet/")}, nil, nil)
	for u, want := range map[string]bool{
		"http://127.0.0.1:9090/x": true,
		"http://127.0.0.2/":       false,
		"http://intranet/a":       true,
		"http://intranet2/a":      false,
		"http://x.intranet/a":     false,
	} {
		if got, _ := s.Decide(mustURL(u)); got != want {
			t.Errorf("%s = %v, want %v", u, got, want)
		}
	}
}

func TestIncludeExclude(t *testing.T) {
	s, err := New(Host, []*url.URL{mustURL("https://a.com/")}, []string{`^https://cdn\.b\.com/`}, []string{`/logout`})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.Decide(mustURL("https://a.com/logout")); ok {
		t.Error("exclude must win")
	}
	if ok, _ := s.Decide(mustURL("https://cdn.b.com/x.js")); !ok {
		t.Error("include must allow")
	}
	if _, err := New(Host, nil, []string{"("}, nil); err == nil {
		t.Error("bad regexp accepted")
	}
}

func TestPrefixMode(t *testing.T) {
	seed, _ := url.Parse("https://example.com/app/v2/start.html")
	s, err := New(Prefix, []*url.URL{seed}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for raw, want := range map[string]bool{
		"https://example.com/app/v2/":        true,
		"https://example.com/app/v2":         true,
		"https://example.com/app/v2/a/b?x=1": true,
		"https://example.com/app/v20/x":      false,
		"https://example.com/app/":           false,
		"https://example.com/":               false,
		"http://example.com/app/v2/a":        false,
		"https://www.example.com/app/v2/a":   false,
		"https://example.com:8443/app/v2/a":  false,
	} {
		u, _ := url.Parse(raw)
		if ok, rule := s.Decide(u); ok != want {
			t.Errorf("%s: in scope = %v (%s), want %v", raw, ok, rule, want)
		}
	}
}

func TestDotSegmentsDoNotEscapeThePrefixOrAnExclusion(t *testing.T) {
	seed, _ := url.Parse("https://example.com/app/v2/")
	s, err := New(Prefix, []*url.URL{seed}, nil, []string{`^https://example\.com/app/v2/private`})
	if err != nil {
		t.Fatal(err)
	}
	for raw, want := range map[string]bool{
		"https://example.com/app/v2/../../admin":       false,
		"https://example.com/app/v2/%2e%2e/%2E%2e/adm": false,
		"https://example.com/app/v2/x/../y":            true,
		"https://example.com/app/v2/./y":               true,
		"https://example.com/app/v2/x/../private/a":    false,
		"https://example.com/app/v2/.well-known/z":     true,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got, why := s.Decide(u); got != want {
			t.Errorf("%s: in scope %v (%s), want %v", raw, got, why, want)
		}
	}
}

// A seed that moved to another domain (301) brings that domain into scope;
// a temporary redirect there (a sign-in service) does not.
func TestWidenToAnotherDomain(t *testing.T) {
	seed, _ := url.Parse("https://www.helly-hansen.com/")
	moved, _ := url.Parse("https://www.hellyhansen.com/")
	cdn, _ := url.Parse("https://cdn.hellyhansen.com/x.js")
	s, err := New(RegistrableDomain, []*url.URL{seed}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Widen(seed, moved, false) {
		t.Error("a temporary redirect to another domain widened the scope")
	}
	if !s.Widen(seed, moved, true) {
		t.Fatal("a permanent redirect to another domain did not widen the scope")
	}
	for _, u := range []*url.URL{moved, cdn} {
		if ok, _ := s.Decide(u); !ok {
			t.Errorf("%s out of scope after the seed moved there", u)
		}
	}
	other, _ := url.Parse("https://accounts.example.com/")
	if ok, _ := s.Decide(other); ok {
		t.Error("an unrelated domain is in scope")
	}
}
