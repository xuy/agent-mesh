BIN ?= $(HOME)/.local/bin/mesh
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build:
	go build -ldflags "-X main.Version=$(VERSION)" -o bin/mesh ./cmd/mesh

# Two machines push this repo. The hook refuses a push that would discard the
# other one's commits, and refuses to ship main red. Run once per clone.
hooks:
	@git config core.hooksPath .githooks
	@chmod +x .githooks/* 2>/dev/null || true
	@echo "hooks on: $$(git config core.hooksPath)"
	@git config core.hooksPath >/dev/null && [ -x .githooks/pre-push ] \
		|| { echo "pre-push is not executable -- it would be silently ignored"; exit 1; }

# Replace atomically rather than writing into the existing file: macOS
# invalidates the code signature of a binary modified in place and kills it on
# exec, silently, which looks exactly like a program that produces no output.
install: build
	@mkdir -p $(dir $(BIN))
	@cp bin/mesh $(BIN).new && mv -f $(BIN).new $(BIN)
	@echo "installed $(BIN)"

test:
	go test ./...

race:
	go test -race ./...

# Cross-compile the binaries a mesh actually spans. A single static binary per
# platform is the point: nothing to install on the far machine but this file.
PLATFORMS = darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64
release:
	@rm -rf dist && mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		echo "  $$os/$$arch ($(VERSION))"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath \
			-ldflags "-s -w -X main.Version=$(VERSION)" \
			-o dist/mesh-$$os-$$arch$$ext ./cmd/mesh || exit 1; \
	done
	@(cd dist && (sha256sum mesh-* 2>/dev/null || shasum -a 256 mesh-*) > SHA256SUMS)
	@ls -lh dist | tail -n +2 | awk '{print "  " $$9 "  " $$5}'

crosscheck:
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -o /dev/null ./... || exit 1; \
		echo "  ok $$os/$$arch"; \
	done

vet:
	go vet ./...

clean:
	rm -rf bin dist

.PHONY: build install test race vet clean release crosscheck hooks
