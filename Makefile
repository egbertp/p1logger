.PHONY: default check test build snapshot cross clean

BINARY  := p1logger
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# Every target shipped in a release (GOOS/GOARCH[/GOARM]).
PLATFORMS := \
	linux/amd64 linux/arm64 linux/arm/7 \
	windows/amd64 windows/arm64 \
	darwin/amd64 darwin/arm64 \
	openbsd/amd64 openbsd/arm64 openbsd/arm/7 \
	freebsd/amd64 freebsd/arm64 freebsd/arm/7 \
	netbsd/amd64 netbsd/arm64 netbsd/arm/7

default: check test build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) .

test:
	go test -race -cover ./...

check:
	golangci-lint run

# Same matrix as a release, without publishing (needs goreleaser).
snapshot:
	goreleaser release --snapshot --clean --skip=docker,sbom

# Plain-Go cross compile of every target into dist-cross/ (no goreleaser needed).
cross:
	@set -e; for p in $(PLATFORMS); do \
		os=$${p%%/*}; rest=$${p#*/}; arch=$${rest%%/*}; arm=$${rest#*/}; \
		[ "$$arm" = "$$rest" ] && arm=""; \
		ext=""; [ "$$os" = windows ] && ext=.exe; \
		out=dist-cross/$(BINARY)_$${os}_$${arch}$${arm:+v$$arm}$$ext; \
		echo "  $$out"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch GOARM=$$arm go build -trimpath -ldflags="$(LDFLAGS)" -o $$out .; \
	done

clean:
	rm -rf $(BINARY) dist dist-cross
