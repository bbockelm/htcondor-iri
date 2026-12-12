# htcondor-iri

GO            ?= go
GOLANGCI_LINT ?= $(shell command -v golangci-lint 2>/dev/null || echo $(HOME)/go/bin/golangci-lint)
NFPM          ?= nfpm
PYTHON        ?= python3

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

# Server to validate with `make conformance`.
IRI_BASE_URL ?= http://localhost:8443

.PHONY: all help build test test-race lint fmt vet spec generate conformance packages clean

all: build

help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "%-14s %s\n", $$1, $$2}'

build: ## Build bin/htcondor-iri
	$(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/htcondor-iri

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
	rm -rf bin dist $(CACHE_DIR)
