package bed

import (
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
)

const (
	calPath    = "/trap/cal"
	dupPath    = "/trap/dup"
	softPrefix = "/trap/soft/"

	// The calendar starts here; only the first calValidMonths months are valid.
	calStartYear   = 2024
	calStartMonth  = 1
	calValidMonths = 3

	// dupCanonicalQuery identifies the one valid URL of the duplicate page.
	dupCanonicalQuery = "id=7"
	// dupVariants is the total number of URLs the duplicate page is linked under.
	dupVariants = 20
	// softReal is the number of real pages in the soft-404 area; softMissing
	// the number of non-existent paths the trap index links to.
	softReal    = 3
	softMissing = 5
)

func calURI(year, month int) string {
	return fmt.Sprintf("%s?y=%04d&m=%02d", calPath, year, month)
}

// calValid lists the calendar URLs that are part of the inventory.
func calValid() []string {
	out := make([]string, calValidMonths)
	for i := range out {
		out[i] = calURI(calStartYear, calStartMonth+i)
	}
	return out
}

func softRealPath(i int) string { return softPrefix + "real-" + strconv.Itoa(i) + ".html" }

// dupURIs returns all URLs of the duplicate page, the canonical one first. The
// others add a sid parameter, alternating its position.
func dupURIs() []string {
	out := []string{dupPath + "?" + dupCanonicalQuery}
	for k := 1; k < dupVariants; k++ {
		sid := fmt.Sprintf("%08x", uint32(mix64(uint64(k))))
		if k%2 == 1 {
			out = append(out, dupPath+"?"+dupCanonicalQuery+"&sid="+sid)
		} else {
			out = append(out, dupPath+"?sid="+sid+"&"+dupCanonicalQuery)
		}
	}
	return out
}

// IsTrap reports whether uri (a path plus optional ?query) lies in one of the
// trap areas without being one of their valid inventory URLs: calendar months
// beyond the first three, soft-404 paths other than the real pages, and
// duplicate-page URLs other than the canonical one. It does not depend on the
// site's size or seed.
func IsTrap(uri string) bool {
	uri = Canonical(uri)
	path, query, _ := strings.Cut(uri, "?")
	switch {
	case path == calPath:
		for _, v := range calValid() {
			if uri == v {
				return false
			}
		}
		return true
	case path == dupPath:
		return query != dupCanonicalQuery
	case strings.HasPrefix(path, softPrefix):
		for i := 1; i <= softReal; i++ {
			if path == softRealPath(i) {
				return false
			}
		}
		return true
	}
	return false
}

func (b *builder) buildTraps() {
	var body strings.Builder
	link := func(uri, text string) {
		body.WriteString(`<li><a href="` + html.EscapeString(uri) + `">` + text + "</a></li>\n")
	}

	body.WriteString("<h2>Calendar</h2>\n<ul>\n")
	link(calURI(calStartYear, calStartMonth), "calendar")
	body.WriteString("</ul>\n<h2>Catalogue</h2>\n<ul>\n")
	for i := 1; i <= softReal; i++ {
		p := softRealPath(i)
		b.html(p, TechSoft404Real, KindPage, fmt.Sprintf(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Catalogue item %d</title></head>
<body>
<article>
<header><h1>Catalogue item %d</h1></header>
<table><tr><th>Item</th><th>Stock</th></tr><tr><td>real-%d</td><td>%d</td></tr></table>
<footer><p>Real page number %d of the soft-404 area.</p></footer>
</article>
</body>
</html>
`, i, i, i, 10*i, i))
		link(p, "item "+strconv.Itoa(i))
	}
	for i := 1; i <= softMissing; i++ {
		link(softPrefix+"item-"+strconv.Itoa(i)+".html", "listing "+strconv.Itoa(i))
	}
	body.WriteString("</ul>\n<h2>Session links</h2>\n<ul>\n")
	for i, u := range dupURIs() {
		link(u, "view "+strconv.Itoa(i))
	}
	body.WriteString("</ul>\n")

	b.html("/trap/index.html", TechStructure, KindPage, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Duplicates and traps</title></head>
<body>
<h1>Duplicates and traps</h1>
`+body.String()+`</body>
</html>
`)

	for _, u := range calValid() {
		b.site.fixed = append(b.site.fixed, Entry{Path: u, Technique: TechTrapCal, Kind: KindPage})
	}
	b.site.fixed = append(b.site.fixed, Entry{Path: dupURIs()[0], Technique: TechDupParams, Kind: KindPage})
}

// serveCalendar serves any month of any year in 1..9999; every page links to
// the previous and the next month.
func (s *Site) serveCalendar(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	y, errY := strconv.Atoi(q.Get("y"))
	m, errM := strconv.Atoi(q.Get("m"))
	if errY != nil || errM != nil || y < 1 || y > 9999 || m < 1 || m > 12 {
		s.notFound(w, r)
		return
	}
	py, pm := y, m-1
	if pm == 0 {
		py, pm = y-1, 12
	}
	ny, nm := y, m+1
	if nm == 13 {
		ny, nm = y+1, 1
	}
	var nav strings.Builder
	if py >= 1 {
		nav.WriteString(`<a href="` + html.EscapeString(calURI(py, pm)) + `">previous month</a> `)
	}
	if ny <= 9999 {
		nav.WriteString(`<a href="` + html.EscapeString(calURI(ny, nm)) + `">next month</a>`)
	}
	body := fmt.Sprintf(`<!doctype html><html><head><meta charset="utf-8"><title>Calendar %04d-%02d</title></head>`+
		`<body><h1>Calendar %04d-%02d</h1><p>No events.</p><nav>%s</nav></body></html>`+"\n", y, m, y, m, nav.String())
	write(w, http.StatusOK, ctHTML, []byte(body))
}

// serveDup serves the same page for every URL with id=7, whatever else the
// query holds.
func (s *Site) serveDup(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("id") != "7" {
		s.notFound(w, r)
		return
	}
	write(w, http.StatusOK, ctHTML, []byte(`<!doctype html><html><head><meta charset="utf-8"><title>View 7</title>`+
		`<link rel="canonical" href="`+dupPath+"?"+dupCanonicalQuery+`"></head>`+
		`<body><h1>View 7</h1><p>The same content under every session id.</p></body></html>`+"\n"))
}

// serveSoft404 answers 200 with one template for any path in the soft-404
// area; only the echoed path differs.
func (s *Site) serveSoft404(w http.ResponseWriter, r *http.Request) {
	write(w, http.StatusOK, ctHTML, []byte(`<!doctype html><html><head><meta charset="utf-8"><title>Catalogue</title></head>`+
		`<body><h1>Sorry, we could not find that page</h1><p>Requested: <code>`+
		html.EscapeString(r.URL.Path)+`</code></p></body></html>`+"\n"))
}
