// Package engine wires PAUK's pipeline: seeds -> gate -> scheduler -> fetch
// -> extract -> gate, with one writer for output.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/export"
	"github.com/theLabXHQ/pauk/internal/fetch"
	"github.com/theLabXHQ/pauk/internal/netguard"
	"github.com/theLabXHQ/pauk/internal/output"
	"github.com/theLabXHQ/pauk/internal/render"
	"github.com/theLabXHQ/pauk/internal/sched"
	"github.com/theLabXHQ/pauk/internal/scope"
	"github.com/theLabXHQ/pauk/internal/simhash"
	"github.com/theLabXHQ/pauk/internal/state"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Config is the validated crawl configuration.
type Config struct {
	Seeds   []string
	Scope   scope.Mode
	Include []string
	Exclude []string

	MaxDepth    int
	MaxRequests int64
	MaxTime     time.Duration
	MaxBody     int64
	ParamCap    int // fetched URLs per (path, parameter-name set); 0 = unlimited
	// TemplateCap limits the members fetched of a path template such as
	// /item/{int} after it was verified to be uniform; 0 = unlimited.
	TemplateCap int

	// MemoryBudget, in bytes, bounds the memory of the pauk process: it sets
	// how many queued jobs stay in memory, how many response bytes are held
	// at once and when concurrency is lowered. 0 = no budget; the frontier
	// still moves to disk beyond FrontierMem jobs.
	MemoryBudget int64
	FrontierMem  int   // queued jobs kept in memory; 0 = derived from the budget
	MaxBytes     int64 // stop after this many response bytes; 0 = unlimited
	MaxPerHost   int64 // requests per host; 0 = unlimited
	// PerIPConc and IPRate limit all hosts served from one address together.
	PerIPConc int
	IPRate    float64
	// NoAdaptive turns off lowering a host's concurrency when it slows down.
	NoAdaptive bool
	// Wordlist, when set, is "builtin" or a file of paths to ask for at the
	// root of every host and under every API base found.
	Wordlist string
	// NoRealtime turns off listening to WebSocket and server-sent-event
	// endpoints for the URLs the server sends on connect.
	NoRealtime bool
	// NoMethodProbe turns off the GET request sent to the URL of an endpoint
	// that was found with another method.
	NoMethodProbe bool
	// FollowRisky lets a signed-in crawl request links whose URL names a
	// destructive action (delete, remove, revoke ...). By default they are
	// reported and not requested.
	FollowRisky bool
	// ObeyRobots makes robots.txt binding. By default it is only read for
	// the paths it names.
	ObeyRobots bool

	// MaxCrawlDelay caps the Crawl-delay a robots.txt may impose. The paths
	// a robots.txt disallows are always obeyed; only the pacing it asks for
	// is clamped to this, so one site cannot throttle the crawl to a
	// standstill (kaspi.kz asks for Crawl-delay: 10). 0 honours the declared
	// delay in full; a large value effectively uncaps it. This mirrors how
	// major crawlers treat Crawl-delay (Google ignores it outright and sets
	// the rate elsewhere).
	MaxCrawlDelay time.Duration

	Concurrency int
	PerHostConc int
	Rate        float64 // global requests per second; 0 = unlimited
	HostRate    float64 // per-host requests per second; 0 = unlimited
	Timeout     time.Duration
	Retries     int
	Strategy    string // bfs, dfs, random
	Seed        int64

	JS            string // off, scan, full
	KnownFiles    bool
	FetchInferred bool
	FetchAssets   bool
	Soft404       bool
	SourceMaps    bool
	// NoGuessMaps turns off asking for <script>.map next to scripts that
	// name no source map.
	NoGuessMaps bool
	// Resolver is the address (host:port) of the DNS server to use instead
	// of the system's. HeaderProfile is "" or "browser".
	Resolver, HeaderProfile string
	KeepQueryOrd            bool // do not treat reordered query parameters as duplicates
	// NoExternalJS turns off fetching of scripts that in-scope pages load
	// from other hosts. Such a script is fetched without credentials and
	// only analysed: nothing on its host is followed.
	NoExternalJS bool
	// Climb also requests the parent directories of every page found.
	Climb bool
	// APIDocs requests a short list of common API description paths.
	APIDocs bool
	// SubmitGET requests each GET form once, with its default values and a
	// neutral value in empty text fields. SubmitPOST does the same for forms
	// with other methods; that changes state on the target.
	SubmitGET, SubmitPOST bool
	// FormValues are values for form fields by lower-case name, used when
	// a form is submitted (see fieldValue).
	FormValues map[string]string
	// Cookies are a session exported from a browser (cookies.txt); see
	// importCookies.
	Cookies []ImportCookie
	// GraphQLIntrospect sends the introspection query to GraphQL endpoints.
	GraphQLIntrospect bool
	// Passive names public archives to ask for URLs of the target hosts;
	// PassiveMax bounds what each returns per host.
	Passive    []string
	PassiveMax int

	UserAgent    string
	Version      string // tool version, used in the default User-Agent
	Headers      http.Header
	Proxy        *url.URL
	TLSStrict    bool
	DisableHTTP2 bool
	NoCookies    bool   // do not keep cookies that responses set
	TLSClient    string // browser TLS ClientHello to send (fetch.TLSProfiles); "" or "off" for Go's
	// AllowInsecureAuth sends credentials to hosts whose certificate does
	// not verify. CredsEverywhere sends them to every in-scope host, not
	// only to the hosts named as targets.
	AllowInsecureAuth, CredsEverywhere bool
	AllowPrivate                       bool
	AllowMetadata                      bool
	AllowCIDR                          []netip.Prefix

	Render        string        // off, auto, always
	RenderPages   int           // concurrent browser tabs
	RenderMax     int           // total pages rendered per run; 0 = unlimited
	RenderTimeout time.Duration // hard deadline per rendered page
	RenderUnsafe  bool          // let rendered pages send non-GET requests in scope
	RenderStrict  bool          // block every out-of-scope request of rendered pages
	BrowserPath   string
	Interact      bool         // scroll and click in rendered pages
	RenderClicks  int          // clicks per rendered page
	AuthFlow      *render.Flow // recorded sign-in flow, replayed in the browser before the crawl
	NoSandbox     bool

	// Extra are URLs from other tools' output. They are crawled like
	// discovered links: scope and every budget apply.
	Extra []export.Seed
	// HAR, when set, receives every HTTP exchange of the crawl.
	HAR *export.HAR

	// StoreDir, when set, receives every response as a file, with an index.
	StoreDir string

	// StateDir, when set, holds a journal that makes the run resumable.
	StateDir string

	Out   *output.Writer
	Logf  func(format string, args ...any) // notices; may be nil
	Stats time.Duration                    // interval of the progress line; 0 = off
}

// Summary is returned when the crawl ends.
type Summary struct {
	Duration     time.Duration
	Requests     int64
	Bytes        int64
	Status       map[int]int64
	Errors       map[string]int64
	Dispositions map[string]int64
	Unique       int64 // unique request identities seen
	Duplicates   int64 // discoveries dropped as already seen
	Sched        sched.Stats
	TLSProblems  map[string]string
	Stopped      string // "", "deadline", "interrupted", "budget"
	Resumed      int    // jobs restored from a previous run's journal
	Rendered     int64  // pages loaded in the browser
	Governed     int64  // times the memory governor lowered concurrency
	Relogins     int64  // times the sign-in flow was replayed because the session had ended
	JournalBytes int64
}

type job struct {
	u      *url.URL
	us     string // u.String(), set when the job is processed: its links share it as their parent
	key    uint64 // dedup key; 0 for internal probes
	depth  int
	hops   int
	parent string
	cand   discover.Candidate
	tmpl   string // host + template key, for query-bearing URLs
	group  string // host + path, shared by all parameter variants of a page
	tries  int    // repeats after a gateway error
	chain  int    // members of the same parameter template this job was reached through
	// bodyHash is the hash of the fetched body, for a page whose fragment
	// routes are being read; ans is the same hash when the page may be
	// the host's not-found page, by which that page is recognised.
	bodyHash, ans uint64
	jseq          uint64 // sequence number in the journal
	lat           time.Duration
	body          *formBody // a request body: a form submission
	// render is set by the static pass when the page is to be loaded in the
	// browser; the render queue takes it from there.
	render *shapeState
	ptmpl  string // host + path template, when the path has typed placeholders
	// unslash is the URL as written when the job asks for it with a final
	// slash added (see slash.go); empty otherwise.
	unslash string
	fresh   int32  // URLs met for the first time while reading this job's answer
	class   string // yield-guard class for inferred candidates
	class2  string // the same for the script that named it; see enqueue
	class3  string // the same for the name a script's string gives, wherever resolved
	probe   *dirState
	cal     *calState // a probe that calibrates how a directory answers unknown names
	err     string
	// holds are parameter groups this page is still adding members to.
	holds []string
	// owner is set for a list entry queued behind the pages (see
	// listDemotion): a page's link to it queues it a second time, ahead,
	// and the first of its two queue items to come up takes it.
	owner *atomic.Pointer[sched.Item]

	// The flags last, together: spread among the fields above, each took
	// a word of padding.
	head       bool // verify existence with HEAD; the body is of no interest
	route      bool // a client-side route: rendered, not fetched
	ext        bool // a script on a host outside the scope, fetched for analysis only
	seed       bool // a seed, or a redirect hop that began at one
	moved      bool // answered with a redirect that was followed
	yieldLater bool // a guess's redirect is followed; its target is judged instead
	// renewed marks a URL requested again after the session was renewed.
	renewed bool
	// refusedRead: the body of a refusal (429, 503) was read once already.
	refusedRead bool
	ws          bool // a WebSocket endpoint to listen to; u is its http(s) form
	// contribP is set when this page led to a new URL outside its own path
	// template. Only the worker processing the job touches it.
	contribP bool
	// contrib is set when this page led to a new URL outside its own
	// parameter template, selfFed when it led to a new URL inside it. Only
	// the worker processing the job touches them.
	contrib, selfFed bool
}

// claim reports whether it, a queue item holding j, is the one to act on j.
func (j *job) claim(it *sched.Item) bool {
	if j.owner == nil {
		return true
	}
	return j.owner.CompareAndSwap(nil, it) || j.owner.Load() == it
}

