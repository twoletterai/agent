GOOS   ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)

.PHONY: all build plugins test run clean

all: build plugins

build:
	go build -o bin/agent ./cmd/agent
	go build -o bin/agentctl ./cmd/agentctl

# Each Go plugin is built to plugins/<name>/bin/<os>-<arch>/<name>.
plugins:
	GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o plugins/hostinfo/bin/$(GOOS)-$(GOARCH)/hostinfo ./plugins/hostinfo

test:
	go test -race ./...

run: all
	mkdir -p data/shared
	./bin/agent -config agent.yaml

clean:
	rm -rf bin plugins/*/bin
