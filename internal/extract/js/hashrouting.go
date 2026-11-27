package jsx

import (
	"bytes"
	"regexp"
)

// Router configuration that routes by the URL fragment (/#/name). Only forms
// an application writes are matched: router libraries carry the names of
// their hash-routing classes and functions whether the application uses them
// or not (@angular/router has HashLocationStrategy, react-router-dom
// HashRouter), so a bare name proves nothing.
var (
	// Options, kept by minifiers because they are property names.
	hashOptionRe = regexp.MustCompile(`\buseHash\s*:\s*(?:!0|true)\b|\bmode\s*:\s*["'\x60]hash["'\x60]|\buseClass\s*:\s*HashLocationStrategy\b`)
	// Calls and compiled JSX elements; a definition of the same name is not a
	// use. Uncompiled JSX (<HashRouter>) is not matched: it reaches browsers
	// only inside library warning strings.
	hashCallRe = regexp.MustCompile(`\b(?:createWebHashHistory|createHashRouter|withHashLocation)\s*\(|\b(?:createElement|jsxs?|jsxDEV)\)?\(\s*HashRouter\b`)
)

// hashRouting reports whether src configures a client router that routes by
// fragment.
func hashRouting(src []byte) bool {
	if hashOptionRe.Match(src) {
		return true
	}
	for _, m := range hashCallRe.FindAllIndex(src, 64) {
		before := bytes.TrimRight(src[max(0, m[0]-12):m[0]], " \t\n*")
		if !bytes.HasSuffix(before, []byte("function")) {
			return true
		}
	}
	return false
}
