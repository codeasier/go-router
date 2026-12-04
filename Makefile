.PHONY: build build-all test vet fmt run clean image smoke-container

VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X github.com/codeasier/go-router/internal/version.Version=$(VERSION) \
	-X github.com/codeasier/go-router/internal/version.Commit=$(COMMIT) \
	-X github.com/codeasier/go-router/internal/version.Date=$(DATE)

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/go-router ./cmd/go-router

build-all:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/go-router ./cmd/go-router
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/go-router-dashboard ./cmd/go-router-dashboard

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

run:
	go run ./cmd/go-router

image:
	docker build --target runtime --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) -t go-router:$(VERSION) .

smoke-container:
	python3 scripts/smoke-container.py

clean:
	rm -rf bin
