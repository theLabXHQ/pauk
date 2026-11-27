// Package discover defines the records that extractors produce and the
// crawler core consumes. It has no dependencies and performs no I/O.
package discover

// Kind says what role a discovered URL plays.
type Kind string

const (
	KindLink      Kind = "link"      // navigation target (a, area, iframe, meta refresh ...)
	KindResource  Kind = "resource"  // img, media, stylesheet, object ...
	KindScript    Kind = "script"    // external JavaScript
	KindForm      Kind = "form"      // form action
	KindRedirect  Kind = "redirect"  // Location header
	KindAPI       Kind = "api"       // request made by code (fetch, XHR, axios ...)
	KindWebSocket Kind = "websocket" // ws:// or wss:// endpoint, EventSource
	KindSourceMap Kind = "sourcemap" // sourceMappingURL
	KindMeta      Kind = "meta"      // robots.txt, sitemap, manifest entries
	KindRoute     Kind = "route"     // client-side route in the URL fragment (#/users)
	KindGraphQL   Kind = "graphql"   // a GraphQL operation; the URL field names it, it is not a location
)

// Confidence says how strong the evidence for a URL is.
type Confidence uint8

const (
	// Inferred: assembled from parts or guessed from a string that looks like a path.
	Inferred Confidence = iota
	// Declared: a complete URL written in markup, a header or a string literal
	// passed to a request sink.
	Declared
	// Observed: the server or a browser actually used it (redirect, captured request).
	Observed
)

func (c Confidence) String() string {
	switch c {
	case Observed:
		return "observed"
	case Declared:
		return "declared"
	}
	return "inferred"
}

// Candidate is one discovered URL with its provenance.
type Candidate struct {
	URL    string // absolute URL, already resolved against the document base
	Method string // "" means GET
	Kind   Kind
	Source string // "html", "js", "json", "comment", "header", "robots", "sitemap"
	Tag    string // element or sink name, e.g. "a", "fetch"
	Attr   string // attribute name, e.g. "href"
	Conf   Confidence
	// Template is true when URL contains {placeholders} for parts that could
	// not be resolved statically. Templates are reported, never fetched.
	Template    bool
	HeaderNames []string // request header names seen at a JS sink
	BodyKeys    []string // top-level body keys seen at a JS sink
	QueryKeys   []string // query parameter names passed at a JS sink (params: {...})
}

// Field is one form control.
type Field struct {
	Name  string
	Type  string
	Value string
	// HTML5 constraints of an input, used to pick a value it accepts. Not
	// written to the output.
	Min    string `json:"-"`
	Max    string `json:"-"`
	MaxLen int    `json:"-"`
}

// Form is a form found in markup. It is reported, not submitted.
type Form struct {
	Action  string // absolute URL
	Method  string // upper case; GET when absent
	Enctype string
	Fields  []Field
	// Labels are what the form's submit controls say (a button's text or
	// value, a submit input's value), named or not: "Log out" on a button
	// with no name is still a logout form. Not written to the output.
	Labels []string `json:"-"`
}

// Result is what an extractor returns for one document.
type Result struct {
	Candidates []Candidate
	Forms      []Form
	// InlineScripts are bodies of <script> elements holding JavaScript, for
	// the JS analyzer.
	InlineScripts [][]byte
	// HashRoutes are the fragments of links such as href="#/users": routes
	// of a client-side application, which resolve to the same document.
	HashRoutes []string
	// Partial is true when extraction stopped early (limit, malformed input).
	Partial bool
	// Base is the document's <base href>, resolved, when it has one.
	Base string
	// Stats for the render-need score.
	TextBytes   int  // visible text outside script/style
	ScriptBytes int  // inline script bytes
	Anchors     int  // number of <a href>
	EmptyMount  bool // an empty #root/#app/#__next style mount element was seen
	NoScriptJS  bool // <noscript> text asks the user to enable JavaScript
}
