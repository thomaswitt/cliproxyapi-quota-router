GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)
EXT := $(if $(filter darwin,$(GOOS)),dylib,$(if $(filter windows,$(GOOS)),dll,so))
NAME := weekly-quota-router
VERSION := $(shell sed -n 's/^const pluginVersion = "\(.*\)"/\1/p' router.go)
OUT ?= dist
LIB := $(OUT)/$(NAME)-v$(VERSION).$(EXT)
PACKAGE := $(NAME)-$(GOOS)-$(GOARCH)
TAR := $(PACKAGE).tar.gz
ZIP := $(NAME)_$(VERSION)_$(GOOS)_$(GOARCH).zip
ARCHIVE_FILES := README.md config.example.yaml LICENSE LICENSE-CLIProxyAPI \
	third_party/GO-LICENSE third_party/GO-NOTICES third_party/GO-YAML-LICENSE \
	third_party/GO-YAML-NOTICE third_party/APACHE-2.0.txt third_party/UNICODE-LICENSE

# The host can load libraries from OUT. Publish only complete files at its root.
stage = set -eu; mkdir -p "$(OUT)"; out=$$(cd "$(OUT)" && pwd); \
	tmp=$$(mktemp -d "$$out/.stage.XXXXXX"); trap 'rm -rf "$$tmp"' EXIT

ifeq ($(GOOS),darwin)
MACOSX_DEPLOYMENT_TARGET ?= 13.0
CGO_CFLAGS ?= $(shell go env CGO_CFLAGS)
CGO_LDFLAGS ?= $(shell go env CGO_LDFLAGS)
darwin_min := -mmacosx-version-min=$(MACOSX_DEPLOYMENT_TARGET)
override CGO_CFLAGS := $(CGO_CFLAGS) $(darwin_min)
override CGO_LDFLAGS := $(CGO_LDFLAGS) $(darwin_min)
export CGO_CFLAGS CGO_LDFLAGS
endif

.PHONY: build package store-package test integration
build:
	@test -n "$(VERSION)"
	@$(stage); \
	CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o "$$tmp/$(NAME).$(EXT)" .; \
	mv "$$tmp/$(NAME).$(EXT)" "$(LIB)"

package: build $(ARCHIVE_FILES)
	@$(stage); \
	mkdir -p "$$tmp/$(GOOS)/$(GOARCH)"; \
	cp "$(LIB)" "$$tmp/$(GOOS)/$(GOARCH)/$(NAME).$(EXT)"; \
	COPYFILE_DISABLE=1 tar -czf "$$tmp/$(TAR)" $(ARCHIVE_FILES) -C "$$tmp" "$(GOOS)/$(GOARCH)/$(NAME).$(EXT)"; \
	cd "$$tmp"; shasum -a 256 "$(TAR)" > "$(TAR).sha256"; \
	mv "$(TAR)" "$(TAR).sha256" "$$out/"

store-package: build $(ARCHIVE_FILES)
	@$(stage); \
	cp "$(LIB)" "$$tmp/$(NAME).$(EXT)"; \
	zip -Xq "$$tmp/$(ZIP)" $(ARCHIVE_FILES); \
	cd "$$tmp"; zip -Xq "$(ZIP)" "$(NAME).$(EXT)"; \
	shasum -a 256 "$(ZIP)" > checksums.txt; \
	mv "$(ZIP)" checksums.txt "$$out/"

test:
	go test -race ./...
	go vet ./...
	node --check web/dashboard.js

integration:
	@test -n "$(CPA_SOURCE)" || { echo "Set CPA_SOURCE to a CLIProxyAPI v8.1.18 source checkout"; exit 1; }
	python3 tests/integration.py "$(CPA_SOURCE)"
