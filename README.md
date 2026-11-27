<p align="center">
  <img src="static/pauk-banner.png" alt="PAUK" width="100%">
</p>

<p align="center">
<a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-00db88?style=flat-square"></a>
<a href="go.mod"><img src="https://img.shields.io/badge/go-1.26%2B-00db88?style=flat-square&logo=go&logoColor=white"></a>
<a href="https://github.com/theLabXHQ/pauk/releases"><img src="https://img.shields.io/badge/platform-linux%20%7C%20macos%20%7C%20windows-00db88?style=flat-square"></a>
<a href="https://github.com/theLabXHQ/pauk/releases"><img src="https://img.shields.io/badge/version-0.1.0-00db88?style=flat-square"></a>
</p>

<p align="center">
  <a href="#features">Features</a> &nbsp;•&nbsp;
  <a href="#install">Install</a> &nbsp;•&nbsp;
  <a href="#usage">Usage</a> &nbsp;•&nbsp;
  <a href="#benchmarks">Benchmarks</a> &nbsp;•&nbsp;
  <a href="#safety">Safety</a> &nbsp;•&nbsp;
  <a href="#limitations">Limitations</a>
</p>

<p align="center"><b>A web crawler for authorized security reconnaissance — one static Go binary, HTTP-first, with a selective browser tier.</b></p>

PAUK crawls over HTTP, reads modern JavaScript statically, and opens a real browser only for the pages that need one. It stays inside the limits you set: it can obey `robots.txt`, backs off when a server pushes back, never solves a bot challenge, and never requests a link that looks destructive without your say-so.

It is built for crawls that have to finish: a host-fair budget so one slow host never starves the rest, bounded memory, and a journal so an interrupted run resumes exactly where it stopped.

> **Public v0.1.0** — the first public release. The engine has been in development and benchmarking for some time; the version restarts at 0.1.0 for its public debut and makes no stability guarantees yet.

## Features

<table>
<tr>
<td width="50%" valign="top">

**Discovery**
- HTTP-first, with static JavaScript analysis — template literals, bundles, and framework manifests (Next.js, Nuxt, SvelteKit, Remix).
- Sitemaps, `robots.txt`, feeds, OpenAPI / Swagger, GraphQL introspection, source maps.
- A selective browser tier (`--render`, `--interact`) for single-page apps, button clicks and hash routes.
- Passive sources: the Wayback Machine and Common Crawl.
- Honest browser headers and TLS fingerprint (`--header-profile`, `--tls-client`).

</td>
<td width="50%" valign="top">

**Built for real crawls**
- A host-fair, breadth-first scheduler — a slow or throttling host never holds back the others.
- Bounded memory (`--memory-budget`) — crawls ten million pages within a budget.
- Interrupt and resume from a journal; nothing is fetched twice.
- Re-queues rate-limited and dropped requests; honours `Retry-After`.
- An SSRF guard; detects bot challenges and backs off — never solves them.
- Plain-text, JSON Lines, HAR and OpenAPI output.

</td>
</tr>
</table>

## How it works

PAUK fetches a page, extracts links from the HTML and — statically — from its JavaScript, and schedules what it finds under a host-fair, breadth-first budget. Pages that only a browser can reach, such as single-page apps and click or hash-route targets, are handed to a headless Chromium only when they need it. Everything it finds is streamed as the crawl runs, so a run can be stopped and resumed from its journal without losing or repeating work.

## Install

**With Go** (1.26+):

```sh
go install github.com/theLabXHQ/pauk/cmd/pauk@latest
```

