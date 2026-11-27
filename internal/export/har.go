// Package export writes what a crawl observed in formats other tools read
// (HAR, OpenAPI), and reads URL lists other tools wrote.
package export

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Exchange is one completed HTTP request and its response.
type Exchange struct {
	Method      string
	URL         *url.URL
	Started     time.Time
	ReqHeader   http.Header
	Status      int
	Proto       string
	RespHeader  http.Header
	ContentType string
	Body        []byte
	Truncated   bool
	Wait, Total time.Duration
}

// HAR streams exchanges to an HTTP Archive 1.2 file. Entries are written as
// they arrive, so memory use does not grow with the crawl.
type HAR struct {
	mu     sync.Mutex
	w      *bufio.Writer
	c      io.Closer
	n      int
	bodies bool
	redact map[string]bool
	err    error
	// Redact, when set, is applied to every entry before it is written:
	// secret values are replaced wherever they appear, in URLs, headers and
	// stored bodies.
	Redact func(string) string
}

// maxHARBody is the largest response body stored in an entry.
const maxHARBody = 1 << 20

// NewHAR starts an archive. Values of the request headers named in redact
// (the credentials the user supplied) are replaced by "REDACTED". Response
// bodies are stored only when bodies is true.
func NewHAR(w io.WriteCloser, creator, version string, redact []string, bodies bool) *HAR {
	h := &HAR{w: bufio.NewWriterSize(w, 64<<10), c: w, bodies: bodies, redact: map[string]bool{}}
	for _, n := range redact {
		h.redact[strings.ToLower(n)] = true
	}
	cr, _ := json.Marshal(map[string]string{"name": creator, "version": version})
	h.w.WriteString(`{"log":{"version":"1.2","creator":`)
	h.w.Write(cr)
	h.w.WriteString(`,"entries":[`)
	return h
}

type harNV struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func harHeaders(h http.Header, redact map[string]bool) []harNV {
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]harNV, 0, len(names))
	for _, k := range names {
		for _, v := range h[k] {
			if redact[strings.ToLower(k)] {
				v = "REDACTED"
			}
			out = append(out, harNV{k, v})
		}
	}
	return out
}

// Add appends one entry. It is safe for concurrent use.
func (h *HAR) Add(x *Exchange) {
	if h == nil {
		return
	}
	query := []harNV{}
	for k, vs := range x.URL.Query() {
		for _, v := range vs {
			query = append(query, harNV{k, v})
		}
	}
	sort.Slice(query, func(i, j int) bool { return query[i].Name < query[j].Name })
	content := map[string]any{"size": len(x.Body), "mimeType": x.ContentType}
	if h.bodies && len(x.Body) > 0 && len(x.Body) <= maxHARBody {
		if utf8.Valid(x.Body) {
			content["text"] = string(x.Body)
		} else {
			content["text"] = base64.StdEncoding.EncodeToString(x.Body)
			content["encoding"] = "base64"
		}
	}
	if x.Truncated {
		content["comment"] = "body truncated at the crawler's size limit"
	}
	proto := x.Proto
	if proto == "" {
		proto = "HTTP/1.1"
	}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	recv := x.Total - x.Wait
	if recv < 0 {
		recv = 0
	}
	entry := map[string]any{
		"startedDateTime": x.Started.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		"time":            ms(x.Total),
		"request": map[string]any{
			"method": x.Method, "url": x.URL.String(), "httpVersion": proto,
			"cookies": []any{}, "headers": harHeaders(x.ReqHeader, h.redact),
			"queryString": query, "headersSize": -1, "bodySize": 0,
		},
		"response": map[string]any{
			"status": x.Status, "statusText": http.StatusText(x.Status), "httpVersion": proto,
			"cookies": []any{}, "headers": harHeaders(x.RespHeader, nil),
			"content": content, "redirectURL": x.RespHeader.Get("Location"),
			"headersSize": -1, "bodySize": len(x.Body),
		},
		"cache":   map[string]any{},
		"timings": map[string]any{"send": 0, "wait": ms(x.Wait), "receive": ms(recv)},
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return
	}
	if h.Redact != nil {
		b = []byte(h.Redact(string(b)))
	}
	h.mu.Lock()
	if h.n > 0 {
		h.w.WriteByte(',')
	}
	h.w.WriteByte('\n')
	if _, err := h.w.Write(b); err != nil && h.err == nil {
		h.err = err
	}
	h.n++
	h.mu.Unlock()
}

// Close completes the archive.
func (h *HAR) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.w.WriteString("\n]}}\n")
	if err := h.w.Flush(); err != nil && h.err == nil {
		h.err = err
	}
	if err := h.c.Close(); err != nil && h.err == nil {
		h.err = err
	}
	return h.err
}
