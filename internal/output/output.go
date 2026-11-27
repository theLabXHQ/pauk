// Package output serializes crawl records. One goroutine owns the sinks, so
// workers never contend on a lock or block on a slow terminal for long.
package output

import (
	"bufio"
	"encoding/json"
	"hash/fnv"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/theLabXHQ/pauk/internal/discover"
)

// Disposition values say what happened to a discovered URL.
const (
	Fetched     = "fetched"
	OutOfScope  = "out-of-scope"
	DepthLimit  = "depth"
	Asset       = "asset"
	Method      = "method"
	Inferred    = "inferred"
	LowYield    = "inferred-low-yield"
	Template    = "template"
	ParamCap    = "param-cap"
	TemplateDup = "template-duplicate"
	// TemplateSampled: one more member of a path template that was verified
	// to be uniform, not requested because of --template-cap.
	TemplateSampled = "template-sampled"
	WebSocket       = "websocket"
	Error           = "error"
	Budget          = "budget"
	Robots          = "robots-disallowed"
	Blocked         = "blocked-by-guard"
	Route           = "route"         // a client-side route, loaded in the browser
	SessionKeep     = "session-guard" // not requested: it would end the signed-in session
)

// Record is one line of output: one discovered URL and what became of it.
type Record struct {
	ack         chan struct{} // set on the marker Sync queues; never written
	Type        string        `json:"type"` // "url" or "form"
	URL         string        `json:"url"`
	Method      string        `json:"method,omitempty"`
	Kind        string        `json:"kind,omitempty"`
	Source      string        `json:"source,omitempty"`
	Tag         string        `json:"tag,omitempty"`
	Attr        string        `json:"attr,omitempty"`
	Confidence  string        `json:"confidence,omitempty"`
	Parent      string        `json:"parent,omitempty"`
	Depth       int           `json:"depth"`
	Disposition string        `json:"disposition"`
	Reason      string        `json:"reason,omitempty"`
	Status      int           `json:"status,omitempty"`
	ContentType string        `json:"content_type,omitempty"`
	Length      int           `json:"length,omitempty"`
	Truncated   bool          `json:"truncated,omitempty"`
	Verified    string        `json:"verified,omitempty"` // "head" when existence was confirmed without a download
	Soft404     bool          `json:"soft404,omitempty"`
	Duplicate   bool          `json:"duplicate_body,omitempty"`
	// NearDuplicate: the page has almost the same tag structure as an
	// earlier page of the host (same template, other content).
	NearDuplicate bool           `json:"near_duplicate,omitempty"`
	Variant       bool           `json:"variant,omitempty"` // same body as a shorter URL of the same parameter template
	RedirectTo    string         `json:"redirect_to,omitempty"`
	Error         string         `json:"error,omitempty"`
	DurationMs    int64          `json:"duration_ms,omitempty"`
	Proto         string         `json:"proto,omitempty"`
	JSTier        string         `json:"js_tier,omitempty"`
	Rendered      bool           `json:"rendered,omitempty"`
	RenderGain    int            `json:"render_gain,omitempty"` // new URLs the browser added
	Clicks        int            `json:"clicks,omitempty"`      // controls clicked while rendered
	HeaderNames   []string       `json:"header_names,omitempty"`
	BodyKeys      []string       `json:"body_keys,omitempty"`
	QueryKeys     []string       `json:"query_keys,omitempty"`
	Form          *discover.Form `json:"form,omitempty"`
}

// FieldNames returns the JSON keys a record can carry, for validating a
// field selection.
func FieldNames() map[string]bool {
	m := map[string]bool{}
	t := reflect.TypeOf(Record{})
	for i := 0; i < t.NumField(); i++ {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			m[name] = true
		}
	}
	return m
}

// Printable reports whether the record belongs in the plain URL list: a URL
// the crawler has reason to believe exists.
func (r *Record) Printable() bool {
	if r.Type == "param" {
		return true // a parameter an endpoint was seen to act on
	}
	if r.Type != "url" {
		return false
	}
	if r.Kind == "route" && r.Disposition != Template {
		// A client-side route exists in the application whether or not
		// there was budget left to load it.
		return r.Disposition != OutOfScope
	}
	switch r.Disposition {
	case Fetched:
		if r.Reason == "external-script" {
			return false // fetched to be analysed; not part of the target
		}
		if r.Soft404 || r.Status == 404 || r.Status == 410 || r.Status == 0 {
			return false
		}
		// The same body under another value of a query parameter is a
		// variant of a URL already listed, not a new endpoint.
		return !r.Variant
	case Method:
		if r.Variant {
			return false
		}
		// A request with another method is never sent, so it cannot be
		// confirmed. It is listed when the site states it in full, or when
		// code passes it to a request function, where only the base it is
		// joined to was unknown.
		return r.Confidence != discover.Inferred.String() || r.Kind == string(discover.KindAPI)
	case WebSocket:
		return !r.Variant && r.Confidence != discover.Inferred.String()
	case DepthLimit, Asset, TemplateSampled, ParamCap, SessionKeep:
		// Not requested, but written out in full by the site itself. A link
		// left alone so as not to end a session or to act (a logout, a
		// "delete all") is still a URL of the site: php.net's manual names
		// its pages function.mysql-drop-db.php and splobjectstorage.removeall.php.
		return r.Confidence != discover.Inferred.String()
	case Budget:
		// Found on a page the crawl read, and left when the budget ran
		// out: as real as a link beyond the depth limit. Not the entries of
		// a sitemap or a text list, which name a whole site in one file;
		// those stay in the JSON output.
		return r.Confidence != discover.Inferred.String() && r.Source != "sitemap" && r.Source != "text"
	}
	return false
}

