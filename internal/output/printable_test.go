package output

import "testing"

// A link left when the request budget ran out is listed like one beyond the
// depth limit; a guess, a sitemap entry or a text-list entry is not.
func TestBudgetLinksArePrintable(t *testing.T) {
	for _, c := range []struct {
		r    Record
		want bool
	}{
		{Record{Type: "url", Disposition: Budget, Source: "html", Tag: "a", Confidence: "declared"}, true},
		{Record{Type: "url", Disposition: Budget, Source: "js", Tag: "import", Confidence: "declared"}, true},
		{Record{Type: "url", Disposition: Budget, Source: "header", Tag: "Location", Confidence: "observed"}, true},
		{Record{Type: "url", Disposition: Budget, Source: "js", Tag: "string", Confidence: "inferred"}, false},
		{Record{Type: "url", Disposition: Budget, Source: "sitemap", Tag: "loc", Confidence: "declared"}, false},
		{Record{Type: "url", Disposition: Budget, Source: "text", Confidence: "declared"}, false},
		{Record{Type: "url", Disposition: DepthLimit, Source: "html", Confidence: "declared"}, true},
	} {
		if got := c.r.Printable(); got != c.want {
			t.Errorf("%+v: printable %v, want %v", c.r, got, c.want)
		}
	}
}
