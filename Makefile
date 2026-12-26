BINARY  := datadict
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.Version=$(VERSION) -X main.BuildTime=$(shell date "+%Y-%m-%d %H:%M:%S")

build:
	go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/datadict

# 交叉编译（CGO_ENABLED=0 纯静态）
release:
	for os_arch in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do \
	  OS=$${os_arch%/*}; ARCH=$${os_arch#*/}; \
	  CGO_ENABLED=0 GOOS=$$OS GOARCH=$$ARCH \
	  go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY)-$$OS-$$ARCH ./cmd/datadict; \
	done

test:
	go test ./... -race

vet:
	go vet ./...

up-test:
	docker compose -f test/docker-compose.test.yml up -d --wait

down-test:
	docker compose -f test/docker-compose.test.yml down -v

test-integration:
	$(MAKE) up-test
	go test -tags integration ./test/integration/... -v
	$(MAKE) down-test

lint:
	golangci-lint run

clean:
	rm -rf bin out

.PHONY: build release test vet up-test down-test test-integration lint clean
