GOOS   ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)
BIN    := $(CURDIR)/bin

.PHONY: all build examples test run clean

all: build examples

# The agent and its terminal clients, from src/.
build:
	cd src && go build -o $(BIN)/agent ./cmd/agent
	cd src && go build -o $(BIN)/agentctl ./cmd/agentctl
	cd src && go build -o $(BIN)/agenttui ./cmd/agenttui

# Example tool packages are built to examples/tools/<name>/bin/<os>-<arch>/<name>.
examples:
	cd examples/tools/hostinfo && GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o bin/$(GOOS)-$(GOARCH)/hostinfo .

test:
	cd src && go test -race ./...

run: all
	mkdir -p data/shared
	$(BIN)/agent -config agent.yaml

clean:
	rm -rf bin examples/tools/*/bin
