package export

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/output"
)

type nopCloser struct{ *bytes.Buffer }

func (nopCloser) Close() error { return nil }

func TestHARIsValidAndRedactsSuppliedHeaders(t *testing.T) {
	var buf bytes.Buffer
	h := NewHAR(nopCloser{&buf}, "pauk", "test", []string{"Authorization"}, true)
	u, _ := url.Parse("https://example.com/api/items?page=2&q=x")
	for i := 0; i < 2; i++ {
		h.Add(&Exchange{Method: "GET", URL: u, Started: time.Unix(1700000000, 0),
			ReqHeader: http.Header{"Authorization": {"Bearer secret-token"}, "Accept": {"*/*"}},
			Status:    200, Proto: "HTTP/2.0", RespHeader: http.Header{"Content-Type": {"application/json"}},
			ContentType: "application/json", Body: []byte(`{"ok":true}`), Wait: 10 * time.Millisecond, Total: 15 * time.Millisecond})
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "secret-token") {
		t.Fatal("supplied credential was written to the HAR file")
	}
	var doc struct {
		Log struct {
			Version string
			Entries []struct {
				Request struct {
					URL         string
					QueryString []harNV
				}
				Response struct {
					Status  int
					Content struct{ Text string }
				}
			}
		}
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("HAR is not valid JSON: %v\n%s", err, buf.String())
	}
	if doc.Log.Version != "1.2" || len(doc.Log.Entries) != 2 {
		t.Fatalf("unexpected archive: %+v", doc.Log)
	}
	e := doc.Log.Entries[0]
	if e.Response.Status != 200 || e.Response.Content.Text != `{"ok":true}` || len(e.Request.QueryString) != 2 {
		t.Fatalf("unexpected entry: %+v", e)
	}
}

func TestEmptyHARIsValid(t *testing.T) {
	var buf bytes.Buffer
	NewHAR(nopCloser{&buf}, "pauk", "test", nil, false).Close()
	var v map[string]any
	if err := json.Unmarshal(buf.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
}

func TestReadSeedsFormats(t *testing.T) {
	plain := "# comment\nhttps://a.example/x\nnot a url\nhttp://a.example/y\n"
	jsonl := `{"type":"url","url":"https://a.example/1","method":"POST"}
{"url":"https://a.example/2","method":"GET"}
{"broken
`
	har := `{"log":{"version":"1.2","entries":[{"request":{"method":"GET","url":"https://a.example/h1"}},{"request":{"method":"DELETE","url":"https://a.example/h2"}}]}}`
	for _, tc := range []struct {
		name, in string
		want     []Seed
	}{
		{"plain", plain, []Seed{{"https://a.example/x", ""}, {"http://a.example/y", ""}}},
		{"jsonl", jsonl, []Seed{{"https://a.example/1", "POST"}, {"https://a.example/2", ""}}},
		{"har", har, []Seed{{"https://a.example/h1", ""}, {"https://a.example/h2", "DELETE"}}},
	} {
		got, err := ReadSeeds(strings.NewReader(tc.in))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s[%d]: got %v, want %v", tc.name, i, got[i], tc.want[i])
			}
		}
	}
}

