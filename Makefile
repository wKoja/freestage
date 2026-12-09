VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# Where the footer's source link points by default (FREESTAGE_SOURCE_URL overrides it
# at run time). Release builds set it to the repository they were built from.
SOURCE_URL ?=
LDFLAGS = -s -w -X main.version=$(VERSION) $(if $(SOURCE_URL),-X freestage/internal/config.DefaultSourceURL=$(SOURCE_URL))
# Release binaries: servers run Linux on x86 or ARM.
PLATFORMS = linux/amd64 linux/arm64

.PHONY: generate build test run dev docker dist

# Compile the templ views (internal/web/views/*.templ) to Go.
generate:
	go tool templ generate

build: generate
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o freestage ./cmd/freestage

test: generate
	go vet ./...
	go test -race ./...

# Static release binaries plus SHA256SUMS in dist/.
dist: generate
	rm -rf dist && mkdir -p dist
	for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="$(LDFLAGS)" \
			-o dist/freestage_$(VERSION)_$${os}_$${arch} ./cmd/freestage || exit 1; \
	done
	cd dist && sha256sum freestage_* > SHA256SUMS

# Local development: regenerates views and restarts the server on every save;
# cookies work over plain HTTP.
dev:
	FREESTAGE_DEV=true FREESTAGE_DATA_DIR=./data go tool templ generate --watch --cmd="go run ./cmd/freestage serve"

docker:
	docker build --build-arg VERSION=$(VERSION) $(if $(SOURCE_URL),--build-arg SOURCE_URL=$(SOURCE_URL)) -t freestage:$(VERSION) .
