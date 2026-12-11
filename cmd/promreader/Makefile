GO ?= go

.PHONY: vendor build test
# Apply both modules' wire compatibility patches after resolving dependencies.
vendor:
	$(GO) mod vendor
	@set -e; cd ../..; while IFS= read -r patch; do git apply --directory=cmd/promreader "patches/$$patch"; done < patches/series
	@set -e; backend=$$($(GO) list -mod=mod -m -f '{{.Dir}}' github.com/go-graphite/go-carbon); \
		patch --batch --fuzz=0 -p1 < "$$backend/patches/vellum-builder-reuse.patch"; \
		patch --batch --fuzz=0 -p1 < "$$backend/patches/protobuf-json-stable-spacing.patch"

build:
	$(GO) build -mod=vendor -tags=promreader .

test:
	$(GO) test -mod=vendor -tags=promreader .
