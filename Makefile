# Both Go modules build from this checkout. Keep the service and test fixtures local.
.DEFAULT_GOAL := help
SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
export GOWORK=off
# Respect both modules’ patched toolchain preference and newer local Go releases.
export GOTOOLCHAIN ?= auto
export CGO_ENABLED=1

SERVER_PACKAGES := ./cmd/... ./internal/... ./migrations ./pkg/...
CLIENT_PACKAGES := ./...
GOVULNCHECK ?= go run golang.org/x/vuln/cmd/govulncheck@v1.11.0
OFFLINE := env GOPROXY=off GONOPROXY=none GOVCS='*:off'

.PHONY: help deps build demo test race memory upload-bench vet fmt-check check security clean
help:
	@printf '%s\n' \
	  'make deps       Download the dependencies pinned in both Go modules' \
	  'make build      Build rag, ragctl and ragd in bin/' \
	  'make demo       Run a disposable, local HTTPS round trip' \
	  'make check      Check formatting, run go vet and execute local tests' \
	  'make security   Verify modules and check known Go advisories (online)' \
	  'make race       Run local tests with the race detector' \
	  'make memory     Exercise 16 concurrent manifest uploads locally' \
	  'make upload-bench  Time a local 3,770-file upload (allow 4 GiB free)' \
	  'make clean      Remove the three binaries built here'

deps:
	go -C nas_server mod download
	go -C nas_client mod download

build:
	@mkdir -p bin
	go -C nas_server build -mod=readonly -o ../bin/ ./cmd/ragd ./cmd/ragctl
	go -C nas_client build -mod=readonly -o ../bin/ ./cmd/rag

demo: build
	@python3 scripts/demo.py

check: fmt-check vet test

security:
	go -C nas_server mod verify
	go -C nas_client mod verify
	# Start in each module so the scanner sees the compiler selected by go.mod.
	cd nas_server && $(GOVULNCHECK) ./cmd/...
	cd nas_client && $(GOVULNCHECK) ./cmd/...

fmt-check:
	@gofmt -l nas_server/cmd nas_server/internal nas_server/migrations nas_server/pkg \
	  nas_client/cmd nas_client/internal nas_client/migrations nas_client/skills nas_client/tests | \
	  awk '{ print "Run gofmt on:", $$0; bad=1 } END { exit bad }'

vet:
	$(OFFLINE) go -C nas_server vet -mod=readonly $(SERVER_PACKAGES)
	$(OFFLINE) go -C nas_client vet -mod=readonly $(CLIENT_PACKAGES)

race: TEST_FLAGS := -race
race: test

test:
	$(OFFLINE) go -C nas_server test -mod=readonly -count=1 $(TEST_FLAGS) $(SERVER_PACKAGES)
	$(OFFLINE) go -C nas_client test -mod=readonly -count=1 $(TEST_FLAGS) $(CLIENT_PACKAGES)

memory:
	$(OFFLINE) RAG_MEMORY_LOAD=1 go -C nas_client test -mod=readonly -count=1 -v -run '^TestDaemonManifestMemory$$' ./tests

upload-bench:
	$(OFFLINE) RAG_UPLOAD_BENCH=1 go -C nas_client test -mod=readonly -count=1 -timeout 15m -v -run '^TestLargeProjectPush$$' ./tests

clean:
	rm -f bin/rag bin/ragd bin/ragctl
