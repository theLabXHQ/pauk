package output

import (
	"strings"
	"testing"
)

func TestFormatPretty(t *testing.T) {
	for _, c := range []struct {
		r    Record
		want string
	}{
		{Record{URL: "https://h/a", Status: 200, Kind: "link", Source: "html", Tag: "a"}, "https://h/a [200] [html:a]"},
		{Record{URL: "https://h/api/x", Status: 401, Kind: "api", Source: "js", Tag: "fetch"}, "https://h/api/x [401] [api] [js:fetch]"},
		{Record{URL: "https://h/api/y", Method: "POST", Kind: "api", Source: "js", Tag: "fetch", Disposition: Method}, "https://h/api/y [POST] [api] [js:fetch]"},
		{Record{URL: "https://h/u/{id}", Kind: "api", Source: "learned", Disposition: Template}, "https://h/u/{id} [template] [api] [learned]"},
		{Record{URL: "https://h/", Status: 200, Source: "seed"}, "https://h/ [200] [seed]"},
	} {
		if got := FormatPretty(&c.r, false); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
		col := FormatPretty(&c.r, true)
		if !strings.Contains(col, "\x1b[") || stripANSI(col) != c.want {
			t.Errorf("coloured %q does not reduce to %q", col, c.want)
		}
	}
}

func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			for i < len(s) && s[i] != 'm' {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
