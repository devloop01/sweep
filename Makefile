VERSION := $(shell git describe --tags --always 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

STATICCHECK := honnef.co/go/tools/cmd/staticcheck@2026.2.2

.PHONY: test lint build release demo

test:
	go vet ./... && go test -race ./...

# staticcheck: likely bugs, dead code and deprecated APIs that go vet misses.
# Built with this module's Go: by itself go run picks the older Go that
# staticcheck asks for, which can't read this module.
lint:
	GOTOOLCHAIN=$$(go env GOVERSION) go run $(STATICCHECK) -checks all ./...

build:
	go build -ldflags "$(LDFLAGS)" -o bin/sweep .

release:
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o dist/sweep-darwin-arm64 .

# The README recording (demo/sweep.gif). Needs vhs: brew install vhs
demo:
	go build -o demo/bin/sweep .
	demo/setup.sh
	vhs demo/sweep.tape
	rm -rf demo/bin demo/projects demo/home
