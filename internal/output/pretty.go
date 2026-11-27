package output

import (
	"strconv"
	"strings"
)

// The terminal palette: brackets dim so the eye lands on values, status by
// class, kind cyan, where it was found dim, a method other than GET yellow.
const (
	pReset  = "\x1b[0m"
	pBold   = "\x1b[1m"
	pDim    = "\x1b[2m"
	pRed    = "\x1b[31m"
	pGreen  = "\x1b[32m"
	pYellow = "\x1b[33m"
	pMag    = "\x1b[35m"
	pCyan   = "\x1b[36m"
)

// FormatPretty renders a printable record for a terminal:
// "URL [status] [kind] [source]", with colour when color is set. Without
// colour the line is the same text, plain.
func FormatPretty(r *Record, color bool) string {
	var b strings.Builder
	b.Grow(len(r.URL) + 48)
	b.WriteString(r.URL)
	open, close := " [", "]"
	if color {
		open, close = " "+pDim+"["+pReset, pDim+"]"+pReset
	}
	field := func(s, c string) {
		if s == "" {
			return
		}
		b.WriteString(open)
		if color && c != "" {
			b.WriteString(c + s + pReset)
		} else {
			b.WriteString(s)
		}
		b.WriteString(close)
	}
	if r.Type == "param" {
		field("param", pBold+pYellow)
		field(r.Reason, pDim)
		return b.String()
	}
	switch {
	case r.Status > 0:
		field(strconv.Itoa(r.Status), statusColor(r.Status))
	case r.Disposition == Template:
		field("template", pMag)
	case r.Method != "" && r.Method != "GET":
		// not sent: only its method is known
	default:
		field("-", pDim)
	}
	if r.Method != "" && r.Method != "GET" {
		field(r.Method, pBold+pYellow)
	}
	kind := r.Kind
	if kind == "link" {
		kind = ""
	}
	field(kind, pCyan)
	src := r.Source
	if r.Tag != "" && r.Source != "seed" {
		src += ":" + r.Tag
	}
	field(src, pDim)
	return b.String()
}

func statusColor(s int) string {
	switch {
	case s >= 500:
		return pBold + pRed
	case s >= 400:
		return pBold + pMag
	case s >= 300:
		return pBold + pYellow
	default:
		return pBold + pGreen
	}
}
