package htmlx

import "github.com/theLabXHQ/pauk/internal/discover"

// tagID identifies elements that need more than the attribute table.
type tagID uint8

const (
	tOther tagID = iota
	tA
	tBase
	tLink
	tMeta
	tScript
	tForm
	tInput
	tButton
	tSelect
	tOption
	tTextarea
	tIframe
)

// rawKind says how the Text token following a raw-text start tag is handled.
type rawKind uint8

const (
	rawNone        rawKind = iota
	rawIgnore              // iframe fallback text, script body next to a src
	rawScriptJS            // JavaScript: delivered to Result.InlineScripts
	rawJSON                // JSON by declared type
	rawJSONMaybe           // JSON guessed from the element id; JavaScript if it does not decode
	rawImportMap           // <script type=importmap>
	rawMarkup              // noframes, noembed, template-typed scripts: re-tokenized
	rawNoscript            // re-tokenized, and checked for an "enable JavaScript" phrase
	rawStyle               // CSS: url(...) and @import
	rawTextarea            // default value of the current textarea field
	rawVisibleText         // title, xmp, plaintext: counted as text
)

// attrMode says how an attribute value is split into references.
type attrMode uint8

const (
	modeURL       attrMode = iota // one reference
	modeSrcset                    // HTML "parse a srcset attribute"
	modeSpaceList                 // space-separated references (ping, object archive)
	modeCommaList                 // comma-separated references (applet archive)
	modeSpecial                   // handled by element-specific code, skipped by the table loop
)

type attrRule struct {
	name   string // attribute name, reported as Candidate.Attr
	kind   discover.Kind
	mode   attrMode
	method string // request method for htmx attributes
	guard  bool   // value must pass plausibleRef (non-standard attributes)
}

type tagInfo struct {
	name  string
	id    tagID
	raw   rawKind
	attrs map[string]attrRule
}

func rules(rs ...attrRule) map[string]attrRule {
	m := make(map[string]attrRule, len(rs))
	for _, r := range rs {
		m[r.name] = r
	}
	return m
}

func ru(name string, kind discover.Kind) attrRule { return attrRule{name: name, kind: kind} }
func rm(name string, kind discover.Kind, mode attrMode) attrRule {
	return attrRule{name: name, kind: kind, mode: mode}
}

const (
	kL = discover.KindLink
	kR = discover.KindResource
	kS = discover.KindScript
	kF = discover.KindForm
	kM = discover.KindMeta
	kA = discover.KindAPI
)

// tags is the (tag, attribute) -> Kind table. Elements listed without
// attributes are present because they need element-specific handling or
// introduce raw text.
var tags = func() map[string]*tagInfo {
	list := []*tagInfo{
		{name: "a", id: tA, attrs: rules(ru("href", kL), rm("ping", kL, modeSpaceList), ru("xlink:href", kL))},
		{name: "area", attrs: rules(ru("href", kL), rm("ping", kL, modeSpaceList))},
		{name: "base", id: tBase, attrs: rules(rm("href", kL, modeSpecial))},
		{name: "link", id: tLink, attrs: rules(rm("href", kL, modeSpecial), rm("imagesrcset", kR, modeSrcset))},
		{name: "script", id: tScript, attrs: rules(ru("src", kS), ru("href", kS), ru("xlink:href", kS))},
		{name: "img", attrs: rules(ru("src", kR), rm("srcset", kR, modeSrcset), ru("dynsrc", kR), ru("lowsrc", kR))},
		{name: "source", attrs: rules(ru("src", kR), rm("srcset", kR, modeSrcset))},
		{name: "video", attrs: rules(ru("src", kR), ru("poster", kR))},
		{name: "audio", attrs: rules(ru("src", kR))},
		{name: "track", attrs: rules(ru("src", kR))},
		{name: "embed", attrs: rules(ru("src", kR))},
		{name: "iframe", id: tIframe, raw: rawIgnore, attrs: rules(ru("src", kL), rm("srcdoc", kL, modeSpecial))},
		{name: "frame", attrs: rules(ru("src", kL))},
		{name: "object", attrs: rules(ru("data", kR), ru("codebase", kR), rm("archive", kR, modeSpaceList))},
		{name: "applet", attrs: rules(ru("codebase", kR), rm("archive", kR, modeCommaList))},
		{name: "form", id: tForm, attrs: rules(rm("action", kF, modeSpecial))},
		{name: "input", id: tInput, attrs: rules(ru("src", kR), rm("formaction", kF, modeSpecial))},
		{name: "button", id: tButton, attrs: rules(rm("formaction", kF, modeSpecial))},
		{name: "select", id: tSelect},
		{name: "option", id: tOption},
		{name: "textarea", id: tTextarea, raw: rawTextarea},
		{name: "isindex", attrs: rules(ru("action", kF))},
		{name: "import", attrs: rules(ru("implementation", kL))},
		{name: "blockquote", attrs: rules(ru("cite", kL))},
		{name: "q", attrs: rules(ru("cite", kL))},
		{name: "del", attrs: rules(ru("cite", kL))},
		{name: "ins", attrs: rules(ru("cite", kL))},
		{name: "body", attrs: rules(ru("background", kR))},
		{name: "table", attrs: rules(ru("background", kR))},
		{name: "td", attrs: rules(ru("background", kR))},
		{name: "th", attrs: rules(ru("background", kR))},
		{name: "html", attrs: rules(ru("manifest", kM))},
		{name: "meta", id: tMeta},
		// SVG (the tokenizer lower-cases names and has no namespace notion).
		{name: "image", attrs: rules(ru("href", kR), ru("xlink:href", kR), ru("src", kR), rm("srcset", kR, modeSrcset))},
		{name: "use", attrs: rules(ru("href", kR), ru("xlink:href", kR))},
		{name: "feimage", attrs: rules(ru("href", kR), ru("xlink:href", kR))},
		// Raw-text elements.
		{name: "style", raw: rawStyle},
		{name: "noscript", raw: rawNoscript},
		{name: "noframes", raw: rawMarkup},
		{name: "noembed", raw: rawMarkup},
		{name: "title", raw: rawVisibleText},
		{name: "xmp", raw: rawVisibleText},
		{name: "plaintext", raw: rawVisibleText},
	}
	t := make(map[string]*tagInfo, len(list))
	for _, ti := range list {
		t[ti.name] = ti
	}
	return t
}()