// Engine runs one crawl. Create with New, then call Run once.
type Engine struct {
	cfg    Config
	scope  *scope.Scope
	client *fetch.Client
	dialer *netguard.Dialer
	sch    *sched.Scheduler
	hasher urlx.Hasher
	jr     *state.Journal
	rend   *renderer
	ctx    context.Context // the run context, set by Run
	runEnd time.Time       // when --max-time ends the run; zero without it
	// seedAddrs are the non-public addresses the user named as seeds; a
	// seed's redirect may reach another port of these machines, no others.
	seedAddrs map[netip.Addr]bool
	resume    int
	spillDir  string
	flight    *byteSem
	bodyAvg   atomic.Int64 // running average of body sizes, for bodyEstimate
	red       redactor
	sess      sessionHealth
	relogins  atomic.Int64
	governed  atomic.Int64
	// renderedLive mirrors the renderer's page count for Live, which may be
	// called before the renderer exists.
	renderedLive atomic.Int64
	bytesOut     atomic.Bool
	robots       map[string]*robotsState
	// gqlEndpoint is the GraphQL endpoint seen on each host.
	gqlEndpoint map[string]string
	gqlWait     []*output.Record // operations read before any endpoint was known
	canon       urlx.CanonOptions

	jsSeen     shardSet // scripts already analysed, by content and base
	jsSem      chan struct{}
	storeMu    sync.Mutex
	storeIdx   *os.File
	seen       shardSet
	bodies     shardSet
	readPages  shardSet // host and body of the HTML pages whose links were read
	strs       strSet   // templates and websocket URLs already reported
	templates  strSet   // host+template keys seen, for novelty
	paramNames strSet   // host|parameter names seen

	mu           sync.Mutex
	params       map[string]*paramState
	yield        map[string]*yieldState
	dirs         map[string]*dirState
	softSig      map[string]map[uint64]bool     // host -> soft-404 signatures
	hostSig      map[string]map[uint64]int      // host -> page structure -> pages seen with it
	softBody     map[string]map[uint64]bool     // host -> bodies (name removed) the server gave to made-up names
	calWide      map[string]map[uint64]int      // host|status[|head] -> not-found answer -> directories that confirmed it
	hashDocs     map[string]map[uint64]string   // host -> body of a fragment-routed document -> the first URL it was seen at
	seedDoc      map[string]seedDoc             // host -> the seed document and its body
	cfgVals      map[string]map[string][]string // host -> normalised config key -> values
	cfgPending   map[string][]pendingTmpl       // host -> templates waiting for a config value
	cfgCount     int
	words        []string                        // the word list, when content discovery is on
	routePrefix  map[string]string               // script URL -> path its route table is mounted under
	remixLoaders map[string][]remixLoader        // per host: dynamic Remix routes with a loader; see remixManifest
	remixPages   map[string][]string             // per host: paths of Remix pages read, for loaders learned later
	hostNames    map[string]string               // one copy of each host key; see hostName
	paginated    map[string][]*regexp.Regexp     // per host: listings a route template paginates; see notePagination
	softURLs     map[string]bool                 // URLs answered with the host's not-found page
	restTmpl     map[string]restTemplate         // REST item URL -> the item template it would confirm
	seedWait     map[string]chan struct{}        // host -> closed once its seed document has been read
	blocks       map[string]*blockState          // host -> what is known of its block page
	reqBase      map[string][]string             // host -> what its request interceptor puts before request URLs
	callsBefore  map[string][]discover.Candidate // host -> request calls read before its interceptor was
	pageBase     map[string]string               // page URL -> its <base href>, resolved
	assetBase    map[string]string               // page URL -> the directory over its static/ bundles
	formShapes   map[string]uint8                // method|action -> distinct field sets reported
	slashes      map[string]slashState           // host -> what its pages did about a final slash
	leaves       map[string]leafState            // host|file name -> whether such files name anything new
	sinks        map[uint64]sinkState            // hash of host|section -> whether its pages all redirect to one place
	aliases      map[string]aliasState           // host -> the host it sends every page to, if any
	nuxtDirs     map[string]string               // host -> Nuxt's build assets directory, from the page config
	pathSets     map[string]uint16               // host+path -> parameter-name sets seen there (facetCap)
	structs      map[string]*simhash.Index       // host -> page structures seen
	ptmpls       map[string]*pathTmpl            // host + path template -> state
	slugs        map[string]int                  // host + directory -> distinct untyped children seen
	// Fragment routing: the document on which "#/route" URLs were seen,
	// and route names from static analysis waiting for that to be known.
	hashBase   map[string]string
	routeNames map[string][]string
	// With a browser, route names that answered with the shell wait for
	// their host's first render, which shows whether the application
	// routes by fragment (then they are not URLs of it); rendered marks
	// the hosts past that point.
	heldRoutes map[string][]*output.Record
	codeQueued atomic.Int64 // scripts, source maps and resources queued; see codeDemotion
	listQueued atomic.Int64 // pages queued from sitemaps and text lists; see listDemotion
	archQueued atomic.Int64 // URLs queued from the web archives; see listDemotion
	// demoted are the list entries queued behind the pages, by key, until
	// a page links to one or it comes up.
	demoted map[uint64]*job
	// linkedAs keeps, for a URL first met in a sitemap or a text list, how
	// a page later linked to it: left unrequested by the budget it is then
	// listed as that link (see onGiveUp).
	linkedAs map[uint64]linkSighting
	listKeys map[uint64]bool // URLs first met in a sitemap or a text list, under a budget
	rendered map[string]bool
	// deferred holds dedup keys whose only sighting so far was turned away
	// without a request; see revive.
	deferred map[uint64]uint8
	parkQ    []parkedDir          // directories holding back records, oldest first
	probes   map[string]int       // host -> probes sent
	cal      map[string]*calState // host + directory + status -> what that status means there

	authed                bool // the crawl carries a session: a sign-in flow, a Cookie or an Authorization header
	requests, bytes, dups atomic.Int64
	extScripts            atomic.Int64
	extSitemaps           atomic.Int64
	cmu                   sync.Mutex
	status                map[int]int64
	errs                  map[string]int64
	disp                  map[string]int64
}

// seedDoc is the document a seed led to, with the hash of its body.
type seedDoc struct {
	url  string
	body uint64
}

type paramState struct {
	count     int
	dupStreak int // consecutive members whose body was already seen
	// barren counts consecutive members that fed only their own template:
	// they led to new members, to nothing else, and looked like the
	// members before them. That is the signature of a generated, endless
	// space (a calendar); a finite set of pages linked from a menu is not.
	barren    int
	shapes    []simhash.Sig // page structures of recent members
	saturated bool
	inflight  int       // members queued or being fetched
	parked    []*parked // fetched members waiting for the batch to settle
	bodies    map[uint64]uint8
}

func (p *paramState) listed(body uint64) bool { return p.bodies[body] == 2 }

// markListed records that a body has had its representative URL listed.
func (p *paramState) markListed(body uint64) {
	if p.bodies == nil {
		p.bodies = map[uint64]uint8{}
	}
	p.bodies[body] = 2
}

type parked struct {
	r    *output.Record
	body uint64
	ans  uint64 // see job.ans
	host string
}

type yieldState struct{ tried, hit int }

// guessLow reports whether j's kind of guess misses too often to go on.
// A script judged on its own goes by its own record: the host's verdict
// stops it only once it has had three tries and missed as often, so that a
// library whose strings all miss does not stop a script whose strings
// answer. The caller holds e.mu.
func (e *Engine) guessLow(j *job) bool {
	if y := e.yield[j.class3]; j.class3 != "" && y != nil && y.tried >= 2 && y.hit == 0 {
		return true // the same name missed in two other directories
	}
	host := e.yield[j.class]
	if j.class2 == "" {
		return host != nil && e.lowYield(host)
	}
	own := e.yield[j.class2]
	if own == nil {
		return false
	}
	if e.lowYield(own) {
		return true
	}
	return host != nil && e.lowYield(host) && own.tried >= 3 && own.hit*10 < own.tried
}

// lowYield reports whether a kind of guess misses too often to go on: fewer
// than one in ten answered, after 20 tries. Under --max-requests the
// verdict comes sooner, after a fortieth of the budget (6 to 20 tries):
// on 124 public sites with 400 requests each, guesses that went on to 20
// tries were most of the requests that failed. The caller holds e.mu.
func (e *Engine) lowYield(y *yieldState) bool {
	n := 20
	if e.cfg.MaxRequests > 0 {
		n = int(min(20, max(6, e.cfg.MaxRequests/40)))
	}
	return y.tried >= n && y.hit*10 < y.tried
}

