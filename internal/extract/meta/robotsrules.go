package meta

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
	"time"
)

// Rules are the robots.txt rules that apply to one user agent.
type Rules struct {
	rules []robotsRule
	// Delay is the Crawl-delay of the group, or 0.
	Delay time.Duration
}

type robotsRule struct {
	pat   string
	allow bool
}

// ParseRobots returns the rules of the group that names agent (a product
// token such as "pauk", matched without regard to case), or of the "*"
// group when no group names it. A file without a matching group allows
// everything.
func ParseRobots(body []byte, agent string) *Rules {
	agent = strings.ToLower(agent)
	type group struct {
		agents []string
		r      Rules
	}
	var groups []*group
	var cur *group
	inAgents := false
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 0; sc.Scan() && n < 20000; n++ {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:i]))
		val := strings.TrimSpace(line[i+1:])
		switch key {
		case "user-agent":
			if !inAgents || cur == nil {
				cur = &group{}
				groups = append(groups, cur)
			}
			inAgents = true
			cur.agents = append(cur.agents, strings.ToLower(val))
		case "allow", "disallow":
			inAgents = false
			if cur == nil || val == "" {
				continue // an empty Disallow allows everything
			}
			cur.r.rules = append(cur.r.rules, robotsRule{pat: val, allow: key == "allow"})
		case "crawl-delay":
			inAgents = false
			if cur != nil {
				if f, err := strconv.ParseFloat(val, 64); err == nil && f > 0 && f <= 120 {
					cur.r.Delay = time.Duration(f * float64(time.Second))
				}
			}
		default:
			// Sitemap and unknown lines do not end a group.
		}
	}
	var star *Rules
	for _, g := range groups {
		for _, a := range g.agents {
			if a == "*" {
				if star == nil {
					star = &g.r
				}
			} else if a != "" && strings.Contains(agent, a) {
				return &g.r
			}
		}
	}
	if star != nil {
		return star
	}
	return &Rules{}
}

// Allowed reports whether the path (with its query, if any) may be requested.
// The longest matching rule decides; on a tie, Allow wins.
func (r *Rules) Allowed(path string) bool {
	if r == nil || len(r.rules) == 0 {
		return true
	}
	if path == "" {
		path = "/"
	}
	best, allow := -1, true
	for _, ru := range r.rules {
		if !robotsMatch(ru.pat, path) {
			continue
		}
		if n := len(ru.pat); n > best || (n == best && ru.allow) {
			best, allow = n, ru.allow
		}
	}
	return allow
}

// robotsMatch matches a robots pattern: a prefix, with * for any run of
// characters and a final $ for the end of the path.
func robotsMatch(pat, s string) bool {
	end := strings.HasSuffix(pat, "$")
	if end {
		pat = pat[:len(pat)-1]
	}
	parts := strings.Split(pat, "*")
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for k, p := range parts[1:] {
		last := k == len(parts)-2
		if last && end {
			return strings.HasSuffix(s, p)
		}
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return !end || s == "" || len(parts) > 1
}
