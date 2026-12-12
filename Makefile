# htcondor-iri

GO            ?= go
GOLANGCI_LINT ?= $(shell command -v golangci-lint 2>/dev/null || echo $(HOME)/go/bin/golangci-lint)
NFPM          ?= nfpm
PYTHON        ?= python3
NPM           ?= npm

BIN     := bin/htcondor-iri
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

# Pinned IRI contract (DESIGN.md, "Target contract").
IRI_DOCS_REPO   := https://github.com/doe-iri/iri-facility-api-docs
IRI_DOCS_COMMIT := dd6be3096c3125c06ea7b41bd81bebc16859a0ed
SPEC_DIR        := spec
SPEC_FILE       := $(SPEC_DIR)/all_spec_v2.yaml
CACHE_DIR       := .cache
IRI_DOCS_DIR    := $(CACHE_DIR)/iri-facility-api-docs

# The web interface: a Next.js static export (web/out), copied into
# webui/dist and embedded with the embed_web tag. The export is built,
# never committed.
WEB_DIR  := web
WEB_DIST := webui/dist
GOTAGS   := embed_web

# Server to validate with `make conformance`.
IRI_BASE_URL ?= http://localhost:8443

.PHONY: all help build build-noweb web web-install test-web test test-race lint fmt vet spec generate conformance packages clean

all: build

help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "%-14s %s\n", $$1, $$2}'

build: web ## Build bin/htcondor-iri with the web interface embedded
	$(GO) build -trimpath -tags '$(GOTAGS)' -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/htcondor-iri

build-noweb: ## Build bin/htcondor-iri without the web pages (no Node.js needed)
	$(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/htcondor-iri

web-install: $(WEB_DIR)/node_modules/.package-lock.json ## Install the web interface's npm dependencies

$(WEB_DIR)/node_modules/.package-lock.json: $(WEB_DIR)/package.json $(WEB_DIR)/package-lock.json
	cd $(WEB_DIR) && $(NPM) ci --no-audit --no-fund

# A clean build each time: an incremental one can leave stale chunks.
web: web-install ## Build the web interface's static export into webui/dist
	rm -rf $(WEB_DIR)/.next $(WEB_DIR)/out
	cd $(WEB_DIR) && $(NPM) run build
	find $(WEB_DIST) -mindepth 1 ! -name .keep -delete
	cp -R $(WEB_DIR)/out/. $(WEB_DIST)/

test-web: web ## Browser tests of the web interface (Playwright, headless Chromium; stub OIDC issuer)
	test/webui/run.sh

test: ## Unit tests
	$(GO) test ./...

test-race: ## Unit tests with the race detector
	$(GO) test -race ./...

lint: ## golangci-lint
	$(GOLANGCI_LINT) run ./...

fmt: ## gofmt
	$(GO) fmt ./...

vet: ## go vet
	$(GO) vet ./...

spec: $(SPEC_FILE) ## Fetch the pinned IRI v2 OpenAPI spec

$(SPEC_FILE):
	mkdir -p $(SPEC_DIR)
	curl -fsSL -o $@ https://raw.githubusercontent.com/doe-iri/iri-facility-api-docs/$(IRI_DOCS_COMMIT)/specification-v2/openapi/all_spec_v2.yaml

generate: $(SPEC_FILE) ## Generate server code from the pinned spec
	$(GO) generate ./...

$(IRI_DOCS_DIR):
	mkdir -p $(CACHE_DIR)
	git clone --quiet $(IRI_DOCS_REPO) $@
	git -C $@ checkout --quiet $(IRI_DOCS_COMMIT)

# site-validation.py exits 0 whatever it finds; read the reports it writes.
conformance: $(IRI_DOCS_DIR) ## Run IRI's site validator against IRI_BASE_URL (token in IRI_API_TOKEN)
	cd $(IRI_DOCS_DIR)/verification && ./bootstrap.sh
	cd $(IRI_DOCS_DIR)/verification && .venv/bin/python site-validation.py \
		--official-schema ../specification-v2/openapi/all_spec_v2.yaml \
		--sites $(IRI_BASE_URL)
	@echo "Reports: $(IRI_DOCS_DIR)/verification/output/"

packages: build ## Build RPM and deb packages with nfpm
	mkdir -p dist
	VERSION=$(VERSION) $(NFPM) package --packager rpm --target dist/
	VERSION=$(VERSION) $(NFPM) package --packager deb --target dist/

clean: ## Remove build outputs and caches
	rm -rf bin dist $(CACHE_DIR) $(WEB_DIR)/.next $(WEB_DIR)/out
	find $(WEB_DIST) -mindepth 1 ! -name .keep -delete
