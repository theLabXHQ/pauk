package report

import (
	"strings"
	"testing"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/output"
)

func TestReport(t *testing.T) {
	b := New([]string{"https://app.example.com/"})
	for _, r := range []output.Record{
		{Type: "url", URL: "https://app.example.com/", Source: "seed", Disposition: output.Fetched, Status: 200, ContentType: "text/html"},
		{Type: "url", URL: "https://app.example.com/api/users", Kind: "api", Source: "js", Tag: "fetch", Parent: "https://app.example.com/main.js",
			Disposition: output.Fetched, Status: 401, HeaderNames: []string{"Authorization"}},
		{Type: "url", URL: "https://app.example.com/api/users/", Kind: "api", Source: "js", Tag: "method-probe", Disposition: output.Fetched, Status: 401},
		{Type: "url", URL: "https://app.example.com/api/orders", Method: "POST", Kind: "api", Source: "js", Tag: "fetch",
			Disposition: output.Method, Confidence: "declared", BodyKeys: []string{"item", "qty"}},
		{Type: "url", URL: "https://app.example.com/search?q=x&page=2", Source: "html", Tag: "a", Disposition: output.Fetched, Status: 200, ContentType: "text/html"},
		{Type: "url", URL: "https://app.example.com/api/find?term=a", Kind: "api", Source: "js", Tag: "call.get", Disposition: output.Fetched, Status: 200, QueryKeys: []string{"term", "limit"}},
		{Type: "url", URL: "https://app.example.com/api/find?offset=10", Kind: "api", Source: "js", Tag: "call.get", Disposition: output.Fetched, Status: 200},
		{Type: "url", URL: "https://app.example.com/app.js.map", Kind: "sourcemap", Source: "js", Disposition: output.Fetched, Status: 200},
		{Type: "url", URL: "https://app.example.com/api-docs/favicon.png", Kind: "resource", Source: "html", Disposition: output.Asset, Confidence: "declared"},
		{Type: "url", URL: "https://api.example.com/v1/x", Disposition: output.OutOfScope},
		{Type: "url", URL: "https://cdn.other.net/lib.js", Disposition: output.OutOfScope},
		{Type: "url", URL: "https://app.example.com/items/{id}", Disposition: output.Template, Source: "js", Tag: "fetch"},
		{Type: "url", URL: "wss://app.example.com/live", Kind: "websocket", Disposition: output.WebSocket, Source: "js", Confidence: "declared"},
		{Type: "form", URL: "https://app.example.com/login", Parent: "https://app.example.com/", Form: &discover.Form{Action: "https://app.example.com/login", Method: "POST",
			Fields: []discover.Field{{Name: "user", Type: "text"}, {Name: "pass", Type: "password"}}}},
		{Type: "graphql", URL: "https://app.example.com/graphql", Tag: "query", Attr: "Me", BodyKeys: []string{"me"}},
	} {
		r := r
		b.Observe(&r)
	}
	var md strings.Builder
	if err := b.Write(&md, false, "test"); err != nil {
		t.Fatal(err)
	}
	out := md.String()
	for _, want := range []string{
		"## Endpoints found only in code (3)", "| GET | https://app.example.com/api/users | 401 | headers: Authorization |",
		"| POST | https://app.example.com/api/orders | not sent | body: item, qty |", "## URL templates (1)",
		"| GET | https://app.example.com/api/find | 200 | query: term, limit, offset |", "| limit | query |",
		"| q | query |", "| user | form |", "query Me { me }", "wss://app.example.com/live", "source map",
		"api.example.com | same domain, out of scope", "cdn.other.net | third party",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "favicon.png") {
		t.Error("a static file was listed as worth opening")
	}
	if strings.Count(out, "api/users") != 2 { // once per endpoint table, the slash variant merged
		t.Errorf("api/users appears %d times", strings.Count(out, "api/users"))
	}
	var h strings.Builder
	if err := b.Write(&h, true, "test"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.String(), "<title>Attack surface: https://app.example.com/</title>") || strings.Contains(h.String(), "<script>alert") {
		t.Error("bad HTML")
	}
}

// Strings a target controls are escaped in the HTML report: a URL or a
// parameter name cannot run script in the reader's browser.
func TestReportEscapesTargetStrings(t *testing.T) {
	b := New([]string{"https://app.example.com/"})
	for _, r := range []output.Record{
		{Type: "url", URL: `https://app.example.com/api/x?<img src=x onerror=alert(1)>=1`, Kind: "api", Source: "js", Disposition: output.Fetched, Status: 200,
			BodyKeys: []string{`"><script>alert(2)</script>`}},
		{Type: "graphql", URL: "https://app.example.com/graphql", Tag: "query", Attr: `</td><script>alert(3)</script>`},
	} {
		r := r
		b.Observe(&r)
	}
	var h strings.Builder
	if err := b.Write(&h, true, "test"); err != nil {
		t.Fatal(err)
	}
	out := h.String()
	for _, bad := range []string{"<img src=x", "<script>alert", "onerror=alert(1)>"} {
		if strings.Contains(out, bad) {
			t.Errorf("unescaped %q in the HTML report", bad)
		}
	}
	if strings.Count(out, "<script>") != 1 { // only the report's own filter script
		t.Errorf("%d <script> tags", strings.Count(out, "<script>"))
	}
}

func TestMarkdownCellIsInert(t *testing.T) {
	got := mdCell("<img src=http://a.invalid/p.png> [c](javascript:alert(1)) \x1b[42mx\x9b | *b*")
	for _, bad := range []string{"<img", "[c]", "\x1b", "\x9b", " | ", "*b*"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q survives in %q", bad, got)
		}
	}
}
