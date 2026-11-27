package jsx

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// syntheticBundle builds a minified-style bundle of about size bytes: a
// webpack-like module table of small functions with short identifiers,
// string tables, regex literals, request sinks and a chunk map.
func syntheticBundle(size int) []byte {
	var b strings.Builder
	b.Grow(size + 4096)
	b.WriteString(`(()=>{"use strict";var __webpack_modules__={`)
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, `%d:(e,t,n)=>{n.d(t,{a:()=>o,b:()=>u});var r=n(%d),i="/api/v%d/res%d",s={base:"/svc%d",id:%d,list:[1,2,3,"x%d"]},c=/^[a-z0-9_\/"']+\.m%d$/i;`, i, i+1, i%4, i, i%50, i, i, i)
		fmt.Fprintf(&b, `function o(e,t){return void 0===t&&(t={}),fetch(i+"/items/"+e+"?page="+t.page,{method:"POST",headers:{"Content-Type":"application/json","X-Mod":"%d"},body:JSON.stringify({id:e,name:t.name})}).then(function(e){return e.ok?e.json():Promise.reject(new Error("bad status "+e.status))})}`, i)
		fmt.Fprintf(&b, `function u(e){var t=e.split("/"),n=t.length>2?t[1]/2:0,a=[];for(var o=0;o<t.length;o++)c.test(t[o])&&a.push(t[o].replace(c,""));return r.Z.get(s.base+"/lookup/"+e).then(function(e){return{data:e,n:n,a:a,label:"item-%d",type:"text/plain"}})}`, i)
		if i%7 == 0 {
			fmt.Fprintf(&b, "var l=`/tpl/%d/${s.id}/view`,f=e=>import(\"./lazy-%d.js\"),d=[{path:\"/page%d/:id\",component:f},{path:\"/page%d/list\",component:f}];", i, i, i, i)
		}
		b.WriteString(`},`)
	}
	b.WriteString(`},__webpack_require__={};__webpack_require__.u=e=>"static/js/"+({1:"main",2:"vendor"}[e]||e)+"."+{1:"aaaa",2:"bbbb",3:"cccc",4:"dddd"}[e]+".chunk.js",__webpack_require__.p="/assets/"})();` + "\n//# sourceMappingURL=bundle.js.map\n")
	return []byte(b.String())
}

func BenchmarkAnalyze(b *testing.B) {
	src := syntheticBundle(500 << 10)
	su, _ := url.Parse("https://cdn.example.com/static/js/bundle.js")
	pu, _ := url.Parse("https://app.example.com/")
	for _, tc := range []struct {
		name string
		opt  Options
	}{
		{"TierA", Options{NoAST: true}},
		{"TierB", Options{}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			var n int
			for b.Loop() {
				r := Analyze(src, su, pu, tc.opt)
				if r.ParseError != "" {
					b.Fatal(r.ParseError)
				}
				n = len(r.Candidates)
			}
			b.ReportMetric(float64(n), "candidates")
		})
	}
}

func TestSyntheticBundle(t *testing.T) {
	src := syntheticBundle(500 << 10)
	su, _ := url.Parse("https://cdn.example.com/static/js/bundle.js")
	pu, _ := url.Parse("https://app.example.com/")
	ra := Analyze(src, su, pu, Options{NoAST: true})
	rb := Analyze(src, su, pu, Options{})
	if ra.Tier != "A" || rb.Tier != "B" || ra.ParseError != "" || rb.ParseError != "" {
		t.Fatalf("tiers %q/%q errors %q/%q", ra.Tier, rb.Tier, ra.ParseError, rb.ParseError)
	}
	if len(ra.Candidates) < 500 || len(rb.Candidates) < 500 {
		t.Fatalf("too few candidates: A=%d B=%d", len(ra.Candidates), len(rb.Candidates))
	}
	if find(rb, "https://app.example.com/api/v1/res1/items/{e}?page={page}", "fetch") == nil {
		t.Errorf("fetch template missing")
	}
	if find(rb, "https://app.example.com/assets/static/js/vendor.bbbb.chunk.js", "webpack-chunk") == nil {
		t.Errorf("webpack chunk missing")
	}
	t.Logf("%d bytes: tier A %d candidates, tier B %d candidates", len(src), len(ra.Candidates), len(rb.Candidates))
}
