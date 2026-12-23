GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)
EXT := $(if $(filter darwin,$(GOOS)),dylib,$(if $(filter windows,$(GOOS)),dll,so))
NAME := weekly-quota-router
VERSION := $(shell sed -n 's/^const pluginVersion = "\(.*\)"/\1/p' router.go)
OUT ?= dist
HISTORY_DB ?= $(HOME)/.local/share/cliproxyapi/weekly-quota-router/history.db
LIB := $(OUT)/$(NAME)-v$(VERSION).$(EXT)
PACKAGE := $(NAME)-$(GOOS)-$(GOARCH)
TAR := $(PACKAGE).tar.gz
ZIP := $(NAME)_$(VERSION)_$(GOOS)_$(GOARCH).zip
SHA256 := $(if $(filter darwin,$(GOOS)),shasum -a 256,sha256sum)
ARCHIVE_FILES := README.md TECHNICAL-BACKGROUND.md config.example.yaml LICENSE LICENSE-CLIProxyAPI \
	scripts/quota-project scripts/quota-issues scripts/quota-review docs/projects.md docs/affinity-preference.md docs/claude-pacing-plan.md docs/dashboard.png docs/usage.sql \
	docs/patches/cliproxyapi-v8.1.29-binding-restore.patch web/pricing.js \
	third_party/GO-LICENSE third_party/GO-NOTICES third_party/GO-YAML-LICENSE \
	third_party/GO-YAML-NOTICE third_party/GO-SQLITE3-LICENSE \
	third_party/APACHE-2.0.txt third_party/UNICODE-LICENSE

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

.PHONY: version build package store-package store-checksums test integration check-prices report-prices
build:
	@test -n "$(VERSION)"
	@$(stage); \
	CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o "$$tmp/$(NAME).$(EXT)" .; \
	mv "$$tmp/$(NAME).$(EXT)" "$(LIB)"

# Packages remain portable when building without local history or for another OS.
# Use check-prices explicitly to require complete coverage before tagging.
check-prices report-prices: export QUOTA_PRICE_HISTORY = $(HISTORY_DB)
check-prices:
	go test -count=1 -v -run '^TestObservedClaudePrices$$' .

report-prices:
	@if [ -f "$$QUOTA_PRICE_HISTORY" ]; then \
		go test -count=1 -run '^TestObservedClaudePrices$$' . || \
			echo "Warning: Claude price coverage check failed. Run make check-prices for details." >&2; \
	fi

package: report-prices build $(ARCHIVE_FILES)
	@$(stage); \
	mkdir -p "$$tmp/$(GOOS)/$(GOARCH)"; \
	cp "$(LIB)" "$$tmp/$(GOOS)/$(GOARCH)/$(NAME).$(EXT)"; \
	COPYFILE_DISABLE=1 tar -czf "$$tmp/$(TAR)" $(ARCHIVE_FILES) -C "$$tmp" "$(GOOS)/$(GOARCH)/$(NAME).$(EXT)"; \
	cd "$$tmp"; $(SHA256) "$(TAR)" > "$(TAR).sha256"; \
	mv "$(TAR)" "$(TAR).sha256" "$$out/"

store-package: report-prices build $(ARCHIVE_FILES)
	@$(stage); \
	cp "$(LIB)" "$$tmp/$(NAME).$(EXT)"; \
	zip -Xq "$$tmp/$(ZIP)" $(ARCHIVE_FILES); \
	cd "$$tmp"; zip -Xq "$(ZIP)" "$(NAME).$(EXT)"; \
	$(SHA256) "$(ZIP)" > checksums.txt; \
	mv "$(ZIP)" checksums.txt "$$out/"

# Assemble the release manifest only after every required target is present.
store-checksums:
	@$(stage); cd "$$out"; \
	for os in darwin linux windows; do \
		for arch in amd64 arm64; do \
			$(SHA256) "$(NAME)_$(VERSION)_$${os}_$${arch}.zip" >> "$$tmp/checksums.txt"; \
		done; \
	done; \
	mv "$$tmp/checksums.txt" checksums.txt

version:
	@echo "$(VERSION)"

test:
	go test -race ./...
	go vet ./...
	node --check web/dashboard.js
	node --test tests/*.test.cjs
	python3 -B tests/test_quota_project.py
	python3 -B tests/test_quota_issues.py
	python3 -B tests/test_quota_review.py

integration:
	@test -n "$(CPA_SOURCE)" || { echo "Set CPA_SOURCE to a CLIProxyAPI source checkout, e.g. v8.1.29"; exit 1; }
	python3 tests/integration.py "$(CPA_SOURCE)"
