BINARY := spidex
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "1.0.0")
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
BUILD_DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.Version=$(VERSION) -X main.Commit=$(COMMIT) -X main.BuildDate=$(BUILD_DATE)

.PHONY: all build test race vet fmt tui tui-test diagrams screenshots release clean

all: vet race build tui-test tui

build:
	go build -ldflags "$(LDFLAGS)" -o $(BINARY) .

tui:
	cd tui && cargo build --release
	cp tui/target/release/spidex-tui ./spidex-tui

tui-test:
	cd tui && cargo test

test:
	go test -v ./...

race:
	go test -race -v ./...

vet:
	go vet ./...

fmt:
	gofmt -w .
	cd tui && cargo fmt

diagrams:
	for f in docs/diagrams/*.dot; do \
		dot -Tsvg "$$f" -o "$${f%.dot}.svg"; \
		dot -Tpng -Gdpi=180 "$$f" -o "$${f%.dot}.png"; \
	done

screenshots:
	cd tui && cargo run --example capture_frames -- /tmp/spidex_frames
	python3 scripts/render_tui_media.py /tmp/spidex_frames/frames.json docs/screenshots
	rm -rf /tmp/spidex_frames

release:
	mkdir -p dist
	GOOS=linux   GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-amd64 .
	GOOS=linux   GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-arm64 .
	GOOS=darwin  GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-darwin-amd64 .
	GOOS=darwin  GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-darwin-arm64 .
	GOOS=windows GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-windows-amd64.exe .
	cd tui && cargo build --release
	cp tui/target/release/spidex-tui dist/spidex-tui-linux-amd64
	cd dist && sha256sum spidex-* > checksums.txt

clean:
	rm -rf $(BINARY) spidex-tui dist downloads logs tui/target
