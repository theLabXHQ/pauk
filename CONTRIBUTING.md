# Contributing to PAUK

Thanks for your interest in improving PAUK. It is a web crawler for **authorized**
security reconnaissance, and contributions are welcome — bug reports, fixes,
new extraction techniques, documentation, and benchmarks.

## Ground rules

- **Safety is a feature, not an afterthought.** PAUK detects bot challenges and
  never solves them, guards against SSRF, avoids destructive actions, and redacts
  secrets in its output. Do not weaken these defaults. A change that bypasses a
  challenge/CAPTCHA, removes the address guard, or sends state-changing requests
  by default will not be merged.
- **PAUK stays a crawler.** It discovers and reports URLs and surface; it does not
  exploit, fuzz for vulnerabilities, or brute-force credentials. Keep new features
  within "find and report," HTTP-first, with the browser used only when needed.
- **Every new heuristic is a general rule**, never a rule about one target. If it
  only helps a specific site, it does not belong here.
- Be respectful in issues and pull requests.

## Development setup

You need **Go 1.26+**. No cgo, no code generation.

```sh
git clone https://github.com/theLabXHQ/pauk && cd pauk
make build            # builds ./pauk
./pauk -hh            # every flag
```

The browser-tier tests need Chromium or Chrome on your `PATH` (or set
`PAUK_BROWSER`); they skip automatically when none is found.

## Before you open a pull request

Run the same checks CI runs, and make sure they pass:

```sh
go build ./...
go vet ./...
gofmt -l cmd internal bench          # must print nothing
go test ./...                         # unit, fuzz and security tests
go test -race ./internal/sched ./internal/engine ./internal/netguard ./internal/fetch ./internal/state
```

If you add behaviour, **add a test for it** — the test beds live in `bench/bed`
and most packages have hermetic `httptest`-based tests you can follow. If you
touch anything security-related, extend the security matrix in
`internal/engine/security_test.go` (the `TestS*` cases).

## Pull-request flow

1. **Fork** the repo and create a branch for your change.
2. Make the change, add tests, keep `gofmt`/`go vet` clean.
3. Push to your fork and open a **pull request** against `main`.
4. **CI runs automatically** on your PR (build, vet, gofmt, tests, race,
   `govulncheck`). Please get it green.
5. A maintainer reviews and merges. Nothing is merged without review.

Keep PRs focused — one logical change per PR is easier to review than a large
mixed one. Explain *why* in the description, not just *what*.

## Reporting bugs

Open an issue with: what you ran (the exact command and flags), what you expected,
what happened, and the PAUK version (`pauk version`). A minimal reproducible case —
ideally a small `httptest` server or a public URL you are allowed to crawl — helps
enormously.

**Security issues:** if you find a vulnerability *in PAUK itself* (for example a
way to make the crawler reach an address its guard should block), please report it
privately to the maintainers rather than in a public issue.

## License

By contributing, you agree that your contributions are licensed under the
[MIT License](LICENSE), the same license as the project.
