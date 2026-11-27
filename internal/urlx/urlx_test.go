package urlx

import "testing"

func TestParseAndCanonical(t *testing.T) {
	cases := []struct{ in, want string }{
		{"HTTP://EXAMPLE.com:80/a/./b/../c?b=2&a=1#frag", "http://example.com/a/c?b=2&a=1"},
		{"https://example.com:443", "https://example.com/"},
		{"https://example.com:8443/x", "https://example.com:8443/x"},
		{"http://example.com./%7Euser/%2f", "http://example.com/~user/%2F"},
		{"http://example.com/a/b/../../../c/", "http://example.com/c/"},
		{"http://example.com/a/..", "http://example.com/"},
		{"http://bücher.example/x", "http://xn--bcher-kva.example/x"},
		{"http://[::1]:8080/x", "http://[::1]:8080/x"},
	}
	for _, c := range cases {
		u, err := Parse(c.in)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.in, err)
			continue
		}
		if got := Canonical(u, CanonOptions{}); got != c.want {
			t.Errorf("Canonical(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"ftp://x/", "javascript:alert(1)", "http:///x", "mailto:a@b"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) succeeded", bad)
		}
	}
}

func TestCanonicalOptions(t *testing.T) {
	u, _ := Parse("http://e.com/a/?b=2&utm_source=x&a=1")
	got := Canonical(u, CanonOptions{SortQuery: true, DropParams: []string{"utm_source"}, IgnoreSlash: true})
	if want := "http://e.com/a?a=1&b=2"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	// The fetch URL is untouched.
	if u.String() != "http://e.com/a/?b=2&utm_source=x&a=1" {
		t.Errorf("fetch URL changed: %s", u)
	}
}

func TestTemplate(t *testing.T) {
	cases := []struct {
		in, want string
		q        bool
	}{
		{"http://e.com/users/123/posts/9f8e7d6c5b4a39281706", "/users/{int}/posts/{hash}", false},
		{"http://e.com/p/42.html", "/p/{int}.html", false},
		{"http://e.com/cal?y=2026&m=3", "/cal?m&y", true},
		{"http://e.com/a/2026-11-17/x", "/a/{date}/x", false},
		{"http://e.com/o/550e8400-e29b-41d4-a716-446655440000", "/o/{uuid}", false},
		{"http://e.com/about/", "/about/", false},
	}
	for _, c := range cases {
		u, _ := Parse(c.in)
		got, q := Template(u)
		if got != c.want || q != c.q {
			t.Errorf("Template(%q) = %q,%v want %q,%v", c.in, got, q, c.want, c.q)
		}
	}
}

func TestHasher(t *testing.T) {
	h := &Hasher{Key: [16]byte{1}}
	a := h.Sum("GET", "http://e.com/", nil)
	if a != h.Sum("", "http://e.com/", nil) {
		t.Error("empty method must equal GET")
	}
	if a == h.Sum("POST", "http://e.com/", nil) || a == h.Sum("GET", "http://e.com/x", nil) {
		t.Error("distinct identities collide")
	}
	if a == (&Hasher{Key: [16]byte{2}}).Sum("GET", "http://e.com/", nil) {
		t.Error("key has no effect")
	}
}
