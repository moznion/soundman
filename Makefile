GO ?= go
CONFIG ?= examples/config.yaml
FUZZTIME ?= 30s
FUZZTARGET ?=
E2E_ARGS ?=
# Keep in sync with .github/workflows/ci.yml.
GOVULNCHECK_VERSION ?= v1.9.0
CROSS_TARGETS := linux/amd64 linux/arm64 darwin/arm64

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help
	@awk -F ':.*## ' '/^[a-z0-9-]+:.*## / { printf "%-14s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build ./soundman
	$(GO) build -o soundman ./cmd/soundman

.PHONY: install
install: ## Install soundman with go install
	$(GO) install ./cmd/soundman

.PHONY: run
run: build ## Run soundman (CONFIG=examples/config.yaml)
	./soundman run -c "$(CONFIG)"

.PHONY: check
check: vet lint complexity test-race test cross-build ## Run the main CI checks (no vulncheck, e2e or fuzz)

.PHONY: test
test: ## Run the tests, including the long drift simulations
	$(GO) test ./...

.PHONY: test-race
test-race: ## Run the tests with the race detector (skips the long simulations)
	$(GO) test -race ./...

.PHONY: vet
vet: ## Run go vet
	$(GO) vet ./...

.PHONY: lint
lint: ## Run golangci-lint
	golangci-lint run ./...

.PHONY: complexity
complexity: ## Check function complexity with cccc
	cccc .

.PHONY: fmt
fmt: ## Format the Go code
	$(GO) fmt ./...

.PHONY: vulncheck
vulncheck: ## Run govulncheck
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

.PHONY: cross-build
cross-build: ## Build for every CI target without cgo
	@set -e; for t in $(CROSS_TARGETS); do \
		echo "build $$t"; \
		CGO_ENABLED=0 GOOS="$${t%/*}" GOARCH="$${t#*/}" $(GO) build ./...; \
	done

.PHONY: fuzz
fuzz: ## Run the fuzz targets (FUZZTIME=30s FUZZTARGET=FuzzDecode)
	scripts/fuzz.sh $(FUZZTIME) $(FUZZTARGET)

.PHONY: e2e
e2e: ## Run the e2e and soak tests in Docker (SOAK_SECONDS=60 E2E_ARGS=all)
	e2e/run.sh $(E2E_ARGS)

.PHONY: web
web: ## Build the browser demo into web/
	GOOS=wasip1 GOARCH=wasm $(GO) build -buildmode=c-shared -trimpath -ldflags='-s -w' -o web/soundman.wasm ./cmd/soundman-wasm
	cp examples/config.yaml web/example.yaml
	GO="$(GO)" scripts/web-licenses.sh > web/licenses.txt

.PHONY: web-test
web-test: web ## Test the browser demo's engine (requires Node.js)
	node --test cmd/soundman-wasm/engine.test.mjs

.PHONY: web-serve
web-serve: web ## Serve the browser demo at http://localhost:8000 (requires Python 3)
	python3 -m http.server --bind 127.0.0.1 --directory web 8000

.PHONY: clean
clean: ## Remove the build outputs
	rm -f soundman web/soundman.wasm web/example.yaml web/licenses.txt