// Writer serializes records to up to two sinks.
type Writer struct {
	ch   chan *Record
	done chan struct{}
	once sync.Once
}

// Options selects the sinks. Plain and JSON may both be set.
type Options struct {
	Plain io.Writer // one URL per line, printable records only
	// Pretty, when set, gets the same records as Plain, written for a
	// terminal: "URL [status] [kind] [source]", coloured when Color is set.
	Pretty io.Writer
	Color  bool
	JSON   io.Writer // every record as a JSON line
	// Keep, when set, decides which records are written at all. Tap still
	// sees every record.
	Keep func(*Record) bool
	// Templates adds URL templates such as /users/{id} to the plain list.
	Templates bool
	// Tap, when set, sees every record, on the writer goroutine.
	Tap func(*Record)
	// Fields, when set, limits what is written: JSON lines carry only these
	// keys, in this order, and plain lines carry their values separated by
	// tabs instead of the URL alone.
	Fields []string
}

// New starts the writer goroutine.
func New(o Options) *Writer {
	w := &Writer{ch: make(chan *Record, 4096), done: make(chan struct{})}
	go w.loop(o)
	return w
}

func (w *Writer) loop(o Options) {
	defer close(w.done)
	var pw, jw, tw *bufio.Writer
	if o.Pretty != nil {
		tw = bufio.NewWriterSize(o.Pretty, 16<<10)
	}
	var enc *json.Encoder
	if o.Plain != nil {
		pw = bufio.NewWriterSize(o.Plain, 64<<10)
	}
	if o.JSON != nil {
		jw = bufio.NewWriterSize(o.JSON, 64<<10)
		enc = json.NewEncoder(jw)
		enc.SetEscapeHTML(false)
	}
	flush := func() {
		if pw != nil {
			pw.Flush()
		}
		if tw != nil {
			tw.Flush()
		}
		if jw != nil {
			jw.Flush()
		}
	}
	printed := map[uint64]struct{}{}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case r, ok := <-w.ch:
			if !ok {
				flush()
				return
			}
			if r.ack != nil {
				flush()
				close(r.ack)
				continue
			}
			if o.Tap != nil {
				o.Tap(r)
			}
			if o.Keep != nil && !o.Keep(r) {
				continue
			}
			var fields map[string]json.RawMessage
			if len(o.Fields) > 0 {
				if b, err := json.Marshal(r); err == nil {
					json.Unmarshal(b, &fields)
				}
			}
			show := (pw != nil || tw != nil) && plainOnce(printed, r) && (r.Printable() || o.Templates && r.Type == "url" && r.Disposition == Template && strings.HasPrefix(r.URL, "http"))
			if show && tw != nil {
				tw.WriteString(FormatPretty(r, o.Color))
				tw.WriteByte('\n')
			}
			if show && pw != nil {
				if fields == nil {
					pw.WriteString(r.URL)
				} else {
					for i, f := range o.Fields {
						if i > 0 {
							pw.WriteByte('\t')
						}
						v := fields[f]
						var str string
						if len(v) > 0 && v[0] == '"' && json.Unmarshal(v, &str) == nil {
							pw.WriteString(strings.NewReplacer("\t", " ", "\n", " ").Replace(str))
						} else {
							pw.Write(v)
						}
					}
				}
				pw.WriteByte('\n')
			}
			if enc != nil {
				if fields == nil {
					enc.Encode(r)
				} else {
					jw.WriteByte('{')
					n := 0
					for _, f := range o.Fields {
						v, ok := fields[f]
						if !ok {
							continue
						}
						if n > 0 {
							jw.WriteByte(',')
						}
						n++
						k, _ := json.Marshal(f)
						jw.Write(k)
						jw.WriteByte(':')
						jw.Write(v)
					}
					jw.WriteString("}\n")
				}
			}
		case <-tick.C:
			flush()
		}
	}
}

// Write queues a record. It blocks when the sinks are slower than the crawl;
// records are never dropped.
func (w *Writer) Write(r *Record) { w.ch <- r }

// Sync returns once every record queued before it has been seen by Tap and
// written to the sinks, and the sinks flushed. The writer keeps running.
func (w *Writer) Sync() {
	ack := make(chan struct{})
	w.ch <- &Record{ack: ack}
	<-ack
}

// Close flushes and stops the writer.
func (w *Writer) Close() {
	w.once.Do(func() { close(w.ch) })
	<-w.done
}

// plainOnce reports whether r's URL has not been printed in the plain list
// yet, and remembers it if r is going to be printed. A URL can have several
// records: turned away as too deep and fetched later, or answered with a
// redirect to itself and then with a page.
func plainOnce(printed map[uint64]struct{}, r *Record) bool {
	if !r.Printable() && r.Disposition != Template {
		return true // not printed anyway; do not remember it
	}
	// By URL alone: the plain list has no method column, and an endpoint
	// found as POST and then asked for with GET is still one line.
	h := fnv.New64a()
	h.Write([]byte(r.URL))
	k := h.Sum64()
	if _, dup := printed[k]; dup {
		return false
	}
	printed[k] = struct{}{}
	return true
}
