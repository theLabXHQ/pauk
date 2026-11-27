// Command pauk is a web crawler for authorized security reconnaissance.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/theLabXHQ/pauk/internal/engine"
	"github.com/theLabXHQ/pauk/internal/export"
	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/render"
	"github.com/theLabXHQ/pauk/internal/report"
	"github.com/theLabXHQ/pauk/internal/scope"
)

// version is set at release time with -ldflags "-X main.version=..."
var version = "0.1.0"

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

func main() { os.Exit(dispatch(os.Args[1:])) }

// dispatch selects the subcommand. Without one, pauk crawls.
func dispatch(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "crawl":
			return run(args[1:], "", false)
		case "resume":
			if len(args) < 2 || strings.HasPrefix(args[1], "-") {
				fmt.Fprintln(os.Stderr, "usage: pauk resume <state-dir> [flags]")
				return 2
			}
			return run(args[2:], args[1], false)
		case "explain-scope":
			return run(args[1:], "", true)
		case "browser":
			return browserCmd(args[1:])
		case "version":
			fmt.Println("pauk", version)
			return 0
		case "help":
			return run([]string{"-h"}, "", false)
		}
	}
	return run(args, "", false)
}

// run is the crawl command. resumeDir, when set, is a state directory whose
// saved settings are loaded first. With explain, the positional arguments
// are URLs to judge against the scope, and nothing is requested.
func run(args []string, resumeDir string, explain bool) int {
	fs := flag.NewFlagSet("pauk", flag.ContinueOnError)
	var (
		urls, lists, includes, excludes, headers, cidrs multi
		cfg                                             engine.Config
		scopeMode, outFile, proxy                       string
		jsonOut, silent, showVersion, noKnown, noInfer  bool
		noSoft, noMaps, summaryJSON                     bool
		maxBodyKB                                       int64
		timeoutS, maxTimeS, memMB                       int
		seedFiles                                       multi
		harFile, openapiFile, authFlow                  string
		harBodies, openapiAll, templates                bool
		cpuProfile                                      string
		matchStatus, filterStatus, matchRegex           string
		filterRegex, matchExt, filterExt                string
		configFile, profile, forms, fields, maxBytes    string
		debugAddr, passive                              string
		reportScope                                     multi
		dryRun, formsGET                                bool
		formValues, cookieFile                          string
		budgetMB, frontierMem                           int
		delay                                           time.Duration
		sourcemaps                                      string
		noColor, fullHelp                               bool
		reportFile, diffFile                            string
		mineParams                                      bool
		mineMax                                         int
	)
	fs.StringVar(&configFile, "config", defaultConfig(), "YAML file of settings; keys are the long flag names (default: $PAUK_CONFIG, else ~/.config/pauk/config.yaml if it exists)")
	fs.StringVar(&profile, "profile", "", "preset: polite, default, fast, lab")
	fs.BoolVar(&dryRun, "dry-run", false, "print the effective settings and what would be requested first; send nothing")
	fs.Var(&reportScope, "report-scope", "regexp of URLs to write to the output; everything in scope is still crawled (repeatable)")
	fs.StringVar(&fields, "fields", "", "write only these record fields, comma-separated (e.g. url,status,kind); plain output becomes tab-separated")
	fs.StringVar(&debugAddr, "debug-addr", "", "serve pprof and live counters on this address (e.g. 127.0.0.1:6060)")
	fs.Var(&urls, "u", "target URL (repeatable)")
	fs.Var(&urls, "url", "target URL (repeatable)")
	fs.Var(&lists, "l", "file with target URLs, one per line (repeatable; - for stdin)")
	fs.Var(&lists, "list", "file with target URLs, one per line (repeatable; - for stdin)")

	fs.StringVar(&scopeMode, "scope", "rdn", "scope: rdn (registrable domain), host, origin, prefix (the seed's origin and directory)")
	fs.Var(&includes, "include", "regexp of URLs to treat as in scope (repeatable)")
	fs.Var(&excludes, "exclude", "regexp of URLs never to request (repeatable)")

	fs.IntVar(&cfg.MaxDepth, "d", 5, "maximum link depth")
	fs.IntVar(&cfg.MaxDepth, "depth", 5, "maximum link depth")
	fs.Int64Var(&cfg.MaxRequests, "max-requests", 0, "stop after this many requests (0 = unlimited)")
	fs.IntVar(&maxTimeS, "max-time", 0, "stop after this many seconds (0 = unlimited)")
	fs.Int64Var(&maxBodyKB, "max-body", 4096, "read at most this many KiB of each response")
	fs.IntVar(&budgetMB, "memory-budget", 0, "memory budget in MiB for the pauk process: bounds the queue held in memory, response bytes in flight and, under pressure, concurrency (0 = none)")
	fs.IntVar(&memMB, "memory-limit", 0, "soft limit in MiB for the Go heap only (0 = none); prefer --memory-budget")
	fs.IntVar(&frontierMem, "frontier-memory", 0, "queued URLs kept in memory before the rest waits on disk (0 = 250000, or a quarter of the memory budget)")
	fs.StringVar(&maxBytes, "max-bytes", "", "stop after this much response data (e.g. 500M, 2G)")
	fs.Int64Var(&cfg.MaxPerHost, "max-requests-per-host", 0, "requests per host (0 = unlimited)")
	fs.IntVar(&cfg.ParamCap, "param-cap", 200, "requests per path and parameter-name set (0 = unlimited)")

	fs.IntVar(&cfg.TemplateCap, "template-cap", 0, "pages fetched per path template (/item/{int}) once its pages proved alike and led nowhere new (0 = unlimited)")

	fs.IntVar(&cfg.Concurrency, "c", 20, "concurrent requests")
	fs.IntVar(&cfg.Concurrency, "concurrency", 20, "concurrent requests")
	fs.IntVar(&cfg.PerHostConc, "per-host", 8, "concurrent requests per host")
	fs.Float64Var(&cfg.Rate, "rate", 0, "maximum requests per second overall (0 = unlimited)")
	fs.Float64Var(&cfg.HostRate, "host-rate", 0, "maximum requests per second per host (0 = unlimited)")
	fs.DurationVar(&delay, "delay", 0, "pause between two requests to one host (e.g. 500ms); the same as a --host-rate")
	fs.IntVar(&timeoutS, "timeout", 15, "request timeout in seconds")
	fs.IntVar(&cfg.Retries, "retries", 3, "retries after a transport failure (a dropped connection, a cut body, a timeout)")
	fs.StringVar(&cfg.Strategy, "strategy", "bfs", "crawl order: bfs, dfs, random, novelty (new URL shapes and parameter names first), surface (parameters, forms and API-like paths first)")
	fs.IntVar(&cfg.PerIPConc, "per-ip", 0, "concurrent requests per server address, over all hosts on it (0 = unlimited)")
	fs.Float64Var(&cfg.IPRate, "ip-rate", 0, "maximum requests per second per server address (0 = unlimited)")
	fs.BoolVar(&cfg.NoAdaptive, "no-adaptive", false, "do not lower a host's concurrency when its answers slow down")
	fs.BoolVar(&cfg.ObeyRobots, "obey-robots", false, "do not request what robots.txt disallows, and honour its Crawl-delay")
	fs.DurationVar(&cfg.MaxCrawlDelay, "max-crawl-delay", 2*time.Second, "cap a robots.txt Crawl-delay at this (0 = honour it in full); disallow rules are always obeyed")
	fs.Int64Var(&cfg.Seed, "seed", 1, "seed for the random strategy")

	fs.StringVar(&cfg.JS, "js", "full", "JavaScript analysis: off, scan (strings only), full (AST)")
	fs.BoolVar(&noKnown, "no-known-files", false, "do not request robots.txt and sitemap.xml")
	fs.BoolVar(&noInfer, "no-inferred", false, "report but do not request URLs inferred from strings")
	fs.StringVar(&cfg.Wordlist, "wordlist", "", "content discovery: builtin (about 200 common paths) or a file of paths, asked for at each host's root and under each API base found; answers are judged against a made-up name")
	fs.BoolVar(&cfg.NoRealtime, "no-realtime", false, "do not listen to WebSocket and event-stream endpoints for the URLs a server sends on connect")
	fs.BoolVar(&cfg.NoMethodProbe, "no-method-probe", false, "do not send a GET to the URL of an endpoint that was found with another method")
	fs.BoolVar(&noSoft, "no-soft404", false, "disable soft-404 probing")
	fs.BoolVar(&noMaps, "no-sourcemaps", false, "do not fetch referenced source maps")
	fs.StringVar(&sourcemaps, "sourcemaps", "guess", "source maps: off, referenced (only those a script names), guess (also try <script>.map next to scripts that name none)")
	fs.BoolVar(&cfg.NoExternalJS, "no-external-js", false, "do not fetch scripts that in-scope pages load from other hosts")
	fs.BoolVar(&cfg.Climb, "climb", false, "also request the parent directories of every page found")
	fs.BoolVar(&cfg.APIDocs, "api-docs", false, "request common API description paths (/openapi.json, /swagger.json ...)")
	fs.StringVar(&forms, "forms", "none", "form submission: none, get (each GET form once, with its default values), all (POST forms too; this changes state on the target)")
	fs.BoolVar(&formsGET, "forms-get", false, "same as --forms get")
	fs.StringVar(&formValues, "form-values", "", "file of form field values, 'name=value' per line: a field named so, or whose name contains it, is submitted with that value")
	fs.BoolVar(&cfg.GraphQLIntrospect, "graphql-introspect", false, "send the introspection query (a POST) to GraphQL endpoints found, and list their operations")
	fs.StringVar(&passive, "passive", "", "also ask public archives for URLs of the target hosts: wayback, commoncrawl (comma-separated); the target's name is sent to them")
	fs.IntVar(&cfg.PassiveMax, "passive-max", 5000, "URLs taken from each archive per host")
	fs.BoolVar(&cfg.FetchAssets, "assets", false, "also request images, fonts, media and stylesheets")
	fs.BoolVar(&cfg.KeepQueryOrd, "keep-query-order", false, "treat reordered query parameters as different URLs")

	fs.StringVar(&cfg.Render, "render", "off", "browser rendering: off, auto (pages that need JavaScript), always")
	fs.IntVar(&cfg.RenderPages, "render-pages", 4, "concurrent browser tabs")
	fs.IntVar(&cfg.RenderMax, "render-max", 200, "maximum pages rendered per run (0 = unlimited)")
	fs.DurationVar(&cfg.RenderTimeout, "render-timeout", 20*time.Second, "deadline per rendered page")
	fs.BoolVar(&cfg.RenderUnsafe, "render-allow-unsafe", false, "let rendered pages send POST/PUT/DELETE to in-scope hosts")
	fs.BoolVar(&cfg.RenderStrict, "render-strict-scope", false, "block third-party scripts and styles of rendered pages too")
	fs.BoolVar(&cfg.Interact, "interact", false, "scroll and click in rendered pages; non-GET requests stay blocked, navigations are noted, not followed")
	fs.IntVar(&cfg.RenderClicks, "render-clicks", 40, "clicks per rendered page with --interact")
	fs.StringVar(&authFlow, "auth-flow", "", "sign in first by replaying this Chrome DevTools Recorder JSON file; ${NAME} in values is read from the environment")
	fs.StringVar(&cfg.BrowserPath, "browser", "", "Chromium/Chrome executable (default: search PATH, or PAUK_BROWSER)")
	fs.BoolVar(&cfg.NoSandbox, "no-sandbox", false, "run the browser without its sandbox (unsafe; never implied)")

	fs.StringVar(&cookieFile, "cookies", "", "cookies.txt exported from a browser (Netscape format): its cookies for hosts in scope are sent, the rest left out")
	fs.Var(&headers, "H", "header to send, 'Name: value' (repeatable); prefer PAUK_HEADERS")
	fs.StringVar(&cfg.TLSClient, "tls-client", "off", "send a browser's TLS ClientHello instead of Go's: off, chrome, firefox, safari, edge, ios, random (ignored with --proxy); presents as a browser at the TLS layer, like --header-profile browser one layer down")
	fs.StringVar(&cfg.UserAgent, "user-agent", "", "User-Agent header")
	fs.StringVar(&proxy, "proxy", "", "HTTP proxy URL")
	fs.StringVar(&cfg.Resolver, "resolver", "", "DNS server to use instead of the system's (host or host:port)")
	fs.StringVar(&cfg.HeaderProfile, "header-profile", "", "request headers: browser (the headers and User-Agent of a desktop Chrome; the TLS handshake stays Go's)")
	fs.BoolVar(&cfg.AllowInsecureAuth, "allow-insecure-auth", false, "send credentials to hosts whose certificate does not verify")
	fs.BoolVar(&cfg.FollowRisky, "follow-risky", false, "also request links that look destructive: when signed in, any URL naming delete, remove, revoke ...; always, URLs that confirm such an action (?confirm=1) or empty a collection (/delete-all)")
	fs.BoolVar(&cfg.FollowRisky, "auth-follow-risky", false, "same as --follow-risky")
	fs.BoolVar(&cfg.CredsEverywhere, "creds-all-hosts", false, "send -H credentials to every in-scope host, not only to the target hosts")
	fs.BoolVar(&cfg.TLSStrict, "tls-strict", false, "refuse invalid TLS certificates")
	fs.BoolVar(&cfg.NoCookies, "no-cookies", false, "do not keep cookies that responses set")
	fs.BoolVar(&cfg.DisableHTTP2, "http1", false, "disable HTTP/2")
	fs.BoolVar(&cfg.AllowPrivate, "allow-private", false, "allow private, loopback and link-local addresses")
	fs.BoolVar(&cfg.AllowMetadata, "allow-metadata", false, "allow cloud metadata addresses")
	fs.Var(&cidrs, "allow-cidr", "allow connections to this CIDR range (repeatable)")

	fs.StringVar(&cfg.StateDir, "state", "", "directory for a journal; rerun with the same directory to resume")
	fs.StringVar(&outFile, "o", "", "write output to this file as well as stdout")
	fs.StringVar(&outFile, "output", "", "write output to this file as well as stdout")
	fs.Var(&seedFiles, "seed-from", "file of URLs from another tool: plain lines, JSON lines or HAR (repeatable)")
	fs.StringVar(&harFile, "har", "", "write every HTTP exchange to this HAR file")
	fs.BoolVar(&harBodies, "har-bodies", false, "store response bodies (up to 1 MiB each) in the HAR file")
	fs.StringVar(&reportFile, "report", "", "write an attack-surface report to this file: hidden endpoints, API calls with their request shape, parameters, forms, GraphQL, files worth opening, related hosts (.html, else Markdown)")
	fs.BoolVar(&mineParams, "params", false, "after the crawl, find the parameters endpoints act on by asking with GET: a value reflected, or a change in status or size (about 40 requests per endpoint)")
	fs.IntVar(&mineMax, "params-max", 25, "endpoints probed with --params")
	fs.StringVar(&diffFile, "diff", "", "print only URLs that this earlier output does not hold (plain list, JSON lines or HAR): what is new since the last run")
	fs.StringVar(&openapiFile, "openapi", "", "write the observed API surface to this file as OpenAPI 3.0 JSON")
	fs.BoolVar(&openapiAll, "openapi-all", false, "include ordinary pages in the OpenAPI file, not only API-like endpoints")
	fs.StringVar(&matchStatus, "match-status", "", "write only records with these status codes (comma-separated, e.g. 200,403)")
	fs.StringVar(&filterStatus, "filter-status", "", "drop records with these status codes")
	fs.StringVar(&matchRegex, "match-regex", "", "write only records whose URL matches this regular expression")
	fs.StringVar(&filterRegex, "filter-regex", "", "drop records whose URL matches this regular expression")
	fs.StringVar(&matchExt, "match-ext", "", "write only URLs with these file extensions (comma-separated, e.g. php,json)")
	fs.StringVar(&filterExt, "filter-ext", "", "drop URLs with these file extensions (e.g. png,css,woff2)")
	fs.StringVar(&cfg.StoreDir, "store-responses", "", "save every response under this directory, with an index file")
	fs.BoolVar(&templates, "templates", false, "also list URL templates such as /users/{id} in plain output")
	fs.BoolVar(&jsonOut, "json", false, "output JSON lines with every record")
	fs.BoolVar(&jsonOut, "j", false, "output JSON lines with every record")
	fs.BoolVar(&silent, "silent", false, "print results only")
	fs.DurationVar(&cfg.Stats, "stats", 0, "print a progress line at this interval (e.g. 5s)")
	fs.BoolVar(&summaryJSON, "summary-json", false, "print the final summary as JSON on stderr")
	fs.BoolVar(&showVersion, "version", false, "print version")
	fs.StringVar(&cpuProfile, "cpuprofile", "", "write a CPU profile of the run to this file (for go tool pprof)")
	fs.BoolVar(&noColor, "no-color", false, "no colour on a terminal either (NO_COLOR works as well)")
	fs.BoolVar(&fullHelp, "hh", false, "show every flag")
	fs.SetOutput(io.Discard) // parse errors are reported below, in the same style as the rest
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			printHelp(os.Stdout, fs, false, colorOK(os.Stdout, noColor))
			return 0
		}
		lg := &logger{w: os.Stderr, color: colorOK(os.Stderr, noColor)}
		lg.err("%v (pauk -h for help)", err)
		return 2
	}
	if fullHelp {
		printHelp(os.Stdout, fs, true, colorOK(os.Stdout, noColor))
		return 0
	}
	if showVersion {
		fmt.Println("pauk", version)
		return 0
	}
	cfg.Version = version
	colorErr := colorOK(os.Stderr, noColor)
	lg := &logger{w: os.Stderr, color: colorErr, silent: silent}
	logf := lg.info
	fail := func(format string, args ...any) int {
		lg.err(format, args...)
		return 2
	}
	fs.Usage = func() { printHelp(os.Stderr, fs, false, colorErr) }
	// Settings, weakest first: built-in defaults, the profile, the config
	// file (for resume: the settings saved in the state directory), flags.
	st := newSettings(fs)
	if resumeDir != "" {
		if _, err := os.Stat(resumeDir + "/journal"); err != nil {
			return fail("%s holds no journal to resume", resumeDir)
		}
		if err := st.loadFile(resumeDir + "/config.yaml"); err != nil && !os.IsNotExist(err) {
			return fail("%v", err)
		}
		fs.Set("state", resumeDir)
	}
	if configFile != "" {
		if err := st.loadFile(configFile); err != nil {
			return fail("%v", err)
		}
	}
	if err := st.applyProfile(profile); err != nil {
		return fail("%v", err)
	}
	var explainURLs []string
	if explain {
		explainURLs = fs.Args()
	}

	cfg.Seeds = append(cfg.Seeds, urls...)
	for _, l := range lists {
		var r io.Reader = os.Stdin
		if l != "-" {
			f, err := os.Open(l)
			if err != nil {
				return fail("%v", err)
			}
			defer f.Close()
			r = f
		}
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			if s := strings.TrimSpace(sc.Text()); s != "" && !strings.HasPrefix(s, "#") {
				cfg.Seeds = append(cfg.Seeds, s)
			}
		}
		if err := sc.Err(); err != nil {
			return fail("-l %s: %v", l, err)
		}
	}
	if !explain {
		cfg.Seeds = append(cfg.Seeds, fs.Args()...)
	}
	for _, sf := range seedFiles {
		f, err := os.Open(sf)
		if err != nil {
			return fail("%v", err)
		}
		seeds, err := export.ReadSeeds(f)
		f.Close()
		if err != nil {
			return fail("%s: %v", sf, err)
		}
		logf("%s: %d URLs", sf, len(seeds))
		cfg.Extra = append(cfg.Extra, seeds...)
	}
	if len(cfg.Seeds) == 0 && len(cfg.Extra) > 0 {
		// No target named: the file's URLs define the targets.
		for _, s := range cfg.Extra {
			if s.Method == "" {
				cfg.Seeds = append(cfg.Seeds, s.URL)
			}
		}
	}
	if len(cfg.Seeds) == 0 {
		if st, _ := os.Stdin.Stat(); st != nil && st.Mode()&os.ModeCharDevice == 0 {
			sc := bufio.NewScanner(os.Stdin)
			sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
			for sc.Scan() {
				if s := strings.TrimSpace(sc.Text()); s != "" {
					cfg.Seeds = append(cfg.Seeds, s)
				}
			}
			if err := sc.Err(); err != nil {
				return fail("stdin: %v", err)
			}
		}
	}
	if len(cfg.Seeds) == 0 {
		if !silent && isTerminal(os.Stderr) {
			printBanner(os.Stderr, colorErr)
		}
		fmt.Fprintln(os.Stderr, "pauk: no input; use -u, -l or pipe targets on stdin (see pauk -h)")
		return 2
	}

	if memMB > 0 {
		// The collector works harder as the heap approaches the limit.
		debug.SetMemoryLimit(int64(memMB) << 20)
	}
	cfg.MemoryBudget = int64(budgetMB) << 20
	cfg.FrontierMem = frontierMem
	if maxBytes != "" {
		n, err := parseSize(maxBytes)
		if err != nil {
			return fail("--max-bytes: %v", err)
		}
		cfg.MaxBytes = n
	}
	if formsGET && forms == "none" {
		forms = "get"
	}
	if _, ok := tlsClientOK(cfg.TLSClient); !ok {
		return fail("--tls-client: unknown profile %q (want one of: %s)", cfg.TLSClient, strings.Join(fetch.TLSProfiles, ", "))
	}
	if cfg.Proxy != nil && cfg.TLSClient != "" && cfg.TLSClient != "off" {
		logf("--tls-client is ignored with --proxy: the handshake is to the proxy")
	}
	if cookieFile != "" {
		f, err := os.Open(cookieFile)
		if err != nil {
			return fail("--cookies: %v", err)
		}
		cs, err := engine.ParseCookiesTxt(f)
		f.Close()
		if err != nil {
			return fail("--cookies %s: %v", cookieFile, err)
		}
		if cfg.NoCookies {
			return fail("--cookies and --no-cookies contradict each other")
		}
		cfg.Cookies = cs
	}
	if formValues != "" {
		vals, err := readFormValues(formValues)
		if err != nil {
			return fail("--form-values: %v", err)
		}
		cfg.FormValues = vals
		if forms == "none" {
			logf("--form-values is used only when forms are submitted (--forms get or all)")
		}
	}
	switch forms {
	case "none", "":
	case "get":
		cfg.SubmitGET = true
	case "all":
		cfg.SubmitGET, cfg.SubmitPOST = true, true
		logf("--forms all: POST forms will be submitted once each; this can change state on the target")
	default:
		return fail("unknown --forms mode %q", forms)
	}
	for _, p := range strings.Split(passive, ",") {
		if p = strings.TrimSpace(p); p != "" {
			cfg.Passive = append(cfg.Passive, p)
		}
	}
	cfg.Scope = scope.Mode(scopeMode)
	cfg.Include, cfg.Exclude = includes, excludes
	cfg.MaxBody = maxBodyKB << 10
	cfg.Timeout = time.Duration(timeoutS) * time.Second
	cfg.MaxTime = time.Duration(maxTimeS) * time.Second
	cfg.KnownFiles, cfg.FetchInferred, cfg.Soft404, cfg.SourceMaps = !noKnown, !noInfer, !noSoft, !noMaps
	switch sourcemaps {
	case "referenced":
		cfg.NoGuessMaps = true
	case "off":
		cfg.SourceMaps = false
	case "guess", "":
	default:
		return fail("unknown --sourcemaps mode %q", sourcemaps)
	}
	if delay > 0 && cfg.HostRate == 0 {
		cfg.HostRate = float64(time.Second) / float64(delay)
	}
	cfg.Logf = lg.engineLog
	if env := os.Getenv("PAUK_HEADERS"); env != "" {
		headers = append(headers, strings.Split(env, "\n")...)
	}
	if len(headers) > 0 {
		cfg.Headers = http.Header{}
		for _, h := range headers {
			k, v, ok := strings.Cut(h, ":")
			if !ok || strings.TrimSpace(k) == "" {
				return fail("bad header %q, want 'Name: value'", h)
			}
			cfg.Headers.Add(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
	if authFlow != "" {
		data, err := os.ReadFile(authFlow)
		if err != nil {
			return fail("%v", err)
		}
		if cfg.AuthFlow, err = render.ParseFlow(data); err != nil {
			return fail("%s: %v", authFlow, err)
		}
	}
	if cfg.Interact && cfg.Render == "off" {
		cfg.Render = "auto"
	}
	if proxy != "" {
		pu, err := url.Parse(proxy)
		if err != nil || pu.Host == "" {
			return fail("bad proxy URL %q", proxy)
		}
		cfg.Proxy = pu
		logf("proxy in use: address checks apply to the proxy, not to the final destination")
	}
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return fail("bad CIDR %q: %v", c, err)
		}
		cfg.AllowCIDR = append(cfg.AllowCIDR, p)
	}

	// On a terminal, results are shown as "URL [status] [kind] [source]";
	// a pipe and the -o file get the plain list scripts expect.
	pretty := !jsonOut && fields == "" && isTerminal(os.Stdout)
	var sinks []io.Writer
	var outF *os.File
	if !pretty {
		sinks = append(sinks, os.Stdout)
	}
	if outFile != "" {
		mode := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		if cfg.StateDir != "" {
			if _, err := os.Stat(cfg.StateDir + "/journal"); err == nil {
				mode = os.O_CREATE | os.O_WRONLY | os.O_APPEND // resuming: keep earlier results
			}
		}
		f, err := os.OpenFile(outFile, mode, 0o600)
		if err != nil {
			return fail("%v", err)
		}
		outF = f
		defer f.Close()
		sinks = append(sinks, f)
	}
	// A resumed crawl writes the HAR file, the report and the OpenAPI file
	// from its own part only; it must not replace those of the run before.
	if cfg.StateDir != "" {
		if _, err := os.Stat(cfg.StateDir + "/journal"); err == nil {
			for _, p := range []*string{&harFile, &reportFile, &openapiFile} {
				if *p == "" {
					continue
				}
				if n := freeName(*p); n != *p {
					logf("resuming: %s holds the earlier part; this part goes to %s", *p, n)
					*p = n
				}
			}
		}
	}
	// A reader that closes standard output early (| head) ends the crawl
	// when there is no -o file to keep writing; with one, the crawl goes on.
	signal.Ignore(syscall.SIGPIPE)
	outCtx, outGone := context.WithCancel(context.Background())
	defer outGone()
	var stdoutGone atomic.Bool
	var out *tee
	var sink io.Writer
	if len(sinks) > 0 {
		out = newTee(func() { stdoutGone.Store(true); outGone() }, sinks...)
		sink = out
	}
	oo := output.Options{Plain: sink, Templates: templates}
	if pretty {
		oo.Pretty, oo.Color = os.Stdout, colorOK(os.Stdout, noColor)
	}
	keep, err := buildFilter(matchStatus, filterStatus, matchRegex, filterRegex, matchExt, filterExt)
	if err != nil {
		return fail("%v", err)
	}
	if len(reportScope) > 0 {
		var res []*regexp.Regexp
		for _, p := range reportScope {
			re, err := regexp.Compile(p)
			if err != nil {
				return fail("--report-scope: %v", err)
			}
			res = append(res, re)
		}
		inner := keep
		keep = func(r *output.Record) bool {
			if inner != nil && !inner(r) {
				return false
			}
			for _, re := range res {
				if re.MatchString(r.URL) {
					return true
				}
			}
			return false
		}
	}
	var prev map[string]bool
	var fresh map[string]bool
	if diffFile != "" {
		f, err := os.Open(diffFile)
		if err != nil {
			return fail("--diff: %v", err)
		}
		br := bufio.NewReader(f)
		head, _ := br.Peek(4096)
		har := export.IsHAR(head)
		old, err := export.ReadURLs(br)
		f.Close()
		if err != nil {
			return fail("--diff %s: %v", diffFile, err)
		}
		prev, fresh = make(map[string]bool, len(old)), map[string]bool{}
		for _, s := range old {
			prev[s.URL] = true
		}
		if har {
			// A HAR archive holds the requests that were sent, not the URLs
			// listed without one (assets, links beyond the depth limit or
			// the budget): those cannot be judged new against it. On Juice
			// Shop, 500 of 810 URLs had been reported new against the HAR of
			// the same crawl.
			lg.info("--diff %s is a HAR archive: only URLs requested in this run are compared", diffFile)
		}
		inner := keep
		keep = func(r *output.Record) bool {
			if inner != nil && !inner(r) {
				return false
			}
			return !prev[r.URL] && (!har || requested(r))
		}
	}
	oo.Keep = keep
	if jsonOut {
		oo = output.Options{JSON: sink, Keep: keep}
	}
	if fields != "" {
		known := output.FieldNames()
		for _, f := range strings.Split(fields, ",") {
			if f = strings.TrimSpace(f); f == "" {
				continue
			} else if !known[f] {
				return fail("--fields: unknown field %q", f)
			} else {
				oo.Fields = append(oo.Fields, f)
			}
		}
	}
	var api *export.OpenAPI
	if openapiFile != "" {
		api = export.NewOpenAPI()
		api.All = openapiAll
		oo.Tap = api.Observe
	}
	if prev != nil {
		inner := oo.Tap
		oo.Tap = func(r *output.Record) {
			if inner != nil {
				inner(r)
			}
			if r.Printable() && !prev[r.URL] && (prev == nil || keep(r)) {
				fresh[r.URL] = true
			}
		}
	}
	// The report's builder always runs: the summary line takes its counts;
	// the file is written only with --report.
	rep := report.New(cfg.Seeds)
	if prev != nil {
		rep.SetPrevious(prev)
	}
	if inner := oo.Tap; inner != nil {
		oo.Tap = func(r *output.Record) { inner(r); rep.Observe(r) }
	} else {
		oo.Tap = rep.Observe
	}
	cfg.Out = output.New(oo)
	if harFile != "" {
		f, err := os.OpenFile(harFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			cfg.Out.Close()
			return fail("%v", err)
		}
		var names []string
		for k := range cfg.Headers {
			names = append(names, k)
		}
		cfg.HAR = export.NewHAR(f, "pauk", version, names, harBodies)
	}

	if cpuProfile != "" {
		f, err := os.Create(cpuProfile)
		if err != nil {
			return fail("%v", err)
		}
		defer f.Close()
		if err := pprof.StartCPUProfile(f); err != nil {
			return fail("%v", err)
		}
		defer pprof.StopCPUProfile()
	}
	if explain {
		cfg.Out.Close()
		return explainScope(cfg, explainURLs)
	}
	if dryRun {
		cfg.Out.Close()
		cfg.StateDir, cfg.HAR = "", nil
		eng, err := engine.New(cfg)
		if err != nil {
			return fail("%v", err)
		}
		fmt.Println("settings:")
		for _, l := range st.effective() {
			fmt.Println("  " + l)
		}
		if err := eng.DryRun(context.Background(), os.Stdout); err != nil {
			return fail("%v", err)
		}
		return 0
	}
	if cfg.StateDir != "" {
		if _, err := os.Stat(cfg.StateDir + "/journal"); err != nil {
			// A new run: keep its settings for 'pauk resume'.
			if err := st.save(cfg.StateDir, cfg.Seeds); err != nil {
				logf("could not save settings for resume: %v", err)
			}
		}
	}
	eng, err := engine.New(cfg)
	if err != nil {
		cfg.Out.Close()
		return fail("%v", err)
	}
	if debugAddr != "" {
		stopDebug, err := serveDebug(debugAddr, eng, logf)
		if err != nil {
			cfg.Out.Close()
			return fail("--debug-addr: %v", err)
		}
		defer stopDebug()
	}
	if !silent && isTerminal(os.Stderr) {
		printBanner(os.Stderr, colorErr)
		lg.info("crawling %s (scope %s, depth %d%s)", strings.Join(cfg.Seeds, ", "), scopeMode, cfg.MaxDepth, renderNote(cfg))
	}
	ctx, stop := signal.NotifyContext(outCtx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop() // a second Ctrl-C ends the process at once, should shutdown hang
	}()
	sum, err := eng.Run(ctx)
	if mineParams && err == nil && ctx.Err() == nil && sum.Stopped == "" {
		cfg.Out.Sync() // the report has seen every record the crawl wrote
		targets := rep.MineTargets(mineMax)
		if len(targets) > 0 {
			lg.info("probing %d endpoints for parameters", len(targets))
			n := eng.MineParams(ctx, engine.MineOptions{Targets: targets, Names: rep.Names(), Max: mineMax})
			lg.info("%d parameters found", n)
			sum.Requests = eng.Requests()
			if ctx.Err() != nil {
				sum.Stopped = "interrupted"
			}
		}
	}
	cfg.Out.Close()
	outErr := error(nil)
	if out != nil {
		outErr = out.Err()
	}
	if outF != nil {
		if cerr := outF.Close(); cerr != nil && outErr == nil {
			outErr = cerr
		}
	}
	if herr := cfg.HAR.Close(); herr != nil {
		logf("har: %v", herr)
	}
	if api != nil {
		f, ferr := os.OpenFile(openapiFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if ferr == nil {
			ferr = api.Write(f, "Observed API of "+cfg.Seeds[0], version)
			if cerr := f.Close(); ferr == nil {
				ferr = cerr
			}
		}
		if ferr != nil {
			logf("openapi: %v", ferr)
		} else {
			logf("openapi: %d operations written to %s", api.Len(), openapiFile)
		}
	}
	if prev != nil {
		lg.info("%d URLs new since %s (%d in it)", len(fresh), diffFile, len(prev))
	}
	if reportFile != "" {
		f, ferr := os.OpenFile(reportFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if ferr == nil {
			ferr = rep.Write(f, strings.HasSuffix(strings.ToLower(reportFile), ".html"), version)
			if cerr := f.Close(); ferr == nil {
				ferr = cerr
			}
		}
		if ferr != nil {
			lg.err("report: %v", ferr)
		} else {
			lg.info("report written to %s", reportFile)
		}
	}
	if err != nil {
		return fail("%v", err)
	}
	if outErr != nil {
		return fail("output: %v", outErr)
	}
	if stdoutGone.Load() && sum.Stopped == "interrupted" {
		sum.Stopped = "" // the reader had what it wanted
	}
	if summaryJSON {
		json.NewEncoder(os.Stderr).Encode(sum)
	} else if !silent {
		api, hidden := rep.Endpoints()
		printSummary(sum, colorErr, api, hidden)
	}
	switch sum.Stopped {
	case "interrupted":
		return 130
	case "deadline", "budget":
		return 1
	}
	return 0
}

// buildFilter turns the output selection flags into one predicate, or nil
// when none is set. Status filters only judge records that have a status.
func buildFilter(matchStatus, filterStatus, matchRegex, filterRegex, matchExt, filterExt string) (func(*output.Record) bool, error) {
	if matchStatus+filterStatus+matchRegex+filterRegex+matchExt+filterExt == "" {
		return nil, nil
	}
	set := func(s string) (map[string]bool, error) {
		m := map[string]bool{}
		for _, p := range strings.Split(s, ",") {
			if p = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(p), ".")); p != "" {
				m[p] = true
			}
		}
		return m, nil
	}
	ms, _ := set(matchStatus)
	fst, _ := set(filterStatus)
	me, _ := set(matchExt)
	fe, _ := set(filterExt)
	var mr, fr *regexp.Regexp
	var err error
	if matchRegex != "" {
		if mr, err = regexp.Compile(matchRegex); err != nil {
			return nil, fmt.Errorf("--match-regex: %w", err)
		}
	}
	if filterRegex != "" {
		if fr, err = regexp.Compile(filterRegex); err != nil {
			return nil, fmt.Errorf("--filter-regex: %w", err)
		}
	}
	ext := func(raw string) string {
		if i := strings.IndexAny(raw, "?#"); i >= 0 {
			raw = raw[:i]
		}
		if i := strings.LastIndexByte(raw, '/'); i >= 0 {
			raw = raw[i+1:]
		}
		if i := strings.LastIndexByte(raw, '.'); i >= 0 && len(raw)-i <= 8 {
			return strings.ToLower(raw[i+1:])
		}
		return ""
	}
	return func(r *output.Record) bool {
		st := strconv.Itoa(r.Status)
		if len(ms) > 0 && !ms[st] {
			return false
		}
		if len(fst) > 0 && r.Status != 0 && fst[st] {
			return false
		}
		if mr != nil && !mr.MatchString(r.URL) {
			return false
		}
		if fr != nil && fr.MatchString(r.URL) {
			return false
		}
		if len(me)+len(fe) > 0 {
			x := ext(r.URL)
			if len(me) > 0 && !me[x] {
				return false
			}
			if fe[x] {
				return false
			}
		}
		return true
	}, nil
}

