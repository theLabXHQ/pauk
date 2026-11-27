package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/theLabXHQ/pauk/internal/engine"
)

// The terminal look: headings bold, flag names cyan, hints and defaults dim,
// status by class. Colour is used only on a terminal, never with NO_COLOR,
// TERM=dumb or --no-color, so pipes and files get plain text.
const (
	cReset  = "\x1b[0m"
	cBold   = "\x1b[1m"
	cWhite  = "\x1b[1;97m"
	cDim    = "\x1b[2m"
	cRed    = "\x1b[31m"
	cGreen  = "\x1b[32m"
	cYellow = "\x1b[33m"
	cBlue   = "\x1b[34m"
	cCyan   = "\x1b[36m"
	cGray   = "\x1b[90m"
)

// isTerminal reports whether f is a terminal (not merely a character
// device such as /dev/null).
func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// colorOK decides whether f gets colour.
func colorOK(f *os.File, noColor bool) bool {
	if noColor || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return isTerminal(f)
}

// logo is "pauk" in figlet's slant font, as Pulse's is "pulse".
const logo = `                       __
    ____  ____ ___  __/ /__
   / __ \/ __ ` + "`" + `/ / / / //_/
  / /_/ / /_/ / /_/ / ,<
 / .___/\__,_/\__,_/_/|_|
/_/
`

// printBanner writes the startup banner to w (stderr, on a terminal only).
func printBanner(w io.Writer, color bool) {
	bold, dim, reset := cWhite, cDim, cReset
	if !color {
		bold, dim, reset = "", "", ""
	}
	lines := strings.Split(strings.TrimSuffix(logo, "\n"), "\n")
	width := 0
	for _, l := range lines {
		width = max(width, utf8.RuneCountInString(l))
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(bold + l + reset + "\n")
	}
	const footer = "thelabx.io"
	pad := max(0, width-utf8.RuneCountInString(footer))
	b.WriteString("\n" + strings.Repeat(" ", pad) + dim + footer + reset + "\n\n")
	io.WriteString(w, b.String())
}

// logger writes "[INF] message" lines on stderr.
type logger struct {
	w      io.Writer
	color  bool
	silent bool
}

func (l *logger) line(tag, col, format string, args ...any) {
	msg := strings.TrimRight(fmt.Sprintf(format, args...), "\n")
	if l.color {
		fmt.Fprintf(l.w, "[%s%s%s] %s\n", col, tag, cReset, msg)
	} else {
		fmt.Fprintf(l.w, "[%s] %s\n", tag, msg)
	}
}

// info is hidden by -silent; warnings, too, unless they are errors.
func (l *logger) info(format string, args ...any) {
	if !l.silent {
		l.line("INF", cBlue, format, args...)
	}
}

func (l *logger) warn(format string, args ...any) {
	if !l.silent {
		l.line("WRN", cYellow, format, args...)
	}
}

func (l *logger) err(format string, args ...any) { l.line("ERR", cRed, format, args...) }

// engineLog routes the engine's messages: those that warn are marked so.
func (l *logger) engineLog(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	low := strings.ToLower(msg)
	if strings.Contains(low, "could not") || strings.Contains(low, "failed") || strings.Contains(low, "refus") ||
		strings.Contains(low, "unsafe") || strings.Contains(low, "change state") || strings.Contains(low, "not verified") {
		l.warn("%s", msg)
		return
	}
	l.info("%s", msg)
}

// helpRow is one line of the short help: flag names and a description
// (empty: the flag's own usage text).
type helpRow struct {
	names []string
	desc  string
}

type helpSection struct {
	title string
	note  string
	rows  []helpRow
}

var shortHelp = []helpSection{
	{title: "TARGETS", rows: []helpRow{
		{[]string{"u"}, "target URL (repeatable); bare arguments and stdin work too"},
		{[]string{"l"}, "file with target URLs, one per line; '-' for stdin"},
		{[]string{"seed-from"}, "URLs from another tool: plain lines, JSON lines or HAR"},
	}},
	{title: "SCOPE", rows: []helpRow{
		{[]string{"scope"}, "rdn (registrable domain), host, origin or prefix"},
		{[]string{"include", "exclude"}, "regexp of URLs to add to / keep out of scope"},
		{[]string{"d"}, ""},
	}},
	{title: "DISCOVERY", rows: []helpRow{
		{[]string{"wordlist"}, "content discovery: builtin or a file of paths"},
		{[]string{"api-docs"}, "ask for the usual OpenAPI / Swagger locations"},
		{[]string{"params"}, "find the parameters endpoints act on (GET only, about 40 requests each)"},
		{[]string{"climb"}, "also request the parent directories of pages found"},
		{[]string{"forms"}, "none, get (each GET form once) or all (POST too: changes state)"},
		{[]string{"passive"}, "also ask wayback, commoncrawl (sends the target's name to them)"},
	}},
	{title: "BROWSER", rows: []helpRow{
		{[]string{"render"}, "off, auto (pages that need JavaScript) or always"},
		{[]string{"interact"}, "scroll, click, hover and type in rendered pages; non-GET stays blocked"},
		{[]string{"auth-flow"}, "sign in first by replaying a Chrome DevTools Recorder file"},
	}},
	{title: "SPEED", rows: []helpRow{
		{[]string{"c"}, ""},
		{[]string{"per-host"}, ""},
		{[]string{"rate"}, "requests per second, all hosts; 0 = unlimited"},
		{[]string{"max-requests"}, "stop after this many requests; 0 = unlimited"},
		{[]string{"profile"}, "preset: polite, default, fast, lab"},
	}},
	{title: "OUTPUT", rows: []helpRow{
		{[]string{"report"}, "attack-surface report: hidden endpoints, parameters, forms ... (.html or .md)"},
		{[]string{"diff"}, "print only URLs that an earlier output does not hold: what is new"},
		{[]string{"j"}, "JSON lines with every record"},
		{[]string{"o"}, "also write results to this file (plain URLs, or JSON with -j)"},
		{[]string{"templates"}, "also list URL templates such as /users/{id}"},
		{[]string{"silent"}, "results only: no banner, no log, no summary"},
		{[]string{"no-color"}, "plain text on a terminal too (NO_COLOR works as well)"},
		{[]string{"state"}, "journal to this directory; 'pauk resume DIR' continues"},
	}},
	{title: "SAFETY", note: "GET and HEAD only by default; private and metadata addresses refused at connect time", rows: []helpRow{
		{[]string{"H"}, "header 'Name: value' (repeatable); credentials go to the targets only"},
		{[]string{"obey-robots"}, "do not request what robots.txt disallows"},
		{[]string{"follow-risky"}, "also request links that look destructive"},
	}},
}