// New validates the configuration and prepares a crawl.
func New(cfg Config) (*Engine, error) {
	if len(cfg.Seeds) == 0 {
		return nil, fmt.Errorf("no seeds")
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 20
	}
	if cfg.PerHostConc <= 0 {
		cfg.PerHostConc = 8
	}
	if cfg.PerHostConc > cfg.Concurrency {
		cfg.PerHostConc = cfg.Concurrency
	}
	if cfg.MaxDepth <= 0 {
		cfg.MaxDepth = 5
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 4 << 20
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.Scope == "" {
		cfg.Scope = scope.RegistrableDomain
	}
	switch cfg.HeaderProfile {
	case "", "browser":
	default:
		return nil, fmt.Errorf("unknown --header-profile %q (browser)", cfg.HeaderProfile)
	}
	if cfg.UserAgent == "" {
		ver := cfg.Version
		if ver == "" {
			ver = "dev"
		}
		cfg.UserAgent = "Mozilla/5.0 (compatible; pauk/" + ver + ")"
		if cfg.HeaderProfile == "browser" {
			cfg.UserAgent = fetch.BrowserUserAgent
		}
	}
	switch cfg.JS {
	case "":
		cfg.JS = "full"
	case "off", "scan", "full":
	default:
		return nil, fmt.Errorf("unknown --js mode %q", cfg.JS)
	}
	switch cfg.Render {
	case "":
		cfg.Render = "off"
	case "off", "auto", "always":
	default:
		return nil, fmt.Errorf("unknown --render mode %q", cfg.Render)
	}
	if cfg.RenderPages <= 0 {
		cfg.RenderPages = 4
	}
	switch cfg.Strategy {
	case "":
		cfg.Strategy = "bfs"
	case "bfs", "dfs", "random", "novelty", "surface":
	default:
		return nil, fmt.Errorf("unknown strategy %q", cfg.Strategy)
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	e := &Engine{
		cfg:          cfg,
		params:       map[string]*paramState{},
		yield:        map[string]*yieldState{},
		dirs:         map[string]*dirState{},
		softSig:      map[string]map[uint64]bool{},
		hostSig:      map[string]map[uint64]int{},
		softBody:     map[string]map[uint64]bool{},
		calWide:      map[string]map[uint64]int{},
		hashDocs:     map[string]map[uint64]string{},
		seedDoc:      map[string]seedDoc{},
		cfgVals:      map[string]map[string][]string{},
		cfgPending:   map[string][]pendingTmpl{},
		routePrefix:  map[string]string{},
		remixLoaders: map[string][]remixLoader{},
		remixPages:   map[string][]string{},
		hostNames:    map[string]string{},
		paginated:    map[string][]*regexp.Regexp{},
		softURLs:     map[string]bool{},
		restTmpl:     map[string]restTemplate{},
		seedWait:     map[string]chan struct{}{},
		blocks:       map[string]*blockState{},
		reqBase:      map[string][]string{},
		callsBefore:  map[string][]discover.Candidate{},
		pageBase:     map[string]string{},
		assetBase:    map[string]string{},
		formShapes:   map[string]uint8{},
		slashes:      map[string]slashState{},
		leaves:       map[string]leafState{},
		sinks:        map[uint64]sinkState{},
		aliases:      map[string]aliasState{},
		nuxtDirs:     map[string]string{},
		pathSets:     map[string]uint16{},

		structs:     map[string]*simhash.Index{},
		ptmpls:      map[string]*pathTmpl{},
		slugs:       map[string]int{},
		deferred:    map[uint64]uint8{},
		seedAddrs:   map[netip.Addr]bool{},
		hashBase:    map[string]string{},
		heldRoutes:  map[string][]*output.Record{},
		linkedAs:    map[uint64]linkSighting{},
		listKeys:    map[uint64]bool{},
		demoted:     map[uint64]*job{},
		rendered:    map[string]bool{},
		routeNames:  map[string][]string{},
		probes:      map[string]int{},
		cal:         map[string]*calState{},
		robots:      map[string]*robotsState{},
		gqlEndpoint: map[string]string{},
		status:      map[int]int64{},
		errs:        map[string]int64{},
		disp:        map[string]int64{},
		canon: urlx.CanonOptions{
			SortQuery: !cfg.KeepQueryOrd,
			DropParams: []string{"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content", "fbclid", "gclid",
				"jsessionid", "phpsessid", "aspsessionid"},
		},
	}
	e.jsSem = make(chan struct{}, max(2, runtime.GOMAXPROCS(0)/2))
	words, err := loadWordlist(cfg.Wordlist)
	if err != nil {
		return nil, fmt.Errorf("--wordlist: %w", err)
	}
	e.words = words
	if b := cfg.MemoryBudget; b > 0 {
		// A large parse holds a tree several times the size of its source.
		if n := int(b / flightShare / (10 * cfg.MaxBody)); n < cap(e.jsSem) {
			e.jsSem = make(chan struct{}, max(1, n))
		}
		e.flight = newByteSem(max(b/flightShare, 2*cfg.MaxBody))
	}
	e.authed = cfg.AuthFlow != nil || cfg.Headers.Get("Cookie") != "" || cfg.Headers.Get("Authorization") != ""
	for k, vs := range cfg.Headers {
		for _, v := range vs {
			e.red.addHeader(k, v)
		}
	}
	if cfg.AuthFlow != nil {
		e.red.add(cfg.AuthFlow.Secrets...)
	}
	if cfg.HAR != nil {
		cfg.HAR.Redact = e.red.do
	}
	if _, err := rand.Read(e.hasher.Key[:]); err != nil {
		return nil, err
	}
	if cfg.StateDir != "" {
		jr, rec, err := state.Open(cfg.StateDir, e.hasher.Key)
		if err != nil {
			return nil, err
		}
		e.jr = jr
		if rec != nil {
			e.hasher.Key = rec.HashKey
			for _, k := range rec.Seen {
				e.seen.Add(k)
			}
			e.resume = rec.Pending
			nl := e.loadLearned(rec.Learned)
			cfg.Logf("resuming from %s: %d URLs already decided, %d still to fetch, %d learned facts", cfg.StateDir, len(rec.Seen), rec.Pending, nl)
		}
	}
	pol := &netguard.Policy{AllowPrivate: cfg.AllowPrivate, AllowMetadata: cfg.AllowMetadata}
	for _, n := range cfg.AllowCIDR {
		pol.AllowPrefix(n)
	}
	e.dialer = &netguard.Dialer{Policy: pol, Timeout: 10 * time.Second}
	if cfg.Resolver != "" {
		addr := cfg.Resolver
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, "53")
		}
		// The DNS server is one the user chose; the guard still judges
		// every address it returns.
		e.dialer.Resolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		}}
	}
	e.client = fetch.New(fetch.Config{
		Dialer:       e.dialer,
		Timeout:      cfg.Timeout,
		MaxBody:      cfg.MaxBody,
		PerHostConns: cfg.PerHostConc,
		UserAgent:    cfg.UserAgent,
		Headers:      cfg.Headers,
		TLSStrict:    cfg.TLSStrict,
		DisableHTTP2: cfg.DisableHTTP2,
		NoCookies:    cfg.NoCookies,
		Proxy:        cfg.Proxy,
		Profile:      cfg.HeaderProfile,
		TLSClient:    cfg.TLSClient,
	})
	sc := sched.Config{
		PerHostConc: cfg.PerHostConc,
		MaxRequests: cfg.MaxRequests,
		Retries:     cfg.Retries,
		Random:      cfg.Strategy == "random",
		Seed:        cfg.Seed,
		OnGiveUp:    e.onGiveUp,
		MaxPerHost:  cfg.MaxPerHost,
		PerIPConc:   cfg.PerIPConc,
		Adaptive:    !cfg.NoAdaptive,
		Spill:       e.spillConfig(),
	}
	if cfg.IPRate > 0 {
		sc.IPInterval = time.Duration(float64(time.Second) / cfg.IPRate)
	}
	if cfg.HostRate > 0 {
		sc.HostInterval = time.Duration(float64(time.Second) / cfg.HostRate)
	}
	if cfg.Rate > 0 {
		sc.GlobalInterval = time.Duration(float64(time.Second) / cfg.Rate)
	}
	// The seeds' hosts get most of a request budget first (see
	// sched.Config.Preferred). The scope is made by Run, before the first
	// host is known to the scheduler.
	sc.Preferred = func(key string) bool {
		u, err := url.Parse(key)
		return err == nil && e.scope != nil && e.scope.IsTarget(u)
	}
	e.sch = sched.New(sc)
	return e, nil
}

// Run crawls until the frontier is empty, a budget is reached or ctx ends.
func (e *Engine) Run(ctx context.Context) (*Summary, error) {
	start := time.Now()
	var seeds []*url.URL
	for _, s := range e.cfg.Seeds {
		if !strings.Contains(s, "://") {
			s = "https://" + s
		}
		u, err := urlx.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("seed %q: %w", s, err)
		}
		seeds = append(seeds, u)
	}
	sc, err := scope.New(e.cfg.Scope, seeds, e.cfg.Include, e.cfg.Exclude)
	if err != nil {
		return nil, err
	}
	e.scope = sc
	e.importCookies()
	for _, u := range seeds {
		if a := e.dialer.AllowSeed(ctx, u); len(a) > 0 {
			e.cfg.Logf("seed %s resolves to non-public address %v; allowing exactly that address and port for this run", u.Hostname(), a)
			for _, x := range a {
				e.seedAddrs[x] = true
			}
		}
	}
	if e.cfg.Proxy != nil {
		// The proxy is a machine the user chose; it is commonly on loopback.
		e.dialer.AllowSeed(ctx, e.cfg.Proxy)
	}
	runCtx := ctx
	if e.cfg.MaxTime > 0 {
		var cancel context.CancelFunc
		e.runEnd = start.Add(e.cfg.MaxTime)
		runCtx, cancel = context.WithDeadline(ctx, e.runEnd)
		defer cancel()
	}

	e.ctx = runCtx
	if e.cfg.Render != "off" || e.cfg.AuthFlow != nil {
		if err := e.startRenderer(ctx); err != nil {
			return nil, fmt.Errorf("render: %w", err)
		}
		defer e.stopRenderer()
	}

	var wg sync.WaitGroup
	for i := 0; i < e.cfg.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range e.sch.Jobs() {
				j := it.V.(*job)
				if !j.claim(it) {
					e.sch.Done(it, sched.Outcome{Result: sched.OK, NoRequest: true})
					continue
				}
				o := e.processSafe(runCtx, j)
				if o.Result == sched.OK {
					o.Latency = j.lat
					if j.key != 0 {
						e.jr.Done(j.key, j.jseq)
					}
				}
				e.sch.Done(it, o)
			}
		}()
	}
	seeded := make(chan struct{})
	go func() {
		defer close(seeded)
		if e.resume > 0 {
			e.resume = e.restore()
		}
		root := &job{depth: -1}
		done := map[string]bool{}
		for _, u := range seeds {
			if runCtx.Err() != nil {
				break
			}
			if hk := urlx.HostKey(u); e.cfg.KnownFiles && !done[hk] {
				e.mu.Lock()
				e.seedWait[hk] = make(chan struct{})
				e.mu.Unlock()
			}
			e.gate(discover.Candidate{URL: u.String(), Kind: discover.KindLink, Source: "seed", Conf: discover.Observed}, root)
			if hk := urlx.HostKey(u); e.cfg.KnownFiles && !done[hk] {
				done[hk] = true
				for _, p := range knownFiles {
					e.gate(discover.Candidate{URL: hk + p, Kind: discover.KindMeta, Source: "known", Conf: discover.Declared}, &job{depth: 0})
				}
				if e.cfg.APIDocs {
					for _, p := range apiDocPaths {
						e.gate(discover.Candidate{URL: hk + p, Kind: discover.KindAPI, Source: "known", Tag: "api-docs", Conf: discover.Inferred}, &job{depth: 0})
					}
				}
			}
		}
		e.passive(runCtx, seeds)
		for _, s := range e.cfg.Extra {
			if runCtx.Err() != nil {
				break
			}
			e.gate(discover.Candidate{URL: s.URL, Method: s.Method, Kind: discover.KindLink, Source: "seed-file", Conf: discover.Declared}, root)
		}
		e.releaseHolds(root)
		e.sch.SeedsDone()
	}()
	stopStats := e.statsLoop(start)
	stopJanitor := e.parkJanitor()
	stopGovernor := e.governor()
	stopLearned := e.learnedSaver()
	st := e.sch.Run(runCtx)
	wg.Wait()
	e.drainRenders()
	e.releaseRoutes("")
	// The seeding goroutine writes records and counters too: it must have
	// finished before the output is closed and the summary is read.
	<-seeded
	stopJanitor()
	e.flushWaiting()
	e.flushParked()
	e.flushGraphQL("")
	stopStats()
	stopGovernor()
	stopLearned()
	e.client.Close()
	if e.cfg.StateDir == "" {
		os.Remove(e.spillDir) // empty by now; it exists only if something was spilled
	}
	if e.storeIdx != nil {
		e.storeIdx.Close()
	}

	sum := &Summary{
		Duration:     time.Since(start),
		Requests:     e.requests.Load(),
		Bytes:        e.bytes.Load(),
		Status:       e.status,
		Errors:       e.errs,
		Dispositions: e.disp,
		Unique:       int64(e.seen.Len()),
		Duplicates:   e.dups.Load(),
		Sched:        st,
		TLSProblems:  e.client.TLSProblems(),
		Resumed:      e.resume,
		Governed:     e.governed.Load(),
		Relogins:     e.relogins.Load(),
	}
	sum.JournalBytes, _ = e.jr.Size()
	if e.rend != nil {
		sum.Rendered = e.rend.count.Load()
	}
	if err := e.jr.Close(); err != nil {
		return sum, fmt.Errorf("journal: %w", err)
	}
	switch {
	case ctx.Err() != nil:
		sum.Stopped = "interrupted"
	case runCtx.Err() != nil:
		sum.Stopped = "deadline"
	case st.GaveUp["budget-requests"] > 0, st.GaveUp["budget-bytes"] > 0:
		sum.Stopped = "budget"
	}
	return sum, nil
}

