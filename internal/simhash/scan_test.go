package simhash

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// tokenizerTags lists the start tags as the tokenizer reports them.
func tokenizerTags(b []byte, max int) []string {
	z := html.NewTokenizer(bytes.NewReader(b))
	z.SetMaxBuf(8 << 20)
	var out []string
	for len(out) < max {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.StartTagToken || tt == html.SelfClosingTagToken {
			name, _ := z.TagName()
			out = append(out, string(name))
		}
	}
	return out
}

func scannerTags(b []byte, max int) []string {
	var out []string
	startTags(b, func(name []byte) bool {
		out = append(out, string(name))
		return len(out) < max
	})
	return out
}

func sameTags(t *testing.T, label string, b []byte) bool {
	t.Helper()
	want, got := tokenizerTags(b, maxTags), scannerTags(b, maxTags)
	if strings.Join(want, ",") != strings.Join(got, ",") {
		t.Errorf("%s:\n tokenizer %v\n scanner   %v", label, want, got)
		return false
	}
	return true
}

func TestStartTagsAgreeWithTheTokenizer(t *testing.T) {
	cases := []string{
		`<!DOCTYPE html><html><head><title>a <b> c</title></head><body><p>x</p></body></html>`,
		`<div><!-- <span> --><a href="x">y</a><!----><!---><br/><img src=a></div>`,
		`<script>if (a<b) { document.write("<div>") }</script><p>after</p>`,
		`<SCRIPT type="x">var s = "</scr" + "ipt>";</SCRIPT><Div CLASS=a>t</Div>`,
		`<a title="1 > 2" href='q>r'>x</a><input value=a>b<hr>`,
		`<style>p > a { color: red } </style ><textarea><b>raw</b></textarea><i>`,
		`<?xml version="1.0"?><svg><circle/><title>t<x></title></svg>`,
		`a < b and c <3 d </ e <a`,
		`<p><a href="unclosed`,
		`<noscript><img src=x></noscript><iframe src=y><p></iframe><em>`,
		`<a =b c=d e = "f"/><x-custom-el attr></x-custom-el><table><tr><td>1`,
		`<!--x--!><b>1</b><!-- a -- b --><u>`,
	}
	for i, c := range cases {
		sameTags(t, "case "+string(rune('a'+i)), []byte(c))
	}
}

// PAUK_HTML_CORPUS=dir checks every .html file under dir.
func TestStartTagsOnACorpus(t *testing.T) {
	dir := os.Getenv("PAUK_HTML_CORPUS")
	if dir == "" {
		t.Skip("PAUK_HTML_CORPUS not set")
	}
	files, bad := 0, 0
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".html") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		files++
		if !sameTags(t, p, b) {
			bad++
			if bad > 5 {
				return filepath.SkipAll
			}
		}
		return nil
	})
	t.Logf("%d files, %d differ", files, bad)
}

// structureTokenizer is Structure as it was, on the tokenizer.
func structureTokenizer(body []byte) Sig {
	z := html.NewTokenizer(bytes.NewReader(body))
	z.SetMaxBuf(8 << 20)
	var (
		s      Sig
		counts [64]int32
		h1, h2 uint64
	)
	exact := uint64(fnvOffset)
	for s.Tags < maxTags {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		name, _ := z.TagName()
		h := uint64(fnvOffset)
		for _, c := range name {
			h = (h ^ uint64(c)) * fnvPrime
			exact = (exact ^ uint64(c)) * fnvPrime
		}
		exact = (exact ^ 0xff) * fnvPrime
		s.Tags++
		if s.Tags >= 3 {
			g := mix(h1*0x9e3779b97f4a7c15 ^ h2*0xc2b2ae3d27d4eb4f ^ h)
			for i := 0; i < 64; i++ {
				counts[i] += int32(g>>uint(i)&1)<<1 - 1
			}
		}
		h1, h2 = h2, h
	}
	s.Exact = exact
	for i := 0; i < 64; i++ {
		if counts[i] > 0 {
			s.Sim |= 1 << uint(i)
		}
	}
	return s
}

func TestStructureUnchanged(t *testing.T) {
	page := []byte(strings.Repeat(`<div class="a"><p>text <a href="/x">x</a></p><script>var a="<b>";</script><!-- c --><img src=y></div>`, 400))
	if a, b := Structure(page), structureTokenizer(page); a != b {
		t.Errorf("Structure %+v, on the tokenizer %+v", a, b)
	}
}

func BenchmarkStructureScannerVsTokenizer(b *testing.B) {
	page := []byte(strings.Repeat(`<div class="a"><p>text <a href="/x">x</a></p><script>var a="<b>";</script><!-- c --><img src=y></div>`, 200))
	b.Run("scanner", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			Structure(page)
		}
	})
	b.Run("tokenizer", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			structureTokenizer(page)
		}
	})
}