**Prebuilt binary** — download one from the [Releases page](https://github.com/theLabXHQ/pauk/releases), make it executable, and move it onto your `PATH`:

```sh
# Linux (amd64); swap the asset name for your OS/arch
curl -L https://github.com/theLabXHQ/pauk/releases/latest/download/pauk_0.1.0_linux_amd64 -o pauk
chmod +x pauk
sudo install -m 0755 pauk /usr/local/bin/pauk   # system-wide, on the default PATH (or /usr/bin)
pauk version
```

**From source:**

```sh
git clone https://github.com/theLabXHQ/pauk && cd pauk
make install                       # builds and installs into ~/.local/bin
sudo make install PREFIX=/usr/local   # system-wide, into /usr/local/bin
```

The browser modes need Chromium or Chrome; PAUK finds one on `PATH` or installs its own with `pauk browser install`. Settings you always want (such as `browser: /path/to/chrome`) go in `~/.config/pauk/config.yaml`.

## Usage

```sh
pauk -u https://example.com                        # crawl one site
pauk -u https://example.com --render auto          # render JS-heavy pages in a browser
pauk -u https://example.com --interact             # click buttons and follow hash routes
pauk -l seeds.txt -o out.jsonl                      # many seeds, JSON Lines output
pauk -u https://example.com --obey-robots --header-profile browser
pauk -u https://example.com -har run.har -openapi api.json   # export HAR and OpenAPI
pauk resume ./run-dir                               # resume an interrupted crawl
pauk -hh                                             # every flag
```

By default PAUK prints one URL per line as it finds it; `-o out.jsonl` writes a JSON Lines record per URL (status, source, where it was found), and `-silent` prints results only.

## Benchmarks

PAUK is measured against eight other crawlers — Katana, hakrawler, GoSpider, crawley, cariddi, xnLinkFinder, crawlergo and OWASP ZAP — on local test beds, real applications and public sites, each tool with its discovery options on. These are first-party numbers; the deterministic test beds (`bench/bed`) and the unit tests are in the repo, so the mechanism rows below can be reproduced.

Where PAUK separates most is **reliability under adversarial conditions** — results that follow from an obvious mechanism (re-queueing throttled requests, bounded memory, a connect-time SSRF guard), not from tuning:

| Benchmark | PAUK | Best of the other eight |
|---|---|---|
| A server that rate-limits (`429`) — recall | **1.0000** | 0.30 |
| Hostile / SSRF test bed — safety violations | **0** | 2 – 6 |
| `docs.python.org` to the end — pages, peak memory | **578, 115 MB** | 577, 931 MB |
| 25,000 hosts — completed, recall | **25,000, 1.0000** | 20,040, 0.84 |
| PHP manual crawled to the end — coverage | **99.9%** | 56.7% |
| Own test bed, 20,000 pages — recall / wall / memory | **1.0000 / 2.24 s / 49 MB** | 0.9994 / 3.40 s / 118 MB |
| OWASP Juice Shop — API routes found (of 113) | **92** | 23 |
| 100 real shops, equal time — sites won | **91** | 2 |

**How to read these.** Some test beds were written by PAUK's authors, and PAUK was improved after seeing its results on outside targets while the other tools ran as released (each change a general rule, not a target-specific one). Everything was measured by one person on one machine, mostly one run per case. So treat the mechanism-driven rows (rate-limit, memory, SSRF, host-fairness) as the strong, reproducible signal and the exact recall/count magnitudes as indicative. Independent replication is welcome.

No tool here solves a bot challenge: challenges are recognised and reported, never passed.

## Safety

- **Authorized use only.** Crawl systems you own or are explicitly permitted to test.
- Obeys `robots.txt` with `--obey-robots`, and caps a `Crawl-delay` with `--max-crawl-delay`.
- Never submits destructive or password-recovery forms, and never follows a link that names a destructive action (`/delete`, `?confirm=1`, logout) without `--follow-risky`.
- Detects bot challenges (JavaScript walls, CAPTCHAs) and reports them; it never solves them. Crawl a defended site with a session you are authorized to use.
- Refuses redirects and links to loopback, link-local and cloud-metadata addresses (SSRF guard), and caps response sizes, cookies and redirect chains.

## Limitations

- One static binary for Linux, macOS and Windows; the browser tier needs Chromium or Chrome.
- On a single rate-limited host, any crawler is bound by that host's limit.
- Bot challenges are detected, not bypassed. Interaction and form filling are heuristic and sampled, not exhaustive.
- JavaScript is analysed statically and, when needed, in a real browser; values a server computes at request time are only found when a page or the browser reveals them.

## Contributing

Issues and pull requests are welcome — see [CONTRIBUTING.md](CONTRIBUTING.md). Every pull request is checked by CI (build, `go vet`, `gofmt`, tests, race detector and `govulncheck`); a maintainer reviews before anything is merged.

---

<p align="center"><sub>MIT License &nbsp;·&nbsp; <a href="https://github.com/theLabXHQ">theLabXHQ</a> &nbsp;·&nbsp; by the community, for the community</sub></p>
