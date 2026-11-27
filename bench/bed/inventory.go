package bed

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/url"
	"strconv"
	"strings"
)

// Entries iterates over the inventory without materialising it: first the
// fixed entries (structure, techniques, traps), then the tree in index order.
func (s *Site) Entries() iter.Seq[Entry] {
	return func(yield func(Entry) bool) {
		for _, e := range s.fixed {
			if !yield(e) {
				return
			}
		}
		for i := range s.pages {
			if !yield(Entry{Path: "/p/" + strconv.Itoa(i) + ".html", Technique: TechTree, Kind: KindPage}) {
				return
			}
		}
	}
}

// Inventory returns every valid URL of the site. For very large sites prefer
// Entries or WriteInventory, which do not hold the whole list in memory.
func (s *Site) Inventory() []Entry {
	out := make([]Entry, 0, len(s.fixed)+s.pages)
	for e := range s.Entries() {
		out = append(out, e)
	}
	return out
}

// WriteInventory streams the inventory to w as a JSON array, one entry per
// line.
func (s *Site) WriteInventory(w io.Writer) error { return WriteEntries(w, s.Entries()) }

// WriteEntries streams entries to w as a JSON array, one entry per line: the
// inventory format every bed shares.
func WriteEntries(w io.Writer, entries iter.Seq[Entry]) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	bw.WriteString("[\n")
	first := true
	for e := range entries {
		if !first {
			bw.WriteString(",\n")
		}
		first = false
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := bw.Write(line); err != nil {
			return err
		}
	}
	bw.WriteString("\n]\n")
	return bw.Flush()
}

// ReadInventory reads an inventory written by WriteInventory.
func ReadInventory(r io.Reader) ([]Entry, error) {
	dec := json.NewDecoder(bufio.NewReader(r))
	if tok, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("inventory: %w", err)
	} else if tok != json.Delim('[') {
		return nil, fmt.Errorf("inventory: expected a JSON array, found %v", tok)
	}
	var out []Entry
	for dec.More() {
		var e Entry
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("inventory: entry %d: %w", len(out), err)
		}
		out = append(out, e)
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("inventory: %w", err)
	}
	return out, nil
}

// Canonical returns the comparison key of a path with optional ?query and
// #fragment: the path as given ("/" if empty), then "?" and the query with
// its parameters in their original order and a uniform percent-encoding. The
// fragment and an empty query are dropped. The handler, the trap predicate
// and the scorer all compare URLs through this function.
func Canonical(uri string) string {
	if i := strings.IndexByte(uri, '#'); i >= 0 {
		uri = uri[:i]
	}
	path, query, hasQuery := strings.Cut(uri, "?")
	if path == "" {
		path = "/"
	}
	if !hasQuery {
		return path
	}
	if query = canonicalQuery(query); query == "" {
		return path
	}
	return path + "?" + query
}

// canonicalQuery re-encodes every key and value of a raw query uniformly,
// keeping parameter order and dropping empty parameters.
func canonicalQuery(raw string) string {
	if raw == "" {
		return ""
	}
	var sb strings.Builder
	for part := range strings.SplitSeq(raw, "&") {
		if part == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteByte('&')
		}
		key, value, hasValue := strings.Cut(part, "=")
		sb.WriteString(reencode(key))
		if hasValue {
			sb.WriteByte('=')
			sb.WriteString(reencode(value))
		}
	}
	return sb.String()
}

func reencode(s string) string {
	if u, err := url.QueryUnescape(s); err == nil {
		s = u
	}
	return url.QueryEscape(s)
}