var helpExamples = []string{
	"pauk https://example.com",
	"pauk -u https://app.example.com --interact -j -o app.jsonl",
	"pauk -l targets.txt -scope host -rate 5 -max-requests 2000 -obey-robots",
	"cat urls.txt | pauk -silent | grep '/api/'",
}

// printHelp writes the short help (or, with full, every flag) to w.
func printHelp(w io.Writer, fs *flag.FlagSet, full, color bool) {
	bold, fl, dim, reset := cBold, cCyan, cDim, cReset
	if !color {
		bold, fl, dim, reset = "", "", "", ""
	}
	fmt.Fprintf(w, "%sUSAGE%s\n  pauk [flags] [-u url | -l file | url ... | < stdin]\n", bold, reset)
	fmt.Fprintf(w, "  pauk resume DIR | explain-scope URL... | browser | version\n")
	if full {
		fmt.Fprintf(w, "\n%sALL FLAGS%s\n", bold, reset)
		var names []string
		fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
		sort.Strings(names)
		for _, n := range names {
			f := fs.Lookup(n)
			def := ""
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" && f.DefValue != "[]" && f.DefValue != "0s" {
				def = " " + dim + "(default " + f.DefValue + ")" + reset
			}
			fmt.Fprintf(w, "  %s-%-22s%s %s%s\n", fl, n, reset, f.Usage, def)
		}
		return
	}
	for _, s := range shortHelp {
		fmt.Fprintf(w, "\n%s%s%s\n", bold, s.title, reset)
		if s.note != "" {
			fmt.Fprintf(w, "  %s%s%s\n", dim, s.note, reset)
		}
		for _, r := range s.rows {
			var names []string
			plain := 0
			for _, n := range r.names {
				names = append(names, fl+"-"+n+reset)
				plain += len(n) + 1
			}
			plain += 3 * (len(r.names) - 1)
			label := strings.Join(names, " / ")
			desc := r.desc
			f := fs.Lookup(r.names[0])
			if desc == "" && f != nil {
				desc = f.Usage
			}
			if f != nil && f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
				desc += " " + dim + "(default " + f.DefValue + ")" + reset
			}
			fmt.Fprintf(w, "  %s%s %s\n", label, strings.Repeat(" ", max(1, 16-plain)), desc)
		}
	}
	fmt.Fprintf(w, "\n%sEXAMPLES%s\n", bold, reset)
	for _, e := range helpExamples {
		fmt.Fprintf(w, "  %s$%s %s\n", dim, reset, e)
	}
}

// printSummary writes the end-of-run summary to stderr.
func printSummary(s *engine.Summary, color bool, api, hidden int) {
	w := os.Stderr
	paint := func(c string, v any) string {
		if !color {
			return fmt.Sprint(v)
		}
		return c + fmt.Sprint(v) + cReset
	}
	found := s.Status[200] + s.Status[201] + s.Status[204] + s.Status[206]
	var errs int64
	for _, v := range s.Errors {
		errs += v
	}
	errCol := cDim
	if errs > 0 {
		errCol = cBold + cRed
	}
	errWord := "errors"
	if errs == 1 {
		errWord = "error"
	}
	fmt.Fprintf(w, "\n%s %s unique URLs in %s: %s requests (%.1f/s), %s answered 2xx, %s "+errWord+", %.1f MB",
		paint(cDim, "[pauk]"), paint(cBold, s.Unique), s.Duration.Round(time.Millisecond),
		paint(cBold, s.Requests), float64(s.Requests)/max(s.Duration.Seconds(), 0.001),
		paint(cBold+cGreen, found), paint(errCol, errs), float64(s.Bytes)/(1<<20))
	if api > 0 {
		fmt.Fprintf(w, ", %s API endpoints (%s only in code)", paint(cBold+cCyan, api), paint(cBold+cCyan, hidden))
	}
	if s.Rendered > 0 {
		fmt.Fprintf(w, ", %d pages rendered", s.Rendered)
	}
	if s.Stopped != "" {
		fmt.Fprintf(w, " %s", paint(cYellow, "(stopped: "+s.Stopped+")"))
	}
	fmt.Fprintln(w)
}
