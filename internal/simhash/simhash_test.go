package simhash

import (
	"fmt"
	"math/bits"
	"math/rand"
	"strings"
	"testing"
)

// page builds a product-like page; n varies the amount of repeated content.
func page(layout string, rows int, text string) []byte {
	var b strings.Builder
	b.WriteString("<html><head><title>t</title><link rel=stylesheet href=a.css><meta charset=utf-8></head><body>")
	b.WriteString(layout)
	b.WriteString("<main><h1>" + text + "</h1><table>")
	for i := 0; i < rows; i++ {
		fmt.Fprintf(&b, "<tr><td>%s %d</td><td><a href='/x/%d'>x</a></td><td><img src=i.png></td></tr>", text, i, i)
	}
	b.WriteString("</table></main><footer><p>f</p><ul><li><a>1</a></li><li><a>2</a></li></ul></footer></body></html>")
	return []byte(b.String())
}

const navA = `<nav><ul><li><a>a</a></li><li><a>b</a></li><li><a>c</a></li></ul></nav><div class=hero><h2>x</h2><p>y</p><button>z</button></div>`
const other = `<header><form><input><input><select><option>1</option><option>2</option></select><button>go</button></form></header><section><article><h3>q</h3><blockquote><p>r</p></blockquote><figure><img><figcaption>c</figcaption></figure></article><aside><dl><dt>a</dt><dd>b</dd><dt>c</dt><dd>d</dd></dl></aside></section>`

func TestSameTemplateIsNearDifferentTemplateIsNot(t *testing.T) {
	a := Structure(page(navA, 20, "alpha"))
	b := Structure(page(navA, 20, "an entirely different text"))
	if a.Exact != b.Exact || a.Sim != b.Sim {
		t.Fatal("text changed the structural fingerprint")
	}
	c := Structure(page(navA, 23, "alpha"))
	if a.Exact == c.Exact {
		t.Fatal("exact hash ignores structure")
	}
	if !Near(a, c, 3) {
		t.Errorf("same template with three more rows is %d bits away", bits.OnesCount64(a.Sim^c.Sim))
	}
	var d strings.Builder
	d.WriteString("<html><body>" + other + other + other + "</body></html>")
	o := Structure([]byte(d.String()))
	if Near(a, o, 3) {
		t.Errorf("a different template is only %d bits away", bits.OnesCount64(a.Sim^o.Sim))
	}
}

func TestSmallDocumentsNeedExactMatch(t *testing.T) {
	a := Structure([]byte("<html><body><p>x</p></body></html>"))
	b := Structure([]byte("<html><body><p>x</p><p>y</p></body></html>"))
	if Near(a, b, 64) {
		t.Error("tiny documents were called near-duplicates")
	}
	if !Near(a, Structure([]byte("<html><body><p>other</p></body></html>")), 0) {
		t.Error("identical structure not matched")
	}
}

func TestIndexFindsNearNeighboursOnly(t *testing.T) {
	ix := NewIndex(1000)
	if ix.Seen(Structure(page(navA, 20, "a"))) {
		t.Fatal("empty index reported a match")
	}
	if !ix.Seen(Structure(page(navA, 21, "b"))) {
		t.Error("near neighbour not found")
	}
	if ix.Seen(Structure([]byte("<html><body>" + other + other + "</body></html>"))) {
		t.Error("unrelated page matched")
	}
	// Random fingerprints must not collide by accident.
	r := rand.New(rand.NewSource(1))
	false1 := 0
	for i := 0; i < 20000; i++ {
		if ix.Seen(Sig{Exact: r.Uint64(), Sim: r.Uint64(), Tags: 100}) {
			false1++
		}
	}
	if false1 > 0 {
		t.Errorf("%d random fingerprints matched", false1)
	}
	// Bounded: a full index stops growing.
	small := NewIndex(2)
	for i := 0; i < 10; i++ {
		small.Seen(Sig{Exact: uint64(i + 1), Sim: r.Uint64(), Tags: 100})
	}
	if small.n != 2 || len(small.exact) != 2 {
		t.Errorf("index grew past its bound: %d", small.n)
	}
}

func BenchmarkStructure(b *testing.B) {
	p := page(navA, 150, "bench")
	b.SetBytes(int64(len(p)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Structure(p)
	}
}
