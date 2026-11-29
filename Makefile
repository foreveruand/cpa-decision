GO_IMAGE ?= golang:1.25
OUT ?= decision.so

# Build inside Docker so the library links against the same glibc family as
# the eceasy/cli-proxy-api image (Debian). Requires cgo and a C compiler.
build:
	docker run --rm -v "$(CURDIR)":/src -w /src -e GOTOOLCHAIN=auto -e CGO_ENABLED=1 $(GO_IMAGE) \
		bash -c 'go vet ./... && go test -count=1 ./... && go build -buildmode=c-shared -trimpath -ldflags="-s -w" -o $(OUT) . && rm -f $(basename $(OUT)).h'

test:
	docker run --rm -v "$(CURDIR)":/src -w /src -e GOTOOLCHAIN=auto -e CGO_ENABLED=1 $(GO_IMAGE) go test -count=1 -v ./...

.PHONY: build test
