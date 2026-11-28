VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test e2e clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o mango ./cmd/mango

test:
	go vet ./...
	go test -exec sudo ./...

# 진짜 docker CLI 를 mango 데몬에 붙여서 돌려 본다. root 필요.
e2e: build
	sudo scripts/e2e.sh ./mango

clean:
	rm -rf mango dist
