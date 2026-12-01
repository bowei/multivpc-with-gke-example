GOOS ?= linux
GOARCH ?= amd64
IMAGE_PREFIX ?= gcr.io/PROJECT_ID
TAG ?= latest

.PHONY: all build build-linux test vet fmt clean

all: vet test build-linux

build:
	go build -o bin/controller ./cmd/controller
	go build -o bin/node-agent ./cmd/node-agent

build-linux:
	GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o bin/controller-$(GOOS)-$(GOARCH) ./cmd/controller
	GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o bin/node-agent-$(GOOS)-$(GOARCH) ./cmd/node-agent

test:
	go test -v -race ./...

vet:
	go vet ./...
	GOOS=$(GOOS) GOARCH=$(GOARCH) go vet ./...

fmt:
	gofmt -w .

docker-build:
	docker build --target controller -t $(IMAGE_PREFIX)/vpc-span-controller:$(TAG) .
	docker build --target node-agent -t $(IMAGE_PREFIX)/vpc-span-node-agent:$(TAG) .

clean:
	rm -rf bin/
