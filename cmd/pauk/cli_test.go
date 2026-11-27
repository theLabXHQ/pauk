package main

import (
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestSettingsPrecedence(t *testing.T) {
	mk := func(args ...string) (*flag.FlagSet, *settings, *int, *int, *multi) {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		var conc, depth int
		var inc multi
		fs.IntVar(&conc, "c", 20, "")
		fs.IntVar(&conc, "concurrency", 20, "")
		fs.IntVar(&depth, "depth", 5, "")
		fs.Int("per-host", 8, "")
		fs.Float64("host-rate", 0, "")
		fs.Int("retries", 1, "")
		fs.Bool("obey-robots", false, "")
		fs.Int("render-pages", 4, "")
		fs.Var(&inc, "include", "")
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return fs, newSettings(fs), &conc, &depth, &inc
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	os.WriteFile(cfg, []byte("concurrency: 7\ndepth: 2\n--include:\n  - a\n  - b\n"), 0o600)

	// A flag beats the file even under another spelling; the file beats the
	// profile; the profile beats the default.
	fs, st, conc, depth, inc := mk("-c", "3")
	if err := st.loadFile(cfg); err != nil {
		t.Fatal(err)
	}
	if err := st.applyProfile("polite"); err != nil {
		t.Fatal(err)
	}
	if *conc != 3 || *depth != 2 || strings.Join(*inc, ",") != "a,b" {
		t.Errorf("conc=%d depth=%d include=%v", *conc, *depth, *inc)
	}
	if fs.Lookup("per-host").Value.String() != "1" || fs.Lookup("obey-robots").Value.String() != "true" {
		t.Error("profile values not applied to unset flags")
	}
	_, st, conc, _, _ = mk()
	st.loadFile(cfg)
	st.applyProfile("polite")
	if *conc != 7 {
		t.Errorf("file value lost to the profile: %d", *conc)
	}

	os.WriteFile(cfg, []byte("no-such-flag: 1\n"), 0o600)
	_, st, _, _, _ = mk()
	if err := st.loadFile(cfg); err == nil {
		t.Error("an unknown setting was accepted")
	}
	if err := st.applyProfile("warp"); err == nil {
		t.Error("an unknown profile was accepted")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"10": 10, "2k": 2048, "1.5M": 3 << 19, "2G": 2 << 30, "64MiB": 64 << 20} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := parseSize("many"); err == nil {
		t.Error("bad size accepted")
	}
}

func site(t *testing.T, pages int) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		var b strings.Builder
		for i := 0; i < pages; i++ {
			fmt.Fprintf(&b, `<a href="/p/%d">p</a>`, i)
		}
		fmt.Fprint(w, "<html><body>"+b.String()+"</body></html>")
	})
	mux.HandleFunc("/p/", func(w http.ResponseWriter, r *http.Request) {
		// Strict: a random name that merely starts with a digit is not a page.
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/p/"))
		if err != nil || n < 0 || n >= pages {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "<html><body><p>page %s</p></body></html>", r.URL.Path)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func lines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(strings.ReplaceAll(string(b), "\t", "|"))
}

// A run stopped by its budget saves its settings; 'pauk resume' needs nothing
// but the directory to finish it. Credentials are not in the saved file.
func TestResumeSubcommand(t *testing.T) {
	srv := site(t, 30)
	dir := t.TempDir()
	state, out := filepath.Join(dir, "state"), filepath.Join(dir, "out.txt")
	null, _ := os.Open(os.DevNull)
	defer null.Close()
	old := os.Stdout
	os.Stdout, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer func() { os.Stdout = old }()

	// With the status beside each URL: links left by the budget are listed
	// too, without one, and only requested URLs count here.
	code := dispatch([]string{"-u", srv.URL, "-silent", "-no-known-files", "-state", state, "-o", out, "-max-requests", "8", "-fields", "url,status",
		"-H", "Authorization: Bearer secret-token", "-H", "X-Trace: 1", "-allow-insecure-auth"})
	if code != 1 {
		t.Fatalf("first run: exit %d, want 1 (budget)", code)
	}
	saved, err := os.ReadFile(filepath.Join(state, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "secret-token") || !strings.Contains(string(saved), "X-Trace") || !strings.Contains(string(saved), srv.URL) {
		t.Errorf("saved settings:\n%s", saved)
	}
	fetched := func() map[string]bool {
		got := map[string]bool{}
		for _, l := range lines(t, out) {
			if u, st, ok := strings.Cut(l, "|"); ok && st == "200" {
				got[u] = true
			}
		}
		return got
	}
	first := len(fetched())
	if code := dispatch([]string{"resume", state, "-max-requests", "0"}); code != 0 {
		t.Fatalf("resume: exit %d", code)
	}
	if got := fetched(); len(got) != 31 || first >= 31 {
		t.Errorf("after resume: %d URLs requested (first run %d), want 31", len(got), first)
	}
	if code := dispatch([]string{"resume", filepath.Join(dir, "nothing")}); code != 2 {
		t.Errorf("resume of a missing directory: exit %d", code)
	}
}

func TestFieldsAndReportScope(t *testing.T) {
	srv := site(t, 5)
	dir := t.TempDir()
	out := filepath.Join(dir, "out.txt")
	old := os.Stdout
	os.Stdout, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer func() { os.Stdout = old }()
	if code := dispatch([]string{"-u", srv.URL, "-silent", "-no-known-files", "-o", out, "-fields", "status,url", "-report-scope", `/p/[0-2]$`}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	ls := lines(t, out)
	if len(ls) != 3 {
		t.Fatalf("lines: %v", ls)
	}
	for _, l := range ls {
		if !strings.HasPrefix(l, "200|"+srv.URL+"/p/") {
			t.Errorf("line %q", l)
		}
	}
	if code := dispatch([]string{"-u", srv.URL, "-silent", "-json", "-o", out, "-no-known-files", "-fields", "url,depth"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	b, _ := os.ReadFile(out)
	if first, _, _ := strings.Cut(string(b), "\n"); first != fmt.Sprintf(`{"url":"%s/","depth":0}`, srv.URL) {
		t.Errorf("json line %q", first)
	}
	if code := dispatch([]string{"-u", srv.URL, "-fields", "nope"}); code != 2 {
		t.Errorf("unknown field: exit %d", code)
	}
}

func TestExplainScopeAndDryRun(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	old := os.Stdout
	f, _ := os.CreateTemp(t.TempDir(), "out")
	os.Stdout = f
	defer func() { os.Stdout = old }()
	if code := dispatch([]string{"explain-scope", "-u", "https://app.example.com", "https://api.example.com/x", "https://example.org/"}); code != 1 {
		t.Errorf("explain-scope: exit %d, want 1 (one URL is out)", code)
	}
	if code := dispatch([]string{"-u", srv.URL, "-dry-run", "-profile", "polite", "-H", "Cookie: sid=abc"}); code != 0 {
		t.Errorf("dry run: exit %d", code)
	}
	f.Seek(0, 0)
	b, _ := os.ReadFile(f.Name())
	s := string(b)
	for _, want := range []string{"in-scope  https://api.example.com/x", "out       https://example.org/", "GET " + srv.URL + "/robots.txt  (obeyed)", "Cookie: REDACTED", "per-host = 1"} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "sid=abc") {
		t.Error("a credential was printed")
	}
	if hits != 0 {
		t.Errorf("dry run sent %d requests", hits)
	}
}

// --diff prints only what an earlier output does not hold, and the report
// lists it as new.
func TestDiffShowsOnlyNewURLs(t *testing.T) {
	n := 5
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			i, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/p/"))
			if err != nil || i >= n {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, "<html><body><p>page %d</p></body></html>", i)
			return
		}
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, `<a href="/p/%d">p</a>`, i)
		}
		fmt.Fprintf(w, "<html><body>%s</body></html>", b.String())
	}))
	defer srv.Close()
	dir := t.TempDir()
	first, second, rep := filepath.Join(dir, "1.txt"), filepath.Join(dir, "2.txt"), filepath.Join(dir, "r.md")
	old := os.Stdout
	os.Stdout, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer func() { os.Stdout = old }()
	if code := dispatch([]string{"-u", srv.URL + "/", "-silent", "-no-known-files", "-o", first}); code != 0 {
		t.Fatalf("first run: exit %d", code)
	}
	n = 7
	if code := dispatch([]string{"-u", srv.URL + "/", "-silent", "-no-known-files", "-o", second, "-diff", first, "-report", rep}); code != 0 {
		t.Fatalf("second run: exit %d", code)
	}
	got := lines(t, second)
	if len(got) != 2 || !strings.HasSuffix(got[0], "/p/5") && !strings.HasSuffix(got[0], "/p/6") {
		t.Errorf("new URLs: %v", got)
	}
	r, _ := os.ReadFile(rep)
	if !strings.Contains(string(r), "## New since the previous run (2)") {
		t.Errorf("report:\n%s", r)
	}
}

// A HAR archive holds only what was requested: against the HAR of the same
// crawl, nothing is new, also with images listed unrequested.
func TestDiffAgainstHARComparesRequestedURLs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><a href="/a">a</a><img src="/i/1.png"><img src="/i/2.png"></body></html>`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	har, second := filepath.Join(dir, "1.har"), filepath.Join(dir, "2.txt")
	old := os.Stdout
	os.Stdout, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer func() { os.Stdout = old }()
	if code := dispatch([]string{"-u", srv.URL + "/", "-silent", "-no-known-files", "-har", har}); code != 0 {
		t.Fatalf("first run: exit %d", code)
	}
	if code := dispatch([]string{"-u", srv.URL + "/", "-silent", "-no-known-files", "-o", second, "-diff", har}); code != 0 {
		t.Fatalf("second run: exit %d", code)
	}
	if got := lines(t, second); len(got) != 0 {
		t.Errorf("new against the run's own HAR: %v", got)
	}
}
