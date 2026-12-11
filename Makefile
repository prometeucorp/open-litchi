.PHONY: all web mcp build build-linux test clean dev-mock

BIN_DIR := bin
LINUX_DIST := dist/linux-amd64
WEBUI_EMBED := internal/controlplane/webui/dist

all: web mcp build

$(WEBUI_EMBED)/.gitkeep:
	mkdir -p $(WEBUI_EMBED)
	touch $(WEBUI_EMBED)/.gitkeep

web: $(WEBUI_EMBED)/.gitkeep
	cd packages/web && npm run build
	rm -rf $(WEBUI_EMBED)/*
	cp -R packages/web/dist/* $(WEBUI_EMBED)/
	touch $(WEBUI_EMBED)/.gitkeep

mcp:
	cd packages/litchi-mcp && npm run build

build: $(WEBUI_EMBED)/.gitkeep
	mkdir -p $(BIN_DIR)
	go build -o $(BIN_DIR)/litchi-server ./cmd/litchi-server
	go build -o $(BIN_DIR)/litchi-node ./cmd/litchi-node
	go build -o $(BIN_DIR)/litchi-vm-agent ./cmd/litchi-vm-agent

build-linux: web mcp
	mkdir -p $(LINUX_DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o $(LINUX_DIST)/litchi-server ./cmd/litchi-server
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o $(LINUX_DIST)/litchi-node ./cmd/litchi-node
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o $(LINUX_DIST)/litchi-vm-agent ./cmd/litchi-vm-agent

test: $(WEBUI_EMBED)/.gitkeep
	go test -race -count=1 ./...
	cd packages/litchi-mcp && npm test && npm run build
	cd packages/web && npm run typecheck && npm run build

dev-mock: web build
	@echo "Starting Open Litchi (mock driver) on http://127.0.0.1:8090 ..."
	@LITCHI_NODE_TOKEN=dev-token ./$(BIN_DIR)/litchi-server --listen 127.0.0.1:8090 --data-dir ./data --node-token dev-token & \
	SRV_PID=$$!; \
	trap "kill $$SRV_PID 2>/dev/null || true" EXIT INT TERM; \
	sleep 1; \
	./$(BIN_DIR)/litchi-node --server-url ws://127.0.0.1:8090/ws/node --node-name mac-local --node-token dev-token --driver mock --vm-agent-bin ./$(BIN_DIR)/litchi-vm-agent

clean:
	rm -rf $(BIN_DIR) $(LINUX_DIST)