// renderNote names the browser mode in the start line, if any.
func renderNote(cfg engine.Config) string {
	switch {
	case cfg.Interact:
		return ", browser with interaction"
	case cfg.Render != "" && cfg.Render != "off":
		return ", browser " + cfg.Render
	}
	return ""
}

// defaultConfig is $PAUK_CONFIG, else the user's config file
// (~/.config/pauk/config.yaml on Linux) when it exists.
func defaultConfig() string {
	if p := os.Getenv("PAUK_CONFIG"); p != "" {
		return p
	}
	if dir, err := os.UserConfigDir(); err == nil {
		p := filepath.Join(dir, "pauk", "config.yaml")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// requested reports whether r's URL was requested in this run, so that a
// HAR archive of an earlier run would hold it.
func requested(r *output.Record) bool {
	return r.Status != 0 || r.Verified != ""
}

// readFormValues reads 'name=value' lines; blank lines and lines starting
// with # are skipped. Names are kept in lower case.
func readFormValues(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	vals := map[string]string{}
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.ToLower(strings.TrimSpace(k))
		if !ok || k == "" {
			return nil, fmt.Errorf("line %d: want name=value", i+1)
		}
		vals[k] = strings.TrimSpace(v)
	}
	return vals, nil
}

// tlsClientOK reports whether s names an accepted TLS client profile.
func tlsClientOK(s string) (string, bool) {
	for _, p := range fetch.TLSProfiles {
		if strings.EqualFold(s, p) {
			return p, true
		}
	}
	return "", s == ""
}
