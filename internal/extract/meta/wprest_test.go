package meta

import (
	"net/url"
	"strings"
	"testing"
)

const wpIndex = `{"name":"Blog","url":"http://h","namespaces":["oembed/1.0","wp/v2"],"routes":{
"/":{"methods":["GET"]},
"/wp/v2":{"methods":["GET"]},
"/wp/v2/posts":{"methods":["GET","POST"]},
"/wp/v2/posts/(?P<id>[\\d]+)":{"methods":["GET","POST","PUT","PATCH","DELETE"]},
"/wp/v2/plugins/(?P<plugin>[^.\\/]+(?:\\/[^.\\/]+)?)":{"methods":["GET"]},
"/wp/v2/block-renderer/(?P<name>[a-z0-9-]+/[a-z0-9-]+)":{"methods":["POST"]},
"/wp-site-health/v1/tests/background-updates":{"methods":["GET"]}}}`

func TestWPRestIndex(t *testing.T) {
	for base, want := range map[string]map[string]string{
		"http://h/wp-json/": {
			"http://h/wp-json/":                                           "",
			"http://h/wp-json/wp/v2":                                      "",
			"http://h/wp-json/wp/v2/posts":                                "",
			"http://h/wp-json/wp/v2/posts/{id}":                           "",
			"http://h/wp-json/wp/v2/plugins/{plugin}":                     "",
			"http://h/wp-json/wp/v2/block-renderer/{name}":                "POST",
			"http://h/wp-json/wp-site-health/v1/tests/background-updates": "",
		},
		"http://h/?rest_route=/": {
			"http://h/?rest_route=/wp/v2/posts":      "",
			"http://h/?rest_route=/wp/v2/posts/{id}": "",
		},
	} {
		u, _ := url.Parse(base)
		got := map[string]string{}
		for _, c := range WPRestIndex([]byte(wpIndex), u, 100) {
			got[c.URL] = c.Method
			if c.Template != strings.Contains(c.URL, "{") {
				t.Errorf("%s: template %v", c.URL, c.Template)
			}
		}
		for w, m := range want {
			if gm, ok := got[w]; !ok || gm != m {
				t.Errorf("%s: missing %s (method %q); got %v", base, w, m, got)
			}
		}
	}
	if WPRestIndex([]byte(`{"routes":{"/a":{}}}`), &url.URL{Scheme: "http", Host: "h", Path: "/"}, 10) != nil {
		t.Error("a document without namespaces taken for a WordPress index")
	}
}
