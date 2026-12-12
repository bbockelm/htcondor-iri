# htcondor-iri

GO            ?= go
GOLANGCI_LINT ?= $(shell command -v golangci-lint 2>/dev/null || echo $(HOME)/go/bin/golangci-lint)
NFPM          ?= nfpm
PYTHON        ?= python3
NPM           ?= npm

BIN     := bin/htcondor-iri
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

# Pinned IRI contract: the v2 OpenAPI document at this docs commit.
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

.PHONY: all help build build-bin build-noweb web web-install test-web htcondordb demo test-demo test-integration test-integration-linux test test-race lint fmt vet spec generate conformance dist-bin tarballs packages checksums release-artifacts clean

all: build

help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "%-14s %s\n", $$1, $$2}'

build: web ## Build bin/htcondor-iri with the web interface embedded
	$(GO) build -trimpath -tags '$(GOTAGS)' -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/htcondor-iri

build-bin: ## Build bin/htcondor-iri, embedding the pages make web left in webui/dist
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

# htcondordb at the version test/deps/go.mod requires, for `htcondor-iri demo`.
htcondordb: ## Build bin/htcondordb at the version test/deps pins (for the demo)
	cd test/deps && GOWORK=off $(GO) build -trimpath -o ../../bin/htcondordb github.com/htcondor/htcondordb/cmd/htcondordb

demo: build htcondordb ## Run `htcondor-iri demo` (HTCondor's sbin and bin on PATH; DEMO_ARGS for flags)
	$(BIN) demo $(DEMO_ARGS)

test-demo: build htcondordb ## The demo end to end, and its browser login test (HTCondor on PATH)
	IRI_DEMO_BROWSER=1 IRI_DEMO_BINARY=$(CURDIR)/$(BIN) IRI_DEMO_HTCONDORDB=$(CURDIR)/bin/htcondordb $(GO) test -count=1 -run TestDemo -v ./internal/demo/

# Tier-1 integration tests: go test against a personal HTCondor, no Docker.
TIER1_PKGS := $(shell grep '^\./' test/tier1/packages)

test-integration: ## Tier-1 integration tests (test/tier1/packages): HTCondor on PATH; htcondordb from IRI_TEST_HTCONDORDB, PATH or bin/
	IRI_REQUIRE_CONDOR=1 IRI_TEST_HTCONDORDB="$${IRI_TEST_HTCONDORDB:-$$(command -v htcondordb || echo $(CURDIR)/bin/htcondordb)}" \
		$(GO) test -count=1 -v $(TIER1_PKGS)

test-integration-linux: ## The tier-1 tests on Linux, in the AP test image as an ordinary user (Docker), as CI runs them
	test/tier1/run.sh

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

# Release artifacts, all for Linux, in dist/:
#   htcondor-iri_<version>_linux_<arch>.tar.gz          arch: amd64, arm64
#   htcondor-iri-<version>-<release>.<dist>.<arch>.rpm  dist: el9, el10; arch: x86_64, aarch64
#   htcondor-iri_<version>-<release>_<arch>.deb         arch: amd64, arm64
#   SHA256SUMS
# <version> is VERSION without its leading v; packaging/version.sh splits it
# into the packages' version and release.
DIST_DIR     := dist
DIST_ARCHES  ?= amd64 arm64
RPM_DISTS    ?= el9 el10
DIST_VERSION  = $(patsubst v%,%,$(VERSION))
DIST_FILES   := LICENSE README.md examples

dist-bin: web ## Static Linux binaries for DIST_ARCHES in dist/linux_<arch>/
	@for arch in $(DIST_ARCHES); do \
		GOOS=linux GOARCH=$$arch CGO_ENABLED=0 $(MAKE) --no-print-directory build-bin \
			VERSION=$(VERSION) BIN=$(DIST_DIR)/linux_$$arch/htcondor-iri || exit 1; \
	done

tarballs: dist-bin ## Tarballs: the binary, LICENSE, README.md, examples/
	@set -e; for arch in $(DIST_ARCHES); do \
		name=htcondor-iri_$(DIST_VERSION)_linux_$$arch; \
		rm -rf $(DIST_DIR)/$$name; mkdir -p $(DIST_DIR)/$$name; \
		cp $(DIST_DIR)/linux_$$arch/htcondor-iri $(DIST_DIR)/$$name/; \
		cp -R $(DIST_FILES) $(DIST_DIR)/$$name/; \
		tar -czf $(DIST_DIR)/$$name.tar.gz -C $(DIST_DIR) $$name; \
		rm -rf $(DIST_DIR)/$$name; \
		echo $(DIST_DIR)/$$name.tar.gz; \
	done

packages: dist-bin ## RPMs for RPM_DISTS and debs, with nfpm (packaging/nfpm.yaml)
	@set -e; set -- $$(packaging/version.sh "$(VERSION)"); pv=$$1; pr=$$2; \
	for arch in $(DIST_ARCHES); do \
		mkdir -p $(DIST_DIR)/.stage; \
		cp $(DIST_DIR)/linux_$$arch/htcondor-iri $(DIST_DIR)/.stage/htcondor-iri; \
		for d in $(RPM_DISTS); do \
			PKG_ARCH=$$arch PKG_VERSION=$$pv PKG_RELEASE=$$pr.$$d \
				$(NFPM) package --config packaging/nfpm.yaml --packager rpm --target $(DIST_DIR)/; \
		done; \
		PKG_ARCH=$$arch PKG_VERSION=$$pv PKG_RELEASE=$$pr \
			$(NFPM) package --config packaging/nfpm.yaml --packager deb --target $(DIST_DIR)/; \
	done; \
	rm -rf $(DIST_DIR)/.stage

checksums: ## SHA256SUMS of the tarballs and packages in dist/
	cd $(DIST_DIR) && shasum -a 256 *.tar.gz *.rpm *.deb > SHA256SUMS && cat SHA256SUMS

release-artifacts: tarballs packages checksums ## Everything a GitHub release carries

clean: ## Remove build outputs and caches
	rm -rf bin dist $(CACHE_DIR) $(WEB_DIR)/.next $(WEB_DIR)/out
	find $(WEB_DIST) -mindepth 1 ! -name .keep -delete
