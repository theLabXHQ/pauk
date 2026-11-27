# Reproducible builds: no cgo, trimmed paths, no VCS stamping.
VERSION ?= 0.1.0
LDFLAGS  = -s -w -buildid= -X main.version=$(VERSION)
GOFLAGS  = -trimpath -buildvcs=false
PREFIX  ?= $(HOME)/.local
PLATFORMS = linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

.PHONY: build install uninstall vet dist clean
build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o pauk ./cmd/pauk

# make install puts pauk in $(PREFIX)/bin (default ~/.local/bin, which is on
# PATH on most systems); sudo make install PREFIX=/usr/local for everyone.
install: build
	@mkdir -p $(PREFIX)/bin
	install -m 0755 pauk $(PREFIX)/bin/pauk
	@echo "installed $(PREFIX)/bin/pauk"

uninstall:
	rm -f $(PREFIX)/bin/pauk

vet:
	go vet ./...
	@test -z "$$(gofmt -l cmd internal)" || (gofmt -l cmd internal; exit 1)

dist:
	@mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		echo "building $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags "$(LDFLAGS)" \
			-o dist/pauk_$(VERSION)_$${os}_$${arch}$$ext ./cmd/pauk || exit 1; \
	done
	@cd dist && sha256sum pauk_* > SHA256SUMS && cat SHA256SUMS

clean:
	rm -rf dist pauk