func (e *Engine) statsLoop(start time.Time) func() {
	if e.cfg.Stats <= 0 {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(e.cfg.Stats)
		defer t.Stop()
		var last int64
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				n := e.requests.Load()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				e.cfg.Logf("[%s] requests=%d (+%d) unique=%d bytes=%dMB heap=%dMB",
					time.Since(start).Round(time.Second), n, n-last, e.seen.Len(), e.bytes.Load()>>20, m.HeapAlloc>>20)
				last = n
			}
		}
	}()
	return func() { close(stop); <-done }
}

func (e *Engine) count(m map[string]int64, k string) {
	e.cmu.Lock()
	m[k]++
	e.cmu.Unlock()
}

// emit writes a record and counts its disposition.
func (e *Engine) emit(r *output.Record) {
	if r.Soft404 && r.Source == "js" && r.Tag == "route" && r.Attr != "base-route" && e.holdRoute(r) {
		return
	}
	if r.Soft404 && (r.Source == "browser" && (r.Tag == "a" || r.Tag == "route") || r.Source == "js" && r.Tag == "route" && (r.Attr == "base-route" || !e.routesByFragment(r.URL))) {
		// The rendered application links here, or its router table names
		// the path and it does not route by fragment: a client-side route,
		// which a catch-all server answers with the shell page.
		r.Soft404, r.Reason = false, "client-route"
	} else if r.Soft404 && r.Status == 200 && r.Type == "url" {
		if u, err := urlx.Parse(r.URL); err == nil {
			e.mu.Lock()
			if len(e.softURLs) < 200000 {
				e.softURLs[urlx.Canonical(u, e.canon)] = true
			}
			e.mu.Unlock()
		}
	}
	if r.Source == "rest" && r.Tag == "item" && r.Type == "url" {
		e.restItemDone(r)
	}
	r.URL, r.Parent, r.RedirectTo, r.Error = e.red.do(r.URL), e.red.do(r.Parent), e.red.do(r.RedirectTo), e.red.do(r.Error)
	e.count(e.disp, r.Disposition)
	if e.cfg.Out != nil {
		e.cfg.Out.Write(r)
	}
}

// codeDemotion is added to the priority of scripts, source maps and other
// resources once they have taken their share of --max-requests: a quarter,
// at least 20. They then wait behind the pages, and are fetched if the
// budget is not spent on those. Without it a site built of many small
// modules (an import tree of hundreds of ES modules, each with its source
// map) could spend the whole budget on code and fetch no page at all, as
// one did on the 124 public sites.
func (e *Engine) codeDemotion(k discover.Kind) int {
	if e.cfg.MaxRequests <= 0 || k != discover.KindScript && k != discover.KindSourceMap && k != discover.KindResource {
		return 0
	}
	share := max(20, e.cfg.MaxRequests/4)
	if e.codeQueued.Add(1) <= share {
		return 0
	}
	return 5 * (e.cfg.MaxDepth + 2) // behind every page of every strategy
}

// listDemotion is added to the priority of the pages a sitemap or a text
// list names once they have taken their share of --max-requests: a quarter,
// at least 20. They then wait behind the pages found by links, unless a
// page links to one (see promote). On 124 public sites, a page reached by a
// link led to 18 new URLs on average, one named by a sitemap to 11; a
// sitemap's entries took 22% of all requests, and on www.postgresql.org 184
// of 400 went to news items and press kits while the documentation the
// pages link to waited.
func (e *Engine) listDemotion(key uint64, j *job) int {
	c := &j.cand
	if e.cfg.MaxRequests <= 0 || c.Kind != discover.KindLink || c.Source != "sitemap" && c.Source != "text" && c.Source != "archive" {
		return 0
	}
	if c.Source == "archive" {
		// The archives' URLs are guesses about the site's past: a tenth of
		// the budget, at least 10, goes to them first. With all of them
		// first, quotes.toscrape.com was seen with 253 live URLs instead of
		// 371 without the archives.
		if e.archQueued.Add(1) <= max(10, e.cfg.MaxRequests/10) {
			return 0
		}
	} else if e.listQueued.Add(1) <= max(20, e.cfg.MaxRequests/4) {
		return 0
	}
	e.mu.Lock()
	if len(e.demoted) < maxDemoted {
		j.owner = new(atomic.Pointer[sched.Item])
		e.demoted[key] = j
	}
	e.mu.Unlock()
	return 5 * (e.cfg.MaxDepth + 2)
}

// bareName reports whether path is a bare name resolved against the
// directory of the document at parentURL ("gtm.js" on /a/b/page is
// /a/b/gtm.js): the same string then names a new URL on every page.
func bareName(path, parentURL string) bool {
	pu, err := url.Parse(parentURL)
	if err != nil {
		return false
	}
	dir := pu.Path[:strings.LastIndexByte(pu.Path, '/')+1]
	if dir == "" {
		dir = "/"
	}
	rest, ok := strings.CutPrefix(path, dir)
	return ok && rest != "" && !strings.Contains(rest, "/")
}

// hostName returns the one copy of a host key the engine keeps: every
// queued job of a host would otherwise hold its own (25,000 hosts with
// 275,000 queued URLs: 9.5 MB of copies).
func (e *Engine) hostName(h string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if v, ok := e.hostNames[h]; ok {
		return v
	}
	if len(e.hostNames) < 1_000_000 {
		e.hostNames[h] = h
	}
	return h
}

var paginationTmplRe = regexp.MustCompile(`^(https?://[^/]+)(/.*)/(?:page|p|pg)/\{[^/{}]+\}/?$`)

// notePagination remembers the listing a route template paginates:
// /tags/{tag}/page/{page} names /tags/<tag> as a listing whose first page
// is /tags/<tag>/page/1, linked from nowhere when the listing has one page.
func (e *Engine) notePagination(tmpl string) {
	m := paginationTmplRe.FindStringSubmatch(tmpl)
	if m == nil {
		return
	}
	parts := strings.Split(m[2], "/")
	for i, p := range parts {
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			parts[i] = "[^/]+"
		} else {
			parts[i] = regexp.QuoteMeta(p)
		}
	}
	re, err := regexp.Compile("^" + strings.Join(parts, "/") + "/?$")
	if err != nil {
		return
	}
	e.mu.Lock()
	if len(e.paginated[m[1]]) < 50 {
		e.paginated[m[1]] = append(e.paginated[m[1]], re)
	}
	e.mu.Unlock()
}

// firstPage returns the first page of the pagination u is a later page of:
// /blog/page/3 gives /blog/page/1. Only a path whose last segment is a
// number of 2 or more after a segment named page, p or pg.
func firstPage(u *url.URL) (string, bool) {
	p := strings.TrimSuffix(u.Path, "/")
	i := strings.LastIndexByte(p, '/')
	if i <= 0 || u.RawQuery != "" {
		return "", false
	}
	n, err := strconv.Atoi(p[i+1:])
	if err != nil || n < 2 || p[i+1] == '0' {
		return "", false
	}
	j := strings.LastIndexByte(p[:i], '/')
	switch strings.ToLower(p[j+1 : i]) {
	case "page", "p", "pg":
	default:
		return "", false
	}
	f := *u
	f.Path = p[:i+1] + "1"
	if strings.HasSuffix(u.Path, "/") {
		f.Path += "/"
	}
	f.RawPath, f.Fragment = "", ""
	return f.String(), true
}

// maxDemoted bounds demoted.
const maxDemoted = 200_000

// promote queues again, ahead, a list entry waiting behind the pages when a
// page links to it.
func (e *Engine) promote(key uint64, depth int, c *discover.Candidate) {
	if c.Conf != discover.Declared || c.Kind != discover.KindLink || c.Source == "sitemap" || c.Source == "text" {
		return
	}
	e.mu.Lock()
	j := e.demoted[key]
	delete(e.demoted, key)
	e.mu.Unlock()
	if j == nil || j.owner.Load() != nil {
		return
	}
	e.sch.Push(&sched.Item{Host: urlx.HostKey(j.u), Prio: e.prio(min(depth, j.depth), 1, j.u, &j.cand), V: j})
}

