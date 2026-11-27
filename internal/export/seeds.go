package export

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// Seed is a URL read from a file another tool wrote.
type Seed struct {
	URL    string
	Method string // "" means GET
}

const maxSeedFile = 512 << 20

// ReadSeeds reads URLs from r. Three formats are recognised: a HAR archive,
// JSON lines with a "url" field (PAUK's records, for one), and plain text
// with one URL per line. Lines that hold no http(s) URL are skipped.
func ReadSeeds(r io.Reader) ([]Seed, error) { return readURLs(r, false) }

// ReadURLs reads every URL in an earlier output, whatever its scheme
// (ws:// and wss:// included), in the formats ReadSeeds knows.
func ReadURLs(r io.Reader) ([]Seed, error) { return readURLs(r, true) }

// IsHAR reports whether head, the start of a file, is that of a HAR archive.
func IsHAR(head []byte) bool {
	t := bytes.TrimLeft(head, " \t\r\n\xef\xbb\xbf")
	return len(t) > 0 && t[0] == '{' && bytes.Contains(head, []byte(`"log"`))
}

func readURLs(r io.Reader, anyScheme bool) ([]Seed, error) {
	appendSeed := func(out []Seed, u, method string) []Seed {
		if anyScheme {
			if u = strings.TrimSpace(u); strings.Contains(u, "://") {
				return append(out, Seed{URL: u})
			}
			return out
		}
		return appendSeed(out, u, method)
	}
	br := bufio.NewReaderSize(io.LimitReader(r, maxSeedFile), 1<<20)
	head, _ := br.Peek(4096)
	if IsHAR(head) {
		var har struct {
			Log struct {
				Entries []struct {
					Request struct {
						Method string `json:"method"`
						URL    string `json:"url"`
					} `json:"request"`
				} `json:"entries"`
			} `json:"log"`
		}
		if err := json.NewDecoder(br).Decode(&har); err != nil {
			return nil, err
		}
		var out []Seed
		for _, e := range har.Log.Entries {
			out = appendSeed(out, e.Request.URL, e.Request.Method)
		}
		return out, nil
	}
	var out []Seed
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] != '{' {
			if f := strings.Fields(line); len(f) > 1 { // a --fields line: the URL is the column with a scheme
				for _, c := range f {
					if strings.Contains(c, "://") {
						line = c
						break
					}
				}
			}
			out = appendSeed(out, line, "")
			continue
		}
		var rec struct {
			URL    string `json:"url"`
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		out = appendSeed(out, rec.URL, rec.Method)
	}
	return out, sc.Err()
}

func appendSeed(out []Seed, u, method string) []Seed {
	u = strings.TrimSpace(u)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return out
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "GET" {
		method = ""
	}
	return append(out, Seed{URL: u, Method: method})
}
