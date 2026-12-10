BINARY := obsidian-headless-syncer
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

.PHONY: build test install release clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) ./cmd/obsidian-headless-syncer

test:
	go test -race -count=1 ./cmd/... ./internal/...

install: build
	install -d /usr/local/bin
	install -m 0755 $(BINARY) /usr/local/bin/$(BINARY)

release:
	./scripts/release.sh $(VERSION)

clean:
	rm -rf $(BINARY) dist/