func TestOpenAPIDescribesObservedSurface(t *testing.T) {
	o := NewOpenAPI()
	for _, r := range []output.Record{
		{Type: "url", URL: "https://x.example/api/users/17", Kind: "api", Disposition: output.Fetched, Status: 200, ContentType: "application/json", Confidence: "observed", Source: "browser", Tag: "xhr"},
		{Type: "url", URL: "https://x.example/api/users/99?expand=1", Kind: "api", Disposition: output.Fetched, Status: 200, ContentType: "application/json", Confidence: "declared"},
		{Type: "url", URL: "https://x.example/api/users", Method: "POST", Kind: "api", Disposition: output.Method, BodyKeys: []string{"name", "role"}, HeaderNames: []string{"Content-Type", "X-CSRF"}, Confidence: "declared", Source: "js", Tag: "fetch"},
		{Type: "url", URL: "https://x.example/api/orders/{orderId}/items", Kind: "api", Disposition: output.Template, Confidence: "inferred"},
		{Type: "url", URL: "https://x.example/about.html", Kind: "link", Disposition: output.Fetched, Status: 200, ContentType: "text/html"},
		{Type: "url", URL: "https://x.example/api/gone", Kind: "api", Disposition: output.Fetched, Status: 404},
		{Type: "url", URL: "https://other.example/api/users/1", Kind: "api", Disposition: output.OutOfScope},
		{Type: "form", URL: "https://x.example/login", Method: "POST", Disposition: "reported",
			Form: &discover.Form{Action: "https://x.example/login", Method: "POST", Fields: []discover.Field{{Name: "user", Type: "text"}, {Name: "pass", Type: "password"}}}},
	} {
		o.Observe(&r)
	}
	var buf bytes.Buffer
	if err := o.Write(&buf, "t", "1"); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		OpenAPI string
		Servers []struct{ URL string }
		Paths   map[string]map[string]struct {
			Parameters []struct {
				Name, In string
				Required bool
			}
			RequestBody struct {
				Content map[string]struct {
					Schema struct{ Properties map[string]any }
				}
			}
			Responses map[string]any
		}
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.OpenAPI != "3.0.3" || len(doc.Servers) != 1 || doc.Servers[0].URL != "https://x.example" {
		t.Fatalf("header: %s", buf.String())
	}
	want := []string{"/api/users/{id}", "/api/users", "/api/orders/{orderId}/items", "/login"}
	if len(doc.Paths) != len(want) {
		t.Fatalf("paths: got %d, want %d\n%s", len(doc.Paths), len(want), buf.String())
	}
	for _, p := range want {
		if _, ok := doc.Paths[p]; !ok {
			t.Errorf("missing path %s", p)
		}
	}
	get := doc.Paths["/api/users/{id}"]["get"]
	names := map[string]string{}
	for _, p := range get.Parameters {
		names[p.Name] = p.In
	}
	if names["id"] != "path" || names["expand"] != "query" {
		t.Errorf("parameters of GET /api/users/{id}: %v", names)
	}
	if _, ok := get.Responses["200"]; !ok {
		t.Errorf("observed status missing")
	}
	post := doc.Paths["/api/users"]["post"]
	if props := post.RequestBody.Content["application/json"].Schema.Properties; len(props) != 2 {
		t.Errorf("body keys: %v", props)
	}
	hdr := false
	for _, p := range post.Parameters {
		if p.In == "header" {
			hdr = hdr || p.Name == "X-CSRF"
			if p.Name == "Content-Type" {
				t.Errorf("Content-Type listed as a parameter")
			}
		}
	}
	if !hdr {
		t.Errorf("custom header missing")
	}
	if props := doc.Paths["/login"]["post"].RequestBody.Content["application/x-www-form-urlencoded"].Schema.Properties; len(props) != 2 {
		t.Errorf("form fields: %v", props)
	}
	if doc.Paths["/api/orders/{orderId}/items"]["get"].Parameters[0].Name != "orderId" {
		t.Errorf("template placeholder not kept as a path parameter")
	}
}

func TestOpenAPISecondHostDoesNotOverwrite(t *testing.T) {
	o := NewOpenAPI()
	for _, u := range []string{"https://a.example/api/v", "https://a.example/api/w", "https://b.example/api/v"} {
		o.Observe(&output.Record{Type: "url", URL: u, Kind: "api", Disposition: output.Fetched, Status: 200, ContentType: "application/json"})
	}
	var buf bytes.Buffer
	o.Write(&buf, "t", "1")
	var doc struct {
		Paths map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Paths) != 3 {
		t.Fatalf("want 3 path items, got %d: %s", len(doc.Paths), buf.String())
	}
}

func TestReadURLsKeepsEveryScheme(t *testing.T) {
	got, err := ReadURLs(strings.NewReader("https://a.example/x\nwss://a.example/socket\n{\"url\":\"ws://a.example/w\"}\nnot a url\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[1].URL != "wss://a.example/socket" || got[2].URL != "ws://a.example/w" {
		t.Errorf("got %v", got)
	}
}

func TestReadURLsTakesTheURLColumnOfAFieldsList(t *testing.T) {
	got, err := ReadURLs(strings.NewReader("https://a.example/x\t200\n404\thttps://a.example/y\thtml\nhttps://a.example/z\t\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].URL != "https://a.example/x" || got[1].URL != "https://a.example/y" || got[2].URL != "https://a.example/z" {
		t.Errorf("got %v", got)
	}
}

// The front end's files are not API surface whatever their content type (an
// SVG is XML, a source map JSON), and the templates code names on hosts the
// crawl never fetched from are another service's.
func TestOpenAPILeavesOutFrontEndFilesAndForeignHosts(t *testing.T) {
	o := NewOpenAPI()
	for _, r := range []output.Record{
		{URL: "https://a.example/api/items", Kind: "api", Disposition: output.Fetched, Status: 200, ContentType: "application/json"},
		{URL: "https://a.example/media/flag.svg", Kind: "resource", Disposition: output.Fetched, Status: 200, ContentType: "image/svg+xml"},
		{URL: "https://a.example/main.js.map", Kind: "sourcemap", Disposition: output.Fetched, Status: 200, ContentType: "application/json"},
		{URL: "https://a.example/config.json", Kind: "link", Disposition: output.Fetched, Status: 200, ContentType: "application/json"},
		{URL: "https://a.example/api/items/{id}", Kind: "api", Disposition: output.Template},
		{URL: "https://cdn.other.example/bin/{i}", Kind: "link", Disposition: output.Template},
	} {
		r.Type = "url"
		o.Observe(&r)
	}
	var buf bytes.Buffer
	o.Write(&buf, "t", "1")
	var doc struct {
		Paths map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	var got []string
	for p := range doc.Paths {
		got = append(got, p)
	}
	sort.Strings(got)
	if want := "/api/items /api/items/{id} /config.json"; strings.Join(got, " ") != want {
		t.Errorf("paths %q, want %q", strings.Join(got, " "), want)
	}
	if o.Len() != 3 {
		t.Errorf("Len %d, want 3", o.Len())
	}
}
