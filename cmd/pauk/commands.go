package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/theLabXHQ/pauk/internal/engine"
	"github.com/theLabXHQ/pauk/internal/render"
	"github.com/theLabXHQ/pauk/internal/scope"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// explainScope prints, for each URL, whether the configured scope would let
// it be requested and which rule decides. It sends nothing.
func explainScope(cfg engine.Config, urls []string) int {
	if len(urls) == 0 {
		fmt.Fprintln(os.Stderr, "usage: pauk explain-scope -u <seed> [--scope MODE] [--include RE] [--exclude RE] <url>...")
		return 2
	}
	sc, err := engine.BuildScope(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pauk:", err)
		return 2
	}
	code := 0
	for _, raw := range urls {
		if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		u, err := urlx.Parse(raw)
		if err != nil {
			fmt.Printf("%-9s %s  (%v)\n", "invalid", raw, err)
			code = 1
			continue
		}
		ok, rule := sc.Decide(u)
		verdict := "in-scope"
		if !ok {
			verdict = "out"
			code = 1
		}
		extra := ""
		if ok && sc.IsTarget(u) {
			extra = "  [target host: receives -H credentials]"
		} else if ok {
			extra = "  [not a target host: credentials are not sent unless --creds-all-hosts]"
		}
		fmt.Printf("%-9s %s  rule=%s%s\n", verdict, u, rule, extra)
	}
	return code
}

var _ = scope.Host

// browserCmd implements 'pauk browser install' and 'pauk browser path'.
func browserCmd(args []string) int {
	sub := "path"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "path":
		p, err := render.FindBrowser()
		if err != nil {
			fmt.Fprintln(os.Stderr, "pauk:", err)
			return 1
		}
		fmt.Println(p)
		return 0
	case "install":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		p, err := render.Install(ctx, func(f string, a ...any) { fmt.Fprintf(os.Stderr, "pauk: "+f+"\n", a...) })
		if err != nil {
			fmt.Fprintln(os.Stderr, "pauk:", err)
			if p != "" {
				fmt.Fprintln(os.Stderr, "pauk: on Debian/Ubuntu the missing libraries are usually: libnss3 libatk1.0-0 libatk-bridge2.0-0 libcups2 libxkbcommon0 libgbm1 libasound2")
			}
			return 1
		}
		fmt.Println(p)
		return 0
	}
	fmt.Fprintln(os.Stderr, "usage: pauk browser install | pauk browser path")
	return 2
}

// serveDebug serves pprof and the engine's live counters.
func serveDebug(addr string, eng *engine.Engine, logf func(string, ...any)) (func(), error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if host, _, _ := net.SplitHostPort(ln.Addr().String()); host != "127.0.0.1" && host != "::1" {
		logf("debug endpoint listens on %s, which is not loopback: profiles and counters are readable by the network", ln.Addr())
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.HandleFunc("/debug/pauk", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(eng.Live())
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	logf("debug endpoint: http://%s/debug/pauk and /debug/pprof/", ln.Addr())
	return func() { srv.Close() }, nil
}
