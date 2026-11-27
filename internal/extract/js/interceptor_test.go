package jsx

import (
	"net/url"
	"testing"
)

// An Angular application puts its API base in an HTTP interceptor, in its
// main bundle; the calls are in lazily loaded chunks and name paths relative
// to that base.
func TestInterceptorPrefixReachesOtherScripts(t *testing.T) {
	page, _ := url.Parse("http://h/")
	main := []byte("class I{intercept(e,n){return n.handle(e.clone({url:`/api${e.url}`}))}}")
	chunk := []byte(`class S{constructor(h){this.http=h}list(){return this.http.get("/articles")}one(s){return this.http.get("/articles/"+s)}login(b){return this.http.post("/users/login",b)}}`)
	m := Analyze(main, page, page, Options{})
	if len(m.RequestBase) != 1 || m.RequestBase[0] != "/api" {
		t.Fatalf("interceptor prefix %v, want [/api]", m.RequestBase)
	}
	got := map[string]string{}
	for _, c := range Analyze(chunk, page, page, Options{RequestBase: m.RequestBase}).Candidates {
		got[c.URL] = c.Method
	}
	for u, meth := range map[string]string{"http://h/api/articles": "", "http://h/api/articles/{s}": "", "http://h/api/users/login": "POST"} {
		if m, ok := got[u]; !ok || m != meth {
			t.Errorf("missing %s %s; got %v", meth, u, got)
		}
	}
	if _, ok := got["http://h/articles"]; ok {
		t.Errorf("the call's path was also listed without the interceptor's base: %v", got)
	}
	// The same chunk without an interceptor: the paths as written.
	plain := map[string]bool{}
	for _, c := range Analyze(chunk, page, page, Options{}).Candidates {
		plain[c.URL] = true
	}
	if !plain["http://h/articles"] {
		t.Errorf("without an interceptor: %v", plain)
	}
}
