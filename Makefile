.PHONY: all web mcp build build-coreonly build-linux build-release macos-app macos-dmg macos-notarize install-macos test clean dev-mock

BIN_DIR := bin
COREONLY_BIN_DIR := bin/coreonly
LINUX_DIST := dist/linux-amd64
RELEASE_DIST := dist/release
MACOS_DIST := dist/macos
WEBUI_EMBED := internal/hub/webui/dist

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

VERSION_PKG := github.com/prometeucorp/open-litchi/internal/version
LDFLAGS = -s -w \
	-X $(VERSION_PKG).Version=$(VERSION) \
	-X $(VERSION_PKG).Commit=$(COMMIT) \
	-X $(VERSION_PKG).BuildDate=$(BUILD_DATE)

all: web mcp build

$(WEBUI_EMBED)/.gitkeep:
	mkdir -p $(WEBUI_EMBED)
	touch $(WEBUI_EMBED)/.gitkeep

web: $(WEBUI_EMBED)/.gitkeep
	cd packages/web && npx tsc -p tsconfig.hub.json --noEmit && npm run build && npm run check:boundaries -- --check-dist
	rm -rf $(WEBUI_EMBED)/*
	cp -R packages/web/dist/* $(WEBUI_EMBED)/
	touch $(WEBUI_EMBED)/.gitkeep

mcp:
	cd packages/litchi-mcp && npm run build

build: $(WEBUI_EMBED)/.gitkeep
	mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/litchi-server ./cmd/litchi-server
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/litchi-node ./cmd/litchi-node
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/litchi-vm-agent ./cmd/litchi-vm-agent
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/litchi ./cmd/litchi

build-coreonly: $(WEBUI_EMBED)/.gitkeep
	mkdir -p $(COREONLY_BIN_DIR)
	go build -tags coreonly -trimpath -ldflags="$(LDFLAGS)" -o $(COREONLY_BIN_DIR)/litchi-server ./cmd/litchi-server
	go build -tags coreonly -trimpath -ldflags="$(LDFLAGS)" -o $(COREONLY_BIN_DIR)/litchi-node ./cmd/litchi-node
	go build -tags coreonly -trimpath -ldflags="$(LDFLAGS)" -o $(COREONLY_BIN_DIR)/litchi-vm-agent ./cmd/litchi-vm-agent
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(COREONLY_BIN_DIR)/litchi ./cmd/litchi

build-linux: web mcp
	mkdir -p $(LINUX_DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(LINUX_DIST)/litchi-server ./cmd/litchi-server
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(LINUX_DIST)/litchi-node ./cmd/litchi-node
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(LINUX_DIST)/litchi-vm-agent ./cmd/litchi-vm-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(LINUX_DIST)/litchi ./cmd/litchi

build-release:
	VERSION="$(VERSION)" COMMIT="$(COMMIT)" BUILD_DATE="$(BUILD_DATE)" OUT_DIR="$(RELEASE_DIST)" ./scripts/package-release.sh

macos-app:
	VERSION="$(VERSION)" COMMIT="$(COMMIT)" BUILD_DATE="$(BUILD_DATE)" OUT_DIR="$(MACOS_DIST)" ./packaging/macos/build-app.sh

macos-dmg:
	VERSION="$(VERSION)" COMMIT="$(COMMIT)" BUILD_DATE="$(BUILD_DATE)" OUT_DIR="$(MACOS_DIST)" ./packaging/macos/build-app.sh --dmg

macos-notarize:
	VERSION="$(VERSION)" COMMIT="$(COMMIT)" BUILD_DATE="$(BUILD_DATE)" OUT_DIR="$(MACOS_DIST)" ./packaging/macos/build-app.sh --dmg --notarize

install-macos:
	VERSION="$(VERSION)" COMMIT="$(COMMIT)" BUILD_DATE="$(BUILD_DATE)" OUT_DIR="$(MACOS_DIST)" ./packaging/macos/build-app.sh --dmg --install

test: $(WEBUI_EMBED)/.gitkeep
	go test -race -count=1 ./...
	go build -tags coreonly -o /dev/null ./cmd/litchi-server
	go build -tags coreonly -o /dev/null ./cmd/litchi-node
	go build -tags coreonly -o /dev/null ./cmd/litchi-vm-agent
	go build -o /dev/null ./cmd/litchi
	cd packages/litchi-mcp && npm test && npm run build
	cd packages/web && npm run typecheck && npx tsc -p tsconfig.hub.json --noEmit && npm run check:boundaries && npm run build && npm run check:boundaries -- --check-dist

dev-mock: web build
	@echo "Starting Open Litchi v2 (mock driver) on http://127.0.0.1:8090 ..."
	@echo "Tip: ./$(BIN_DIR)/litchi login --server http://127.0.0.1:8090"
	@LITCHI_NODE_TOKEN=dev-token ./$(BIN_DIR)/litchi-server --listen 127.0.0.1:8090 --data-dir ./data --node-token dev-token & \
	SRV_PID=$$!; \
	trap "kill $$SRV_PID 2>/dev/null || true" EXIT INT TERM; \
	sleep 1; \
	./$(BIN_DIR)/litchi-node --server-url ws://127.0.0.1:8090/ws/node --node-name mac-local --node-token dev-token --driver mock --vm-agent-bin ./$(BIN_DIR)/litchi-vm-agent

clean:
	rm -rf $(BIN_DIR) $(LINUX_DIST) $(RELEASE_DIST) $(MACOS_DIST)
