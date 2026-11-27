package meta

import (
	"net/url"
	"testing"
)

func TestServiceDescriptions(t *testing.T) {
	base, _ := url.Parse("http://h/odata/v4/svc/$metadata")
	edmx := `<?xml version="1.0"?><edmx:Edmx Version="4.0" xmlns:edmx="http://docs.oasis-open.org/odata/ns/edmx"><edmx:DataServices><Schema Namespace="A" xmlns="http://docs.oasis-open.org/odata/ns/edm"><EntityType Name="Entry"/><EntityContainer Name="C"><EntitySet Name="Entries" EntityType="A.Entry" IncludeInServiceDocument="false"/><Singleton Name="Me" Type="A.Entry"/></EntityContainer></Schema></edmx:DataServices></edmx:Edmx>`
	got := map[string]bool{}
	for _, c := range XMLLinks([]byte(edmx), base, 100) {
		got[c.URL] = true
	}
	for _, w := range []string{"http://h/odata/v4/svc/Entries", "http://h/odata/v4/svc/Me"} {
		if !got[w] {
			t.Errorf("odata: missing %s in %v", w, got)
		}
	}
	base, _ = url.Parse("http://h/x/application.wadl")
	wadl := `<application xmlns="http://wadl.dev.java.net/2009/02"><resources base="http://h/rest/"><resource path="ledgers"><method name="GET"/><resource path="{id}/lines"><method name="GET"/></resource></resource><resource path="/audit"/></resources></application>`
	got = map[string]bool{}
	for _, c := range XMLLinks([]byte(wadl), base, 100) {
		got[c.URL] = true
	}
	for _, w := range []string{"http://h/rest/ledgers", "http://h/rest/ledgers/{id}/lines", "http://h/rest/audit"} {
		if !got[w] {
			t.Errorf("wadl: missing %s in %v", w, got)
		}
	}
}

func TestMarkdownLinks(t *testing.T) {
	base, _ := url.Parse("http://h/llms.txt")
	body := "# Site\n\n> About.\n\n## Docs\n\n- [Quickstart](/docs/start.md): begin\n- [API](api/ref.md \"ref\")\n- [Top](#top)\n- [Mail](mailto:a@b)\n"
	got := map[string]bool{}
	for _, c := range TextURLs([]byte(body), base, 100) {
		got[c.URL] = true
	}
	for _, w := range []string{"http://h/docs/start.md", "http://h/api/ref.md"} {
		if !got[w] {
			t.Errorf("missing %s in %v", w, got)
		}
	}
	if got["http://h/llms.txt#top"] || len(got) != 2 {
		t.Errorf("unexpected: %v", got)
	}
}
