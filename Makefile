PLATFORMS := darwin/arm64 linux/amd64 linux/arm64

.PHONY: build test release

build:
	@mkdir -p bin
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		echo "bin/kanvas-agent-$$os-$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "-s -w" -o bin/kanvas-agent-$$os-$$arch ./cmd/kanvas-agent || exit 1; \
	done
	@echo "bin/kanvas-agent (this machine)"
	@go build -o bin/.kanvas-agent.new ./cmd/kanvas-agent && mv bin/.kanvas-agent.new bin/kanvas-agent

test:
	go vet ./...
	go test ./...

# Signed and notarized macOS binaries, Linux binaries and SHA256SUMS in dist/ (scripts/release.sh).
release:
	@scripts/release.sh