// globalAttrs apply to every element that has no tag-specific rule for the
// attribute.
var globalAttrs = func() map[string]attrRule {
	g := map[string]attrRule{}
	add := func(kind discover.Kind, mode attrMode, names ...string) {
		for _, n := range names {
			g[n] = attrRule{name: n, kind: kind, mode: mode, guard: true}
		}
	}
	add(kL, modeURL, "data-href", "data-url", "data-link", "data-action", "data-target-url", "longdesc", "ng-href",
		// href / xlink:href on elements outside the table (custom elements, other SVG).
		"href", "xlink:href")
	add(kR, modeURL, "data-src", "data-original", "data-lazy-src", "data-background", "data-poster", "ng-src", "src")
	add(kR, modeSrcset, "data-srcset")
	for _, h := range []struct{ verb, method string }{
		{"get", ""}, {"post", "POST"}, {"put", "PUT"}, {"patch", "PATCH"}, {"delete", "DELETE"},
	} {
		for _, p := range []string{"hx-", "data-hx-"} {
			n := p + h.verb
			g[n] = attrRule{name: n, kind: kA, method: h.method}
		}
	}
	return g
}()

// noHeuristic lists attributes never fed to the generic value heuristic.
var noHeuristic = func() map[string]struct{} {
	s := map[string]struct{}{}
	for _, n := range []string{
		"class", "id", "style", "content", "name", "type", "rel", "alt", "title", "placeholder",
		"label", "lang", "usemap", "srcdoc", "pattern", "d", "itemtype", "vocab", "typeof", "prefix",
		"profile", "integrity", "nonce", "xml:base", "xml:lang", "version", "classid", "codetype",
	} {
		s[n] = struct{}{}
	}
	return s
}()

// metaURLProps are <meta name|property|itemprop> values whose content is a URL.
var metaURLProps = map[string]discover.Kind{
	"og:url": kL, "og:see_also": kL, "twitter:url": kL, "twitter:player": kL, "al:web:url": kL,
	"msapplication-starturl": kL,
	"og:image":               kR, "og:image:url": kR, "og:image:secure_url": kR,
	"og:video": kR, "og:video:url": kR, "og:video:secure_url": kR,
	"og:audio": kR, "og:audio:url": kR, "og:audio:secure_url": kR,
	"twitter:image": kR, "twitter:image:src": kR, "twitter:player:stream": kR,
	"msapplication-tileimage": kR, "msapplication-square70x70logo": kR, "msapplication-square150x150logo": kR,
	"msapplication-wide310x150logo": kR, "msapplication-square310x310logo": kR, "thumbnail": kR,
	"msapplication-config": kM,
}

// hydrationIDs are ids of untyped <script> elements that usually hold JSON.
var hydrationIDs = map[string]struct{}{
	"__NEXT_DATA__": {}, "__NUXT_DATA__": {}, "__APOLLO_STATE__": {}, "__INITIAL_STATE__": {},
	"__PRELOADED_STATE__": {}, "__REMIX_CONTEXT__": {}, "__NEXT_ROUTER_DATA__": {},
}

// inputTypes interns common control types so that fields do not allocate one.
var inputTypes = func() map[string]string {
	t := map[string]string{}
	for _, n := range []string{
		"text", "hidden", "password", "submit", "checkbox", "radio", "email", "search", "file", "button",
		"reset", "image", "number", "tel", "url", "date", "datetime-local", "time", "month", "week", "color", "range",
	} {
		t[n] = n
	}
	return t
}()
