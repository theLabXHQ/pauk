package simhash

// startTags calls fn with the lower-cased name of each start tag of an HTML
// document, in order, as golang.org/x/net/html's tokenizer would report them
// (comments, doctypes, end tags and the text of raw-text elements are not
// tags), until fn returns false. It allocates nothing: the fingerprint is
// taken for every page, and the tokenizer's buffers had been a third of all
// bytes allocated on the multi-host bed.
func startTags(b []byte, fn func(name []byte) bool) {
	var nameBuf [32]byte
	i, n := 0, len(b)
	for i < n {
		lt := indexByteFrom(b, i, '<')
		if lt < 0 || lt+1 >= n {
			return
		}
		i = lt + 1
		c := b[i]
		switch {
		case c == '!':
			if i+2 < n && b[i+1] == '-' && b[i+2] == '-' {
				i = commentEnd(b, i+3)
			} else {
				i = skipTo(b, i, '>')
			}
		case c == '?':
			i = skipTo(b, i, '>')
		case c == '/':
			if i+1 < n && isLetter(b[i+1]) {
				i = tagEnd(b, i+1)
			} else {
				i = skipTo(b, i, '>')
			}
		case isLetter(c):
			j := i
			for j < n && !isSpace(b[j]) && b[j] != '/' && b[j] != '>' {
				j++
			}
			if j >= n {
				return // a tag cut off at the end is not reported
			}
			name := nameBuf[:0]
			for k := i; k < j; k++ {
				ch := b[k]
				if ch >= 'A' && ch <= 'Z' {
					ch += 'a' - 'A'
				}
				if len(name) < len(nameBuf) {
					name = append(name, ch)
				} else {
					name = append(name, ch) // a long name: leaves nameBuf
				}
			}
			end := tagEnd(b, j)
			if end > n {
				return
			}
			if !fn(name) {
				return
			}
			i = end
			if raw := rawEnd(b, i, name); raw >= 0 {
				i = raw
			}
		default:
			// "<" followed by anything else is text.
		}
	}
}

func isLetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r' }

func indexByteFrom(b []byte, from int, c byte) int {
	for k := from; k < len(b); k++ {
		if b[k] == c {
			return k
		}
	}
	return -1
}

// skipTo returns the index after the next c at or after from, or len(b).
func skipTo(b []byte, from int, c byte) int {
	if k := indexByteFrom(b, from, c); k >= 0 {
		return k + 1
	}
	return len(b)
}

// commentEnd returns the index after the comment whose body starts at from
// ("<!--" already read): "-->", "--!>", or an immediate ">" / "->".
func commentEnd(b []byte, from int) int {
	n := len(b)
	if from < n && b[from] == '>' {
		return from + 1
	}
	if from+1 < n && b[from] == '-' && b[from+1] == '>' {
		return from + 2
	}
	for k := from; k < n; k++ {
		if b[k] != '-' {
			continue
		}
		if k+2 < n && b[k+1] == '-' && b[k+2] == '>' {
			return k + 3
		}
		if k+3 < n && b[k+1] == '-' && b[k+2] == '!' && b[k+3] == '>' {
			return k + 4
		}
	}
	return n
}

// tagEnd reads the attributes of a tag from j (just after its name) and
// returns the index after its closing ">", or len(b)+1 when the document
// ends inside the tag. A quoted attribute value may hold ">".
func tagEnd(b []byte, j int) int {
	n := len(b)
	for {
		for j < n && (isSpace(b[j]) || b[j] == '/') {
			j++
		}
		if j >= n {
			return n + 1
		}
		if b[j] == '>' {
			return j + 1
		}
		// The attribute name: its first byte may be anything but space,
		// "/" or ">" (even "=").
		j++
		for j < n && !isSpace(b[j]) && b[j] != '/' && b[j] != '>' && b[j] != '=' {
			j++
		}
		for j < n && isSpace(b[j]) {
			j++
		}
		if j >= n {
			return n + 1
		}
		if b[j] != '=' {
			continue
		}
		j++
		for j < n && isSpace(b[j]) {
			j++
		}
		if j >= n {
			return n + 1
		}
		if q := b[j]; q == '"' || q == '\'' {
			k := indexByteFrom(b, j+1, q)
			if k < 0 {
				return n + 1
			}
			j = k + 1
			continue
		}
		for j < n && !isSpace(b[j]) && b[j] != '>' {
			j++
		}
	}
}

var rawText = map[string]bool{"iframe": true, "noembed": true, "noframes": true, "noscript": true, "plaintext": true,
	"script": true, "style": true, "textarea": true, "title": true, "xmp": true}

// rawEnd returns where scanning resumes after the text of a raw-text
// element that starts at i, or -1 when name is not one.
func rawEnd(b []byte, i int, name []byte) int {
	if !rawText[string(name)] {
		return -1
	}
	if string(name) == "plaintext" {
		return len(b)
	}
	n := len(b)
	for k := i; k < n; k++ {
		if b[k] != '<' || k+1 >= n || b[k+1] != '/' {
			continue
		}
		e := k + 2
		if e+len(name) > n {
			return n
		}
		match := true
		for m := 0; m < len(name); m++ {
			if b[e+m]|0x20 != name[m] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		if a := e + len(name); a == n || isSpace(b[a]) || b[a] == '/' || b[a] == '>' {
			return k // the end tag is read as an end tag
		}
	}
	return n
}
