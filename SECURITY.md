# Security Policy

PAUK is a tool for **authorized** security reconnaissance. Two kinds of security
report matter here, and they are handled differently.

## Reporting a vulnerability in PAUK itself

If you find a weakness in PAUK as a program — for example a way to make the
crawler reach an address its guard should block (SSRF), a crash or resource
exhaustion triggered by a hostile response, a way to make it leak a secret the
operator supplied, or a way to make it send a request its safety rules should
have refused — please report it **privately**:

- Open a [GitHub Security Advisory](https://github.com/theLabXHQ/pauk/security/advisories/new)
  for this repository (preferred), or
- contact the maintainers privately through the theLabXHQ organization.

Please do **not** open a public issue for these. Include a minimal reproduction
(ideally a small `httptest` server or a URL you are permitted to use), the PAUK
version (`pauk version`), and the platform. We aim to acknowledge within a few
days and to fix confirmed issues before any public disclosure.

## What is *not* a vulnerability in PAUK

PAUK is a crawler; pointing it at a site is its purpose. Reports that a site can
be crawled, that `--header-profile browser` / `--tls-client` present as a real
browser, or that the tool can be run against a target are out of scope — these
are intended behaviour. Note that PAUK **detects** bot challenges and CAPTCHAs
and never solves them; a request to add challenge-solving or evasion is not a
security report and will be declined.

## Supported versions

PAUK is pre-1.0 and under active development. Security fixes land on `main` and
in the latest release; there are no long-term support branches yet.

## Our own hygiene

Dependencies are kept current and scanned: CI runs
[`govulncheck`](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck) on every
push and pull request, and the build is cgo-free and reproducible.
