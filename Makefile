VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test mac-app image clean

build:
	go build -ldflags "-X main.version=$(VERSION)" -o dist/projectvault ./cmd/projectvault

test:
	go test ./...

# ProjectVault.app, .zip and .dmg in dist/ (on a Mac).
mac-app:
	VERSION=$(VERSION) ./scripts/build-mac-app.sh

image:
	docker build --build-arg VERSION=$(VERSION) -t ghcr.io/pingpongshow/projectvault:$(VERSION) .

clean:
	rm -rf dist
