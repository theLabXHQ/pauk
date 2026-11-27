package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/theLabXHQ/pauk/internal/fetch"
)

// settings applies values to flags from sources weaker than the command
// line: a value is taken only for a flag that no stronger source has set.
type settings struct {
	fs  *flag.FlagSet
	set map[flag.Value]bool // by value, so that -c and --concurrency are one setting
}

func newSettings(fs *flag.FlagSet) *settings {
	s := &settings{fs: fs, set: map[flag.Value]bool{}}
	fs.Visit(func(f *flag.Flag) { s.set[f.Value] = true })
	return s
}

// apply sets one flag from a weaker source. Lists replace nothing: a list
// flag given on the command line keeps only the command line's values.
func (s *settings) apply(name string, vals []string, src string) error {
	f := s.fs.Lookup(name)
	if f == nil {
		return fmt.Errorf("%s: unknown setting %q", src, name)
	}
	if s.set[f.Value] {
		return nil
	}
	for _, v := range vals {
		if err := s.fs.Set(name, v); err != nil {
			return fmt.Errorf("%s: %s: %v", src, name, err)
		}
	}
	return nil
}

// mark records that every flag set so far came from a source that later,
// weaker sources must not override.
func (s *settings) mark() { s.fs.Visit(func(f *flag.Flag) { s.set[f.Value] = true }) }

// loadFile applies a YAML file whose keys are flag names (long or short,
// with or without leading dashes) and whose values are scalars or lists.
func (s *settings) loadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := yaml.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("%s: %v", path, err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var vals []string
		switch v := m[k].(type) {
		case []any:
			for _, x := range v {
				vals = append(vals, fmt.Sprint(x))
			}
		case nil:
			continue
		case map[string]any:
			return fmt.Errorf("%s: %s: a setting cannot be a mapping", path, k)
		default:
			vals = []string{fmt.Sprint(v)}
		}
		if err := s.apply(strings.TrimLeft(k, "-"), vals, path); err != nil {
			return err
		}
	}
	s.mark()
	return nil
}

// profiles are named presets. They are the weakest source after the built-in
// defaults.
var profiles = map[string]map[string]string{
	"default": {},
	// For targets that must not notice the crawl as load.
	"polite": {"concurrency": "4", "per-host": "1", "host-rate": "1", "retries": "2", "obey-robots": "true", "render-pages": "1"},
	// For targets known to cope.
	"fast": {"concurrency": "64", "per-host": "24", "render-pages": "8"},
	// For test beds on the local machine: private addresses allowed, no
	// politeness.
	"lab": {"concurrency": "64", "per-host": "32", "allow-private": "true", "no-adaptive": "true", "retries": "0"},
}

func (s *settings) applyProfile(name string) error {
	if name == "" {
		return nil
	}
	p, ok := profiles[name]
	if !ok {
		return fmt.Errorf("unknown profile %q (polite, default, fast, lab)", name)
	}
	for k, v := range p {
		if err := s.apply(k, []string{v}, "profile "+name); err != nil {
			return err
		}
	}
	s.mark()
	return nil
}

// effective lists every flag that differs from its default, for --dry-run.
// Header values that carry credentials are not shown.
func (s *settings) effective() []string {
	var out []string
	seen := map[flag.Value]bool{}
	s.fs.Visit(func(f *flag.Flag) {
		if seen[f.Value] {
			return
		}
		seen[f.Value] = true
		v := f.Value.String()
		if m, ok := f.Value.(*multi); ok {
			v = strings.Join(redact(f.Name, *m), ", ")
		}
		out = append(out, f.Name+" = "+v)
	})
	if len(out) == 0 {
		out = append(out, "(all defaults)")
	}
	return out
}

func redact(name string, vals []string) []string {
	if name != "H" {
		return vals
	}
	out := make([]string, len(vals))
	for i, h := range vals {
		k, _, _ := strings.Cut(h, ":")
		if fetch.Sensitive(strings.TrimSpace(k)) {
			h = strings.TrimSpace(k) + ": REDACTED"
		}
		out[i] = h
	}
	return out
}

// save writes the settings of this run to dir/config.yaml, for 'pauk
// resume'. Credentials are left out: a resumed run takes them from the
// environment or the command line again.
func (s *settings) save(dir string, seeds []string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	m := map[string]any{}
	seen := map[flag.Value]bool{}
	s.fs.Visit(func(f *flag.Flag) {
		if seen[f.Value] {
			return
		}
		seen[f.Value] = true
		switch f.Name {
		case "state", "config", "profile", "u", "url", "l", "list", "dry-run", "version", "cpuprofile", "debug-addr":
			return
		}
		if mv, ok := f.Value.(*multi); ok {
			var keep []string
			for _, v := range *mv {
				if f.Name == "H" {
					if k, _, _ := strings.Cut(v, ":"); fetch.Sensitive(strings.TrimSpace(k)) {
						continue
					}
				}
				keep = append(keep, v)
			}
			if len(keep) > 0 {
				m[f.Name] = keep
			}
			return
		}
		v := f.Value.String()
		if f.Name == "proxy" && strings.Contains(v, "@") {
			return // may hold a password
		}
		m[f.Name] = v
	})
	m["u"] = seeds
	b, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	head := "# Settings of the run that owns this directory; read by 'pauk resume'.\n# Credentials are not stored here.\n"
	return os.WriteFile(filepath.Join(dir, "config.yaml"), append([]byte(head), b...), 0o600)
}

// parseSize reads a byte count with an optional K, M or G suffix.
func parseSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "I")
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "K"):
		mult, s = 1<<10, s[:len(s)-1]
	case strings.HasSuffix(s, "M"):
		mult, s = 1<<20, s[:len(s)-1]
	case strings.HasSuffix(s, "G"):
		mult, s = 1<<30, s[:len(s)-1]
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("bad size %q", s)
	}
	return int64(f * float64(mult)), nil
}
