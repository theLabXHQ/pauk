package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/theLabXHQ/pauk/internal/output"
)

func TestMineParams(t *testing.T) {
	var posts, danger atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			posts.Add(1)
		}
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/items":
			body := `{"items":[1,2,3]}`
			if q.Get("debug") != "" {
				body = `{"items":[1,2,3],"debug":{"sql":"select * from items","took_ms":12,"host":"db-1","cache":"miss","trace":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`
			}
			if cb := q.Get("callback"); cb != "" {
				body = cb + "(" + body + ")"
			}
			fmt.Fprint(w, body)
		case "/echo":
			fmt.Fprintf(w, `<html><link rel="canonical" href="/echo?%s"><p>hello</p></html>`, r.URL.RawQuery)
		case "/cart/empty":
			danger.Add(1)
			fmt.Fprint(w, "emptied")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	var buf bytes.Buffer
	w := output.New(output.Options{JSON: &buf})
	e, err := New(Config{Seeds: []string{srv.URL + "/"}, Out: w, MaxDepth: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := e.MineParams(context.Background(), MineOptions{
		Targets: []string{srv.URL + "/api/items", srv.URL + "/echo", srv.URL + "/cart/empty"},
		Names:   []string{"sitewide_name"},
	})
	w.Close()
	got := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var r output.Record
		if json.Unmarshal([]byte(l), &r) == nil && r.Type == "param" {
			got[strings.TrimPrefix(r.Parent, srv.URL)+" "+r.Attr] = r.Reason
		}
	}
	for _, want := range []string{"/api/items debug", "/api/items callback", "/echo *"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %s; got %v", want, got)
		}
	}
	if len(got) != 3 || n != 3 {
		t.Errorf("%d findings: %v", n, got)
	}
	if posts.Load() != 0 || danger.Load() != 0 {
		t.Errorf("non-GET requests %d, destructive URL requests %d", posts.Load(), danger.Load())
	}
}