// langCodes are the language codes that name translations in paths.
var langCodes = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`ar az be bg bn bs ca cs cy da de el en eo es et eu fa fi fr ga gl he hi hr hu hy id is it ja ka kk km kn ko ky lt lv mk ml mn mr ms my nb ne nl nn no pa pl pt ro ru si sk sl sq sr sv sw ta te th tl tr uk ur uz vi zh`) {
		langCodes[c] = true
	}
}

// novelShape is the URL shape that decides whether a link is of a new kind
// (served first) or of one already met: the path template, with language
// codes and words numbered like "presskit91" or "v19" made one shape. On
// www.postgresql.org every press kit, in every version and language, had
// counted as a new kind of page: 125 of the 297 requests to the site went
// to them.
func novelShape(tmpl string) string {
	path, query, _ := strings.Cut(tmpl, "?")
	segs := strings.Split(path, "/")
	changed := false
	for i, sg := range segs {
		l := strings.ToLower(sg)
		lang, region, _ := strings.Cut(strings.ReplaceAll(l, "_", "-"), "-")
		switch {
		case langCodes[lang] && (region == "" || len(region) == 2 && isLetters(region) || langScripts[region]):
			segs[i], changed = "{lang}", true
		case wordNumber(l):
			n := strings.IndexAny(l, "0123456789")
			segs[i], changed = l[:n]+"{n}", true
		}
	}
	if !changed {
		return tmpl
	}
	out := strings.Join(segs, "/")
	if query != "" {
		out += "?" + query
	}
	return out
}

// langScripts are the script subtags met in paths (zh-hans).
var langScripts = map[string]bool{"hans": true, "hant": true, "latn": true, "cyrl": true}

