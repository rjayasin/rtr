BINARY  := rtr
GO      := go
ARGS    ?=
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

.DEFAULT_GOAL := run

## run: compile and launch rtr (pass flags with ARGS="--config ...")
.PHONY: run
run: build
	./$(BINARY) $(ARGS)

## build: compile the binary
.PHONY: build
build:
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BINARY) .

## test: run the test suite (with the race detector, matching CI)
.PHONY: test
test:
	$(GO) test -race ./...

## cover: run the tests and show how much of each function they cover
.PHONY: cover
cover:
	$(GO) test -coverprofile=cover.out -coverpkg=$$($(GO) list ./... | grep -v sshtest | paste -sd, -) ./...
	$(GO) tool cover -func=cover.out

## fuzz: run every fuzz target in turn, for FUZZTIME each (default 30s)
FUZZTIME ?= 30s
.PHONY: fuzz
fuzz:
	@set -e; for f in $$(grep -rlE '^func Fuzz' --include='*_test.go' internal); do \
		for t in $$(sed -nE 's/^func (Fuzz[A-Za-z0-9_]*)\(.*/\1/p' $$f); do \
			$(GO) test -run '^$$' -fuzz "^$$t\$$" -fuzztime $(FUZZTIME) ./$$(dirname $$f); \
		done; \
	done

## vet: run go vet
.PHONY: vet
vet:
	$(GO) vet ./...

## lint: run staticcheck with all checks (including ST stylechecks)
.PHONY: lint
lint:
	$(GO) run honnef.co/go/tools/cmd/staticcheck@v0.8.2 -checks=all ./...

## fmt: format all Go sources
.PHONY: fmt
fmt:
	gofmt -w .

## screenshot: re-render docs/screenshot.png from fabricated data (needs Chrome)
.PHONY: screenshot
screenshot:
	./docs/screenshot.sh

## install: install rtr to GOBIN/PATH
.PHONY: install
install:
	$(GO) install .

## clean: remove the built binary
.PHONY: clean
clean:
	rm -f $(BINARY)

## help: list available targets
.PHONY: help
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //'
