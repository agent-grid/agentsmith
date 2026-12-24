# AgentSmith build targets. See SPEC.md §9.
#
#   make build   bin/agentsmith for this machine
#   make test    go test -race ./...
#   make lint    gofmt check + go vet
#   make dist    six standalone binaries (no cgo), checksums.txt and installers in dist/;
#                fails, and leaves no dist/, when Go is older than go.mod's toolchain
#
# VERSION defaults to `git describe`; override with `make dist VERSION=v1.2.3`.

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
PKG     := github.com/agent-grid/agentsmith
LDFLAGS := -s -w -X $(PKG)/internal/api.Version=$(VERSION)
TARGETS := darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64
GO      ?= go

# sha256sum on Linux, shasum -a 256 on macOS; both print "<hex>  <file>".
SHA256 := $(shell command -v sha256sum >/dev/null 2>&1 && echo sha256sum || echo 'shasum -a 256')

.PHONY: all build test lint dist notices clean install-test install-test-windows test-windows render-diagrams-test

all: lint test build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/agentsmith ./cmd/agentsmith

test:
	$(GO) test -race ./...

lint:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	$(GO) vet ./...

# Regenerates THIRD_PARTY_NOTICES.md after a dependency change.
notices:
	sh scripts/gen-third-party-notices.sh > THIRD_PARTY_NOTICES.md

# umask 022: install.sh --server --from-dist refuses group-writable files
# (Ubuntu's default umask is 002).
# Every binary is checked against go.mod's toolchain as soon as it is built
# (with GOTOOLCHAIN=local an older Go builds without a warning). A build or a
# check that fails removes dist/, so that no half-built directory is installed
# from.
# tests: sh scripts/make-dist-go_test.sh
dist:
	rm -rf dist
	umask 022 && mkdir -p dist
	@set -e; umask 022; for t in $(TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; \
		name=agentsmith-$$os-$$arch; if [ "$$os" = windows ]; then name=$$name.exe; fi; \
		echo "build dist/$$name"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath \
			-ldflags "$(LDFLAGS)" -o dist/$$name ./cmd/agentsmith || { rm -rf dist; exit 1; }; \
		GO="$(GO)" sh scripts/check-go-toolchain.sh dist/$$name || { rm -rf dist; exit 1; }; \
	done
	umask 022 && cp scripts/install.sh scripts/install.ps1 dist/
	chmod 0755 dist/install.sh
	umask 022 && cd dist && $(SHA256) agentsmith-* install.sh install.ps1 > checksums.txt
	@echo "dist/ ready ($(VERSION)):"; ls -l dist

# Runs scripts/install_test.sh (needs python3; builds dist first).
install-test: dist
	sh scripts/install_test.sh

# Runs scripts/install_test.ps1 on a Windows machine, in Windows PowerShell 5.1
# and, when it is installed, PowerShell 7. It installs nothing and needs no
# elevation. No CI lane runs it (our runners are POSIX): run it before changing
# scripts/install.ps1 or the pasted PowerShell line.
install-test-windows:
	powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/install_test.ps1
	@if command -v pwsh >/dev/null 2>&1; then \
		pwsh -NoProfile -ExecutionPolicy Bypass -File scripts/install_test.ps1; \
	else echo "pwsh is not installed: the PowerShell 7 run was skipped"; fi

# Prebuilt native Go test binaries; no compiler or privileged setup on the host.
# See scripts/test_windows.md for WINDOWS_TEST_ARGS and the caller-held lock.
test-windows:
	@powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File scripts/test_windows.ps1 $(WINDOWS_TEST_ARGS)

# Runs scripts/render-diagrams_test.sh (fake mermaid-cli; needs rsync, perl).
render-diagrams-test:
	sh scripts/render-diagrams_test.sh

clean:
	rm -rf bin dist