func isLetters(s string) bool {
	for _, c := range s {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return s != ""
}

// wordNumber reports whether s is letters followed by digits ("v19").
func wordNumber(s string) bool {
	n := strings.IndexAny(s, "0123456789")
	if n <= 0 || n == len(s) {
		return false
	}
	for _, c := range s[:n] {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	for _, c := range s[n:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// linkSighting is how a page linked to a URL met before.
type linkSighting struct{ source, tag, attr, parent string }

// maxLinkedAs bounds linkedAs.
const maxLinkedAs = 500_000

// noteLink remembers a page's link to a URL already met, for the URLs
// first met in a sitemap or a text list (see linkedAs). Only declared
// links of a page count.
func (e *Engine) noteLink(key uint64, c *discover.Candidate, parent string) {
	if parent == "" || c.Conf != discover.Declared || c.Kind != discover.KindLink || c.Source == "sitemap" || c.Source == "text" {
		return
	}
	e.mu.Lock()
	if _, ok := e.linkedAs[key]; !ok && e.listKeys[key] {
		e.linkedAs[key] = linkSighting{c.Source, c.Tag, c.Attr, parent}
	}
	e.mu.Unlock()
}

// budgeted reports whether a budget may leave URLs unrequested.
func (e *Engine) budgeted() bool {
	return e.cfg.MaxRequests > 0 || e.cfg.MaxBytes > 0 || e.cfg.MaxPerHost > 0
}

// holdRoute keeps a route name that answered with the shell until its
// host's first render, when the browser may show that the application
// routes by fragment. It reports whether r was kept.
func (e *Engine) holdRoute(r *output.Record) bool {
	if e.rend == nil || e.cfg.Render == "off" {
		return false
	}
	u, err := urlx.Parse(r.URL)
	if err != nil {
		return false
	}
	host := urlx.HostKey(u)
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, known := e.hashBase[host]; known || e.rendered[host] || len(e.heldRoutes[host]) >= 1000 {
		return false
	}
	e.heldRoutes[host] = append(e.heldRoutes[host], r)
	return true
}

// releaseRoutes writes the route names held for host, once a page of it
// was rendered, or for every host ("") at the end of the crawl.
func (e *Engine) releaseRoutes(host string) {
	e.mu.Lock()
	var out []*output.Record
	if host == "" {
		for h, rs := range e.heldRoutes {
			out = append(out, rs...)
			delete(e.heldRoutes, h)
			e.rendered[h] = true
		}
	} else {
		e.rendered[host] = true
		out = e.heldRoutes[host]
		delete(e.heldRoutes, host)
	}
	e.mu.Unlock()
	for _, r := range out {
		e.emit(r)
	}
}

func recordFor(c *discover.Candidate, u string, depth int, parent string) *output.Record {
	m := c.Method
	if m == "GET" {
		m = ""
	}
	return &output.Record{
		Type: "url", URL: u, Method: m, Kind: string(c.Kind), Source: c.Source, Tag: c.Tag, Attr: c.Attr,
		Confidence: c.Conf.String(), Parent: parent, Depth: depth,
		HeaderNames: c.HeaderNames, BodyKeys: c.BodyKeys, QueryKeys: c.QueryKeys,
	}
}

var assetExt = map[string]bool{
	"png": true, "jpg": true, "jpeg": true, "gif": true, "webp": true, "avif": true, "svg": true, "ico": true, "bmp": true,
	"woff": true, "woff2": true, "ttf": true, "otf": true, "eot": true,
	"mp4": true, "webm": true, "mp3": true, "ogg": true, "wav": true, "avi": true, "mov": true, "m4a": true, "flac": true,
	"pdf": true, "zip": true, "gz": true, "tar": true, "rar": true, "7z": true, "exe": true, "dmg": true, "iso": true,
	"doc": true, "docx": true, "xls": true, "xlsx": true, "ppt": true, "pptx": true, "apk": true, "bin": true,
}

// gate is the single entry point for every discovered URL. It normalizes,
// deduplicates, applies scope and budgets, and either queues the URL or
// records why it was not fetched. It reports whether the URL was new.
func (e *Engine) gate(c discover.Candidate, parent *job) bool {
	if c.Kind == discover.KindGraphQL {
		return e.gateGraphQL(c, parent)
	}
	c.URL = engineIOURL(c.URL)
	parentURL := parent.us
	if parentURL == "" && parent.u != nil {
		parentURL = parent.u.String()
	}
	if c.Template {
		if c.Tag == "route" && c.Source == "js" {
			if e.noteRouteTemplate(c.URL, parent) {
				// Listed as /#/route of the application's document; the
				// same name as a path is not a URL of this application.
				return false
			}
		}
		if junkTemplate(c.URL) {
			return false
		}
		c.URL = e.nuxtAssetTemplate(c.URL)
		if e.strs.Add("t|" + c.Method + "|" + c.URL) {
			e.notePagination(c.URL)
			r := recordFor(&c, c.URL, parent.depth+1, parentURL)
			r.Disposition = output.Template
			e.emit(r)
			if c.Source != "config" && strings.HasPrefix(c.URL, "{") {
				e.resolveTemplate(c, parent)
			}
			if f := fillQuery(c.URL); f != "" && (c.Method == "" || c.Method == "GET") {
				e.gate(discover.Candidate{URL: f, Kind: c.Kind, Source: c.Source, Tag: c.Tag, Attr: "filled", Conf: discover.Inferred}, parent)
			}
			return true
		}
		return false
	}
	if c.Conf != discover.Observed {
		if t, ok := routePattern(c.URL); ok {
			// A file-system router's route, /[locale]/blog/[...path]: a
			// template, not a URL. Not an observed one: a server that
			// redirects to it serves it.
			c.URL, c.Template = t, true
			return e.gate(c, parent)
		}
	}
	if strings.HasPrefix(c.URL, "ws://") || strings.HasPrefix(c.URL, "wss://") {
		if e.strs.Add("w|" + c.URL) {
			r := recordFor(&c, c.URL, parent.depth+1, parentURL)
			r.Disposition = output.WebSocket
			if wu, err := url.Parse(c.URL); err == nil {
				hu := *wu
				hu.Scheme = map[string]string{"ws": "http", "wss": "https"}[wu.Scheme]
				if ok, _ := e.scope.Decide(&hu); !ok {
					r.Disposition = output.OutOfScope
				}
				// The same endpoint under another session id is a variant.
				tmpl, _ := urlx.Template(wu)
				r.Variant = !e.strs.Add("wt|" + wu.Scheme + "://" + wu.Host + tmpl)
				if r.Disposition == output.WebSocket && !r.Variant && !e.cfg.NoRealtime && c.Conf != discover.Inferred {
					// Listened to for what the server says on connect.
					if hu2, err := urlx.Parse(hu.String()); err == nil {
						j := &job{u: hu2, depth: parent.depth + 1, hops: parent.hops, parent: parentURL, cand: c, ws: true}
						e.sch.Push(&sched.Item{Host: urlx.HostKey(hu2), Prio: (parent.depth+1)*3 + 2, V: j})
					}
				}
			}
			e.emit(r)
			return true
		}
		return false
	}
	u, err := urlx.Parse(c.URL)
	if err != nil {
		return false
	}
	method := strings.ToUpper(c.Method)
	if method == "" {
		method = "GET"
	}
	depth := parent.depth + 1
	switch c.Kind {
	case discover.KindScript, discover.KindSourceMap, discover.KindMeta, discover.KindRedirect:
		// Following these is part of understanding the parent page, not a
		// step deeper into the site.
		depth = parent.depth
		if depth < 0 {
			depth = 0
		}
	}
	if p, ok := strings.CutPrefix(c.Attr, "route-prefix:"); ok && c.Kind == discover.KindScript {
		// The routes in this module are mounted under p; remembered by URL,
		// since the module may already be queued from another mention.
		e.mu.Lock()
		if len(e.routePrefix) < 1000 {
			e.routePrefix[urlx.Canonical(u, e.canon)] = p
		}
		e.mu.Unlock()
	}
	// A route table names the route even when the path was met before
	// from another source (a guess, a link the server answered).
	if c.Tag == "route" && c.Source == "js" {
		e.noteRouteName(u, parent)
	}
	if c.Conf == discover.Inferred && method == "GET" && parent.u != nil && slashTwin(u, parent.u) {
		// A guess that is its own page but for a final slash: MDN gives every
		// live sample's iframe data-live-path="<the page>/", and asking for
		// it (a 301 back to the page) took 2,555 of 18,036 requests of a
		// crawl to the end. A link the site states is still followed: /a and
		// /a/ may be two pages.
		return false
	}
	key := e.hasher.Sum(method, urlx.Canonical(u, e.canon), nil)
	if !e.seen.Add(key) {
		// Seen before. If the earlier sighting was only turned away, for
		// being too deep or for being a guess, and this one is not, the
		// URL gets its chance now.
		if !e.revive(key, depth, &c) {
			e.dups.Add(1)
			e.noteLink(key, &c, parentURL)
			e.promote(key, depth, &c)
			return false
		}
	} else {
		e.jr.Seen(key)
	}
	r := recordFor(&c, u.String(), depth, parentURL)
	ok, rule := e.scope.Decide(u)
	if !ok && c.Kind == discover.KindMeta && c.Source == "sitemap" && c.Tag == "loc" &&
		e.extSitemaps.Add(1) <= maxExternalSitemaps {
		// A sub-sitemap named by an in-scope sitemap index may live on
		// another host: kaspi.kz/shop/sitemap.xml names 677 sitemaps under
		// resources.cdn-kaspi.kz that together list the shop's own kaspi.kz
		// pages. The sitemap is a description of the in-scope site, so it is
		// fetched though it is off-host; the page URLs it yields are scope
		// -checked here as usual, so nothing out of scope is ever crawled.
		ok = true
	}
	if !ok {
		if c.Kind == discover.KindRedirect {
			e.deferKey(key, deferScope)
		}
		r.Disposition, r.Reason = output.OutOfScope, rule
		e.emit(r)
		if c.Kind == discover.KindScript && method == "GET" && e.externalScript(u, key, depth, &c, parent, parentURL) {
			return true
		}
		return true
	}
	atomic.AddInt32(&parent.fresh, 1) // in scope; a revived key counts too, which is rare
	e.derive(u, &c, parent)
	if parent.ext {
		// Whatever an external script names is reported; nothing but the
		// scripts it loads is requested on its behalf, and only in scope.
		if c.Kind != discover.KindScript && c.Kind != discover.KindAPI && c.Kind != discover.KindLink && c.Kind != discover.KindWebSocket {
			r.Disposition = output.Asset
			e.emit(r)
			return true
		}
	}
	if trapPath(u.Path) {
		r.Disposition, r.Reason = output.TemplateDup, "path-repeats"
		e.emit(r)
		return true
	}
	if method != "GET" {
		r.Disposition = output.Method
		// Such requests are never sent, so there is no response to tell
		// two of them apart: the same method on the same URL shape is
		// listed once, and further ones are marked as variants.
		mt, _ := urlx.Template(u)
		r.Variant = !e.strs.Add("mt|" + method + "|" + urlx.HostKey(u) + mt)
		e.emit(r)
		if !r.Variant && !e.cfg.NoMethodProbe && method != "DELETE" && !riskyWords(u.Path) && !riskyWords(u.RawQuery) {
			// The endpoint is not invoked, but its URL can be asked for
			// with GET: 405, 401 or 200 says it exists, and a body may name
			// more. It is a guess like any other and is judged like one.
			// Not for DELETE endpoints, and not where the URL names a
			// destructive action: some applications act on any method.
			e.gate(discover.Candidate{URL: u.String(), Kind: discover.KindAPI, Source: c.Source, Tag: "method-probe", Attr: method, Conf: discover.Inferred}, parent)
		}
		return true
	}
	if method == "GET" && c.Kind == discover.KindLink && c.Conf == discover.Declared && e.cfg.FetchInferred {
		if first, ok := firstPage(u); ok {
			// A pagination links its second page and later, rarely its
			// first: that is the listing itself, under another URL. On some
			// Next.js blogs the first pages (/blog/page/1, /tags/<tag>/page/1)
			// are linked from nowhere.
			e.gate(discover.Candidate{URL: first, Kind: discover.KindLink, Source: "pagination", Tag: "first-page", Conf: discover.Inferred}, parent)
		}
	}
	if len(e.words) > 0 && method == "GET" && c.Source != "wordlist" && c.Source != "climb" && c.Conf != discover.Inferred {
		e.wordlistAt(u.String(), parent)
	}
	if endsSession(u) && (e.authed || e.client.HasCookies(u)) {
		// A session the site itself handed out ends just the same.
		r.Disposition, r.Reason = output.SessionKeep, "ends-session"
		e.emit(r)
		return true
	}
	if !e.cfg.FollowRisky && (e.authed && riskyGET(u) || dangerGET(u)) {
		// A link named "delete" may do what it says: signed in, any such
		// link is left alone; anonymous, those that also confirm the action
		// or empty a whole collection.
		r.Disposition, r.Reason = output.SessionKeep, "destructive"
		e.emit(r)
		return true
	}
	if depth > e.cfg.MaxDepth {
		r.Disposition = output.DepthLimit
		e.deferKey(key, deferDepth)
		e.emit(r)
		return true
	}
	if c.Kind == discover.KindMeta && c.Source == "sitemap" && e.cfg.MaxRequests > 0 && !e.sitemapShare(u) {
		// A sitemap named by a sitemap index. A large site's index names
		// hundreds of them, each with up to 50,000 URLs: under a request
		// budget they would take the budget and leave none for the URLs
		// they name.
		r.Disposition, r.Reason = output.Budget, "sitemap-share"
		e.emit(r)
		return true
	}
	ext := urlx.Ext(u)
	head := false
	switch {
	case c.Kind == discover.KindScript || ext == "js" || ext == "mjs":
		if e.cfg.JS == "off" {
			r.Disposition = output.Asset
			e.emit(r)
			return true
		}
	case ext == "wasm":
		// A WebAssembly module is read for the strings it holds.
		if e.cfg.JS == "off" {
			r.Disposition = output.Asset
			e.emit(r)
			return true
		}
	case c.Kind == discover.KindSourceMap || ext == "map":
		if !e.cfg.SourceMaps || e.cfg.JS == "off" {
			r.Disposition = output.Asset
			e.emit(r)
			return true
		}
	case ext == "gz" && (c.Kind == discover.KindMeta || strings.Contains(strings.ToLower(u.Path), "sitemap")):
		// A compressed sitemap is fetched and read like a plain one.
	case !e.cfg.FetchAssets && (assetExt[ext] || (c.Kind == discover.KindResource && ext != "" && !pageExt[ext])):
		// A file the site links to is listed without being downloaded. A
		// file whose URL was only inferred must be confirmed first; HEAD
		// does that without transferring it.
		// Files named in style sheets are often stale (a font that was
		// never deployed): they are confirmed with HEAD, a few per host.
		if c.Source == "css" && e.cfg.FetchInferred && e.cssHeadOK(u) {
			head = true
		} else if c.Conf != discover.Inferred || !e.cfg.FetchInferred {
			r.Disposition = output.Asset
			e.emit(r)
			e.assetDir(u, parent)
			return true
		} else {
			head = true
		}
	}
	j := &job{u: u, key: key, depth: depth, hops: parent.hops, parent: parentURL, cand: c, head: head}
	if (c.Source == "sitemap" || c.Source == "text") && e.budgeted() {
		e.mu.Lock()
		if len(e.listKeys) < maxLinkedAs {
			e.listKeys[key] = true
		}
		e.mu.Unlock()
	}
	if c.Kind == discover.KindRedirect {
		j.hops++
		j.seed = parent.seed
		if parent.class != "" && parent.yieldLater {
			// A guess that redirected is judged by where it led: robots.txt
			// paths of www.mediawiki.org redirected to pages that answered
			// 404, and counted as hits, 39 of them.
			j.class, j.class2 = parent.class, parent.class2
		}
	}
	if c.Source == "seed" {
		j.seed = true
	}
	host := e.hostName(urlx.HostKey(u))
	class := 0
	if c.Conf == discover.Inferred {
		class = 2
		if !e.cfg.FetchInferred {
			r.Disposition = output.Inferred
			e.deferKey(key, deferGuess)
			e.emit(r)
			return true
		}
		j.class = host + "|" + c.Source + "|" + c.Tag
		low := false
		if c.Source == "wordlist" {
			// A word list is expected to miss nearly always; its length is
			// its budget.
			j.class = ""
		} else {
			if c.Source == "js" && parentURL != "" {
				// Each script is judged too: a library whose strings are
				// not paths of the site (a search widget, a framework's
				// own names) is stopped, though another script of the host
				// names pages that answer.
				j.class2 = j.class + "|" + parentURL
				if i := strings.LastIndexByte(u.Path, '/'); i >= 0 && i < len(u.Path)-1 && bareName(u.Path, parentURL) {
					// And the name itself: a relative string resolves against
					// each page's directory. The tag manager snippet on every
					// page of crawler-test.com named "gtm.js", and 118 of
					// 1,549 requests went to it in as many directories.
					j.class3 = j.class + "|name|" + u.Path[i+1:]
				}
			}
			e.mu.Lock()
			for _, k := range []string{j.class, j.class2, j.class3} {
				if k != "" && e.yield[k] == nil {
					e.yield[k] = &yieldState{}
				}
			}
			low = e.guessLow(j)
			e.mu.Unlock()
		}
		if low {
			r.Disposition = output.LowYield
			e.deferKey(key, deferGuess)
			e.emit(r)
			return true
		}
	} else if c.Source == "robots" && c.Tag != "sitemap" && e.budgeted() {
		// The paths a robots.txt keeps crawlers from are declared, but under
		// a budget they are judged like guesses: the robots.txt of
		// www.mediawiki.org names 230 paths of other wikis, and 175 of the
		// site's 400 requests went to them for five pages.
		j.class = host + "|robots"
		e.mu.Lock()
		if e.yield[j.class] == nil {
			e.yield[j.class] = &yieldState{}
		}
		low := e.guessLow(j)
		e.mu.Unlock()
		if low {
			r.Disposition = output.LowYield
			e.deferKey(key, deferGuess)
			e.emit(r)
			return true
		}
	}
	tmpl, hasQuery := urlx.Template(u)
	tk := host + tmpl
	if parent.tmpl != tk {
		parent.contrib = true
	} else {
		parent.selfFed = true
	}
	pk := ""
	if pt, _, _ := strings.Cut(tmpl, "?"); strings.Contains(pt, "{") {
		pk = host + pt
	} else if sk := e.slugTemplate(host, pt); sk != "" {
		pk = sk
	}
	if parent.ptmpl != pk {
		parent.contribP = true
	}
	if hasQuery && e.cfg.ParamCap > 0 {
		j.tmpl = tk
		if parent.tmpl == tk {
			j.chain = parent.chain + 1
		}
		e.mu.Lock()
		p := e.params[tk]
		if p == nil {
			// A new set of parameter names on this path. Faceted navigation
			// combines filters into ever new sets (?color=&size=,
			// ?size=&sort=, ...): up to 2^k sets of ParamCap URLs each, and
			// every combination answers a different page, so no repeat
			// check stops it. Past facetCap sets on one path, further sets
			// are listed and not fetched.
			pathKey := host + u.EscapedPath()
			if e.pathSets[pathKey] >= facetCap {
				e.mu.Unlock()
				r.Disposition, r.Reason = output.ParamCap, "facet-cap"
				e.emit(r)
				return true
			}
			if len(e.pathSets) < 200000 {
				e.pathSets[pathKey]++
			}
			p = &paramState{}
			e.params[tk] = p
		}
		p.count++
		over, sat := p.count > e.cfg.ParamCap, p.saturated
		if !over && !sat {
			j.group = host + u.EscapedPath()
			g := e.params[j.group]
			if g == nil {
				g = &paramState{}
				e.params[j.group] = g
			}
			g.inflight++
			// Keep the group open until the parent page has been read to the
			// end, so that all variants it links to are compared together.
			held := false
			for _, h := range parent.holds {
				if h == j.group {
					held = true
					break
				}
			}
			if !held {
				g.inflight++
				parent.holds = append(parent.holds, j.group)
			}
		}
		e.mu.Unlock()
		if sat {
			r.Disposition = output.TemplateDup
			e.emit(r)
			return true
		}
		if over {
			r.Disposition = output.ParamCap
			e.emit(r)
			return true
		}
	}
	if class == 0 && !e.templates.Add(host+novelShape(tmpl)) {
		class = 1 // a URL shape we have already seen is less urgent than a new one
	}
	if c.Kind == discover.KindRedirect && parent.yieldLater {
		class = 0 // its guess waits on it for a verdict; so do the guesses behind
	}
	if pk != "" {
		// Once a path template was verified to be uniform, an optional cap
		// limits how many more of its members are fetched. Without the cap
		// nothing changes: giving such members a lower priority was tried
		// and measured to hurt, because it breaks breadth-first order, pages
		// are then first reached over longer paths, and more of them fall
		// beyond the depth limit.
		j.ptmpl = pk
		e.mu.Lock()
		pt := e.ptmpls[pk]
		if pt == nil {
			pt = &pathTmpl{}
			e.ptmpls[pk] = pt
		}
		verified := pt.verified
		capped := false
		if verified {
			pt.queued++
			capped = e.cfg.TemplateCap > 0 && pt.n+pt.queued > e.cfg.TemplateCap
		}
		e.mu.Unlock()
		if capped {
			r.Disposition = output.TemplateSampled
			e.emit(r)
			e.memberDone(j, nil, 0)
			return true
		}
	}
	if e.jr != nil {
		sj := saveJob(j)
		sj.K = 0 // the journal frame carries the key
		if b, err := json.Marshal(sj); err == nil {
			j.jseq = e.jr.Enqueued(key, b)
		}
	}
	demote := e.listDemotion(key, j)
	if demote > 0 && c.Source == "archive" && !e.scope.IsTarget(u) {
		// Beyond the archives' share, on a host the user did not name: it
		// would be first in its own host's queue whatever its priority,
		// and take the other hosts' part of the budget. On
		// quotes.toscrape.com the archives named sibling hosts of
		// toscrape.com, and 118 of 400 requests went to archived URLs.
		e.mu.Lock()
		delete(e.demoted, key)
		e.mu.Unlock()
		r.Disposition, r.Reason = output.Budget, "archive-share"
		e.emit(r)
		e.memberDone(j, nil, 0)
		return true
	}
	if !e.sch.Push(&sched.Item{Host: host, Prio: e.prio(depth, class, u, &c) + e.codeDemotion(c.Kind) + demote, V: j}) {
		r.Disposition, r.Error = output.Error, "cancelled"
		e.emit(r)
		e.memberDone(j, nil, 0)
	}
	return true
}

var logoutRe = regexp.MustCompile(`(?i)(log|sign)[-_]?(out|off)\b|\blogoff\b|/(exit|disconnect|deauth)\b`)

var riskyRe = regexp.MustCompile(`(?i)(^|[/=_.-])(delete|remove|destroy|drop|purge|erase|wipe|uninstall|deactivate|unsubscribe|revoke|terminate)([/=&_.-]|$)`)

// riskyGET reports whether the URL names a destructive action in its path
// or query. Only consulted when the crawl is signed in: some applications
// do act on a plain link.
func riskyGET(u *url.URL) bool {
	return riskyRe.MatchString(u.Path) || riskyRe.MatchString(u.RawQuery)
}

var (
	confirmRe = regexp.MustCompile(`(?i)(^|&)(confirm|confirmed|confirmation|really|force|sure|iamsure|yes|proceed|doit)=`)
	wipeRe    = regexp.MustCompile(`(?i)(^|[/=_.-])(delete|remove|destroy|purge|wipe|erase|drop|truncate|reset)[-_]?(all|everything|account|database|db|data)([/=&_.-]|$)`)
	// A query value that confirms a step: ?step=confirm, ?action=confirmed.
	confirmValRe = regexp.MustCompile(`(?i)(^|&)[a-z_]*(step|action|stage|op|do|mode)=(confirm|confirmed|execute|commit|final)(&|$)`)
	// Emptying or closing what belongs to the visitor: /cart/empty,
	// /account/close, /basket/clear, /empty-cart.
	emptyRe = regexp.MustCompile(`(?i)(^|/)(cart|basket|bag|trolley|wishlist|account|inbox|trash|history|orders?|subscriptions?)s?/(empty|clear|close|cancel|flush|reset|wipe|terminate)([/._-]|$)|(^|[/_-])(empty|clear|flush)[-_]?(cart|basket|bag|trash|wishlist|inbox)([/._-]|$)|(^|[/_-])close[-_]?account([/._-]|$)`)
)

// dangerGET reports whether a URL asks for a destructive action outright,
// even to an anonymous visitor: it confirms the action in its query
// (?confirm=1, ?really=yes) or empties a whole collection (/delete-all).
func dangerGET(u *url.URL) bool {
	// The expressions run on every URL; most URLs hold none of the words
	// they need, which a scan finds far faster (dangerGET took 5% of the
	// CPU on the 25,000-host bed).
	if u.RawQuery != "" && (hasWordFold(u.RawQuery, dangerQueryWords) &&
		(confirmRe.MatchString(u.RawQuery) || confirmValRe.MatchString(u.RawQuery)) ||
		hasWordFold(u.RawQuery, wipeWords) && wipeRe.MatchString(u.RawQuery)) {
		return true
	}
	return hasWordFold(u.Path, wipeWords) && wipeRe.MatchString(u.Path) ||
		hasWordFold(u.Path, emptyWords) && emptyRe.MatchString(u.Path)
}

// The words each expression above needs, at least one of them: a URL
// holding none of them cannot match.
var (
	dangerQueryWords = []string{"confirm", "really", "force", "sure", "yes", "proceed", "doit", "execute", "commit", "final"}
	wipeWords        = []string{"delete", "remove", "destroy", "purge", "wipe", "erase", "drop", "truncate", "reset"}
	emptyWords       = []string{"empty", "clear", "close", "cancel", "flush", "reset", "wipe", "terminate"}
)

// hasWordFold reports whether s contains one of the lower-case words,
// ignoring the case of s.
func hasWordFold(s string, words []string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i] | 0x20
		for _, w := range words {
			if w[0] == c && len(s)-i >= len(w) && strings.EqualFold(s[i:i+len(w)], w) {
				return true
			}
		}
	}
	return false
}

// endsSession reports whether requesting u would probably sign the crawler
// out. Only consulted when the crawl runs with a signed-in session.
func endsSession(u *url.URL) bool {
	return logoutRe.MatchString(u.Path) || logoutRe.MatchString(u.RawQuery)
}

var pageExt = map[string]bool{
	"html": true, "htm": true, "php": true, "asp": true, "aspx": true, "jsp": true, "do": true, "action": true,
	"json": true, "xml": true, "txt": true, "css": true, "cgi": true, "pl": true, "py": true, "rb": true, "shtml": true, "xhtml": true,
}

// onGiveUp is called by the scheduler for items that will never be fetched.
func (e *Engine) onGiveUp(it *sched.Item, reason string) {
	j := it.V.(*job)
	if !j.claim(it) {
		return // its other queue item took it
	}
	if j.seed {
		// A seed hop given up is never read: the known files waiting on it
		// (seedWait) would each hold a worker for the full wait.
		e.seedRead(urlx.HostKey(j.u))
	}
	if j.probe != nil {
		e.probeDone(j.probe, nil)
		return
	}
	if j.cal != nil {
		e.calDone(j.cal, nil, nil)
		return
	}
	// A job cut off by cancellation, a deadline or the request budget stays
	// pending in the journal so that a resumed run fetches it.
	if reason == "cancelled" || e.ctx.Err() != nil {
		e.memberDone(j, nil, 0)
		return
	}
	switch reason {
	case "budget-requests", "budget-bytes", "budget-host", "throttled", "host-throttling", "host-parked", "bot-challenge", "frontier-full", "spill-error":
		// Not fetched for a reason that another run may not meet: the job
		// stays pending in the journal.
	default:
		e.jr.Done(j.key, j.jseq)
	}
	r := recordFor(&j.cand, j.u.String(), j.depth, j.parent)
	r.Disposition, r.Reason, r.Error = output.Error, reason, j.err
	if strings.HasPrefix(reason, "budget-") || reason == "frontier-full" {
		r.Disposition, r.Error = output.Budget, "" // not an error: a limit the user set
		if j.cand.Source == "sitemap" || j.cand.Source == "text" {
			e.mu.Lock()
			l, ok := e.linkedAs[j.key]
			e.mu.Unlock()
			if ok {
				// A page links here too: listed as that link, as any link
				// the budget left (a sitemap's own entries are not).
				r.Source, r.Tag, r.Attr, r.Parent, r.Kind = l.source, l.tag, l.attr, e.red.do(l.parent), string(discover.KindLink)
			}
		}
	}
	e.emit(r)
	e.memberDone(j, nil, 0)
}

// releaseHolds closes the parameter groups a finished page kept open.
func (e *Engine) releaseHolds(j *job) {
	for _, g := range j.holds {
		e.memberDone(&job{group: g}, nil, 0)
	}
	j.holds = nil
}

// memberDone ends one query-bearing URL. Such URLs are grouped by path:
// fetched members are parked until every member queued so far has finished;
// then, among members that returned the same body, only the shortest URL is
// listed as an endpoint and the rest are marked as variants of it.
func (e *Engine) memberDone(j *job, r *output.Record, body uint64) {
	if j.group == "" {
		if r != nil {
			e.emit(r)
		}
		return
	}
	e.mu.Lock()
	p := e.params[j.group]
	if r != nil {
		pk := &parked{r: r, body: body, ans: j.ans}
		if j.u != nil {
			pk.host = urlx.HostKey(j.u)
		}
		p.parked = append(p.parked, pk)
	}
	p.inflight--
	var release []*parked
	if p.inflight <= 0 {
		release, p.parked = p.parked, nil
		for _, m := range release {
			// What was learned about the host's not-found page while the
			// group was open applies to its earlier members.
			if m.ans != 0 && e.softBody[m.host][m.ans] {
				m.r.Soft404 = true
			}
		}
		best := map[uint64]*parked{}
		for _, m := range release {
			if m.r.Disposition != output.Fetched {
				continue
			}
			if b := best[m.body]; b == nil || len(m.r.URL) < len(b.r.URL) ||
				(len(m.r.URL) == len(b.r.URL) && m.r.URL < b.r.URL) {
				best[m.body] = m
			}
		}
		for _, m := range release {
			if m.r.Disposition != output.Fetched {
				continue
			}
			b := best[m.body]
			// A body listed in an earlier batch already has its representative.
			m.r.Variant = b != m || p.listed(m.body)
		}
		for _, b := range best {
			p.markListed(b.body)
		}
	}
	e.mu.Unlock()
	for _, m := range release {
		e.emit(m.r)
	}
}

const (
	deferDepth uint8 = 1 // beyond the depth limit
	deferGuess uint8 = 2 // an inferred URL that was not tried
	deferScope uint8 = 3 // a redirect's target out of scope when it was met
)

// maxDeferred bounds the deferred map; past it, late rediscovery is lost for
// further keys, which is the behaviour every key had before.
const maxDeferred = 2_000_000

func (e *Engine) deferKey(key uint64, why uint8) {
	e.mu.Lock()
	if len(e.deferred) < maxDeferred {
		e.deferred[key] = why
	}
	e.mu.Unlock()
}

// revive reports whether a URL that was seen before may be decided again:
// its earlier sighting was beyond the depth limit and this one is not, or the
// earlier one was an untried guess and this one is a link the site states.
func (e *Engine) revive(key uint64, depth int, c *discover.Candidate) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	why, ok := e.deferred[key]
	if !ok {
		return false
	}
	switch why {
	case deferDepth:
		if depth > e.cfg.MaxDepth {
			return false
		}
	case deferGuess:
		if c.Conf == discover.Inferred {
			return false
		}
	case deferScope:
		// In scope now: a seed moved to that domain after another redirect
		// had led there (www.olympus-lifescience.com's robots.txt to
		// evidentscientific.com/en/, before the seed's own redirect widened
		// the scope).
		u, err := urlx.Parse(c.URL)
		if err != nil {
			return false
		}
		if ok, _ := e.scope.Decide(u); !ok {
			return false
		}
	}
	delete(e.deferred, key)
	return true
}

// flushParked emits the records of parameter groups that were still being
// compared when the crawl stopped early.
func (e *Engine) flushParked() {
	e.mu.Lock()
	var release []*parked
	for _, p := range e.params {
		release = append(release, p.parked...)
		p.parked = nil
	}
	e.mu.Unlock()
	for _, m := range release {
		e.emit(m.r)
	}
}

// apiDocPaths are where API descriptions are commonly published. They are
// requested only with Config.APIDocs.
var apiDocPaths = []string{
	"/openapi.json", "/swagger.json", "/api-docs", "/api-docs/swagger.json", "/v2/api-docs", "/v3/api-docs",
	"/swagger/v1/swagger.json", "/api/openapi.json", "/api/swagger.json", "/api/docs", "/.well-known/openapi.json",
	"/openapi.yaml", "/openapi.yml", "/swagger.yaml", "/api/openapi.yaml", "/graphql",
	// RFC 9727: a linkset naming the host's APIs and their descriptions.
	"/.well-known/api-catalog",
	// Where the documentation pages of common frameworks live, and two API
	// roots that describe themselves.
	"/docs", "/redoc", "/swagger-ui/", "/swagger-ui.html", "/ui/", "/api/ui/", "/api/", "/wp-json/",
}

// maxExternalScripts bounds how many out-of-scope scripts one run fetches.
const maxExternalScripts = 300

// maxExternalSitemaps bounds how many off-host sub-sitemaps (named by an
// in-scope sitemap index) one run fetches. A large shop's index names
// hundreds, each a few hundred KB; a handful already names far more pages
// than any budget will crawl, so the rest are left unfetched rather than
// spending the budget downloading sitemaps instead of pages.
const maxExternalSitemaps = 16

// externalScript queues a script that lives outside the scope for analysis.
// Applications commonly serve their bundles from a separate static host; the
// endpoints written in those bundles belong to the application. The script
// is requested without credentials, and nothing else on its host is.
func (e *Engine) externalScript(u *url.URL, key uint64, depth int, c *discover.Candidate, parent *job, parentURL string) bool {
	if e.cfg.NoExternalJS || e.cfg.JS == "off" || c.Conf == discover.Inferred || parent.u == nil {
		return false
	}
	// Only scripts that an in-scope page loads, and the chunks such a
	// script loads in turn.
	if !parent.ext {
		if ok, _ := e.scope.Decide(parent.u); !ok {
			return false
		}
	}
	if ext := urlx.Ext(u); ext != "" && ext != "js" && ext != "mjs" {
		return false
	}
	if e.extScripts.Add(1) > maxExternalScripts {
		return false
	}
	j := &job{u: u, key: key, depth: depth, hops: parent.hops, parent: parentURL, cand: *c, ext: true}
	return e.sch.Push(&sched.Item{Host: urlx.HostKey(u), Prio: depth*3 + 1, V: j})
}

// trapPath reports whether a path looks generated without end: very many
// segments, or one segment repeated many times (/a/b/a/b/a/b/..., the result
// of a relative link that resolves against its own directory).
func trapPath(p string) bool {
	if len(p) < 40 {
		return false
	}
	segs := strings.Split(p, "/")
	if len(segs) > 40 {
		return true
	}
	seen := make(map[string]int, len(segs))
	for _, s := range segs {
		if s == "" {
			continue
		}
		seen[s]++
		if seen[s] >= 5 {
			return true
		}
	}
	return false
}

// knownFiles are asked for on every host: where sites describe themselves.
// /llms.txt is the Markdown index of a site written for language models.
var knownFiles = []string{"/robots.txt", "/sitemap.xml", "/.well-known/security.txt", "/humans.txt", "/llms.txt",
	"/.well-known/passkey-endpoints",
	"/.well-known/apple-app-site-association", "/.well-known/change-password"}

// sitemapShare reports whether one more nested sitemap may be fetched from
// u's host under a request budget: a twentieth of the budget, at least five.
func (e *Engine) sitemapShare(u *url.URL) bool {
	limit := int(e.cfg.MaxRequests / 20)
	if limit < 5 {
		limit = 5
	}
	k := urlx.HostKey(u) + "|sitemaps"
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.probes[k] >= limit {
		return false
	}
	e.probes[k]++
	return true
}

// routesByFragment reports whether the application on raw's host is known
// to route by fragment (/#/name): then a route name requested as a path is
// not a URL of the application.
func (e *Engine) routesByFragment(raw string) bool {
	u, err := urlx.Parse(raw)
	if err != nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hashBase[urlx.HostKey(u)] != ""
}

// inScope reports whether raw, an absolute URL, may be crawled. A redirect
// that leaves the scope counts as a miss for the guess that led to it.
func (e *Engine) inScope(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	ok, _ := e.scope.Decide(u)
	return ok
}

// slashTwin reports whether a and b are the same URL but for a final slash.
func slashTwin(a, b *url.URL) bool {
	if a.Host != b.Host || a.Scheme != b.Scheme || a.RawQuery != b.RawQuery || a.Path == b.Path {
		return false
	}
	return strings.TrimSuffix(a.Path, "/") == strings.TrimSuffix(b.Path, "/")
}

// junkTemplate reports a template that names a bundler's own machinery, not
// a URL of the site: Turbopack's virtual root (/ROOT/{expr} in every Next.js
// 16 build) and the Vite dev server's virtual files (?vfs=). Both can be
// printed by -templates and are not real paths.
func junkTemplate(u string) bool {
	return strings.Contains(u, "/ROOT/{") || strings.Contains(u, "vfs={")
}

// nuxtAssetTemplate puts a template Nuxt builds with its build-assets helper
// (builds/meta/${id}.json, resolved against the page as /builds/...) under
// the host's build assets directory, where the files are (/_nuxt/builds/...).
func (e *Engine) nuxtAssetTemplate(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(u.Path, "/builds/") {
		return raw
	}
	e.mu.Lock()
	dir := e.nuxtDirs[u.Scheme+"://"+u.Host]
	e.mu.Unlock()
	if dir == "" || dir == "/" {
		return raw
	}
	u.Path = strings.TrimSuffix(dir, "/") + u.Path
	u.RawPath = ""
	return strings.ReplaceAll(strings.ReplaceAll(u.String(), "%7B", "{"), "%7D", "}")
}

// facetCap bounds the sets of parameter names fetched on one path.
const facetCap = 32
