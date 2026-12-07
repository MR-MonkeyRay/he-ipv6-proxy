GO         ?= go
MODULE     := github.com/MR-MonkeyRay/he-ipv6-proxy
BINARY     := bin/he-ipv6-proxy
VERSION    ?= $(shell tr -d '[:space:]' < VERSION)
GIT_COMMIT ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
BUILD_TIME ?= $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')

LDFLAGS := -s -w \
	-X $(MODULE)/internal/version.version=$(VERSION) \
	-X $(MODULE)/internal/version.gitCommit=$(GIT_COMMIT) \
	-X $(MODULE)/internal/version.buildTime=$(BUILD_TIME)

HAS_CC := $(shell command -v cc >/dev/null 2>&1 && echo 1)

.PHONY: all build fmt fmt-check vet lint test check package clean

all: check build

build:
	@mkdir -p $(dir $(BINARY))
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) ./cmd/he-ipv6-proxy

fmt:
	gofmt -s -w ./cmd ./internal

fmt-check:
	@unformatted="$$(gofmt -s -l ./cmd ./internal)"; \
	if [ -n "$$unformatted" ]; then \
		printf 'gofmt -s required on:\n%s\n' "$$unformatted" >&2; \
		exit 1; \
	fi

vet:
	$(GO) vet ./...

lint: fmt-check vet
	sh -n scripts/*.sh
	@if command -v shellcheck >/dev/null 2>&1; then \
		shellcheck scripts/*.sh; \
	fi

test:
	@if [ "$(HAS_CC)" = "1" ]; then \
		CGO_ENABLED=1 $(GO) test -race ./...; \
	else \
		$(GO) test ./...; \
	fi

check: lint test

package:
	@set -eu; \
	rm -rf dist; \
	mkdir -p dist; \
	ver="$(VERSION)"; \
	for arch in amd64 arm64; do \
		stage_name="he-ipv6-proxy_$${ver}_linux_$${arch}"; \
		stage_dir="dist/$${stage_name}"; \
		mkdir -p "$${stage_dir}/bin" "$${stage_dir}/deploy/systemd" "$${stage_dir}/scripts"; \
		GOOS=linux GOARCH="$$arch" CGO_ENABLED=0 \
			$(GO) build -trimpath -ldflags="$(LDFLAGS)" -o "$${stage_dir}/bin/he-ipv6-proxy" ./cmd/he-ipv6-proxy; \
		cp README.md LICENSE VERSION config.example.toml "$${stage_dir}/"; \
		cp deploy/systemd/* "$${stage_dir}/deploy/systemd/"; \
		cp scripts/*.sh "$${stage_dir}/scripts/"; \
		chmod 0755 "$${stage_dir}/scripts/"*.sh "$${stage_dir}/bin/he-ipv6-proxy"; \
		tar -C dist -czf "dist/$${stage_name}.tar.gz" "$${stage_name}"; \
		rm -rf "$${stage_dir}"; \
	done; \
	(cd dist && sha256sum he-ipv6-proxy_*.tar.gz > checksums.txt)

clean:
	rm -rf bin dist coverage.out
