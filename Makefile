.PHONY: all test lint build clean

all: lint test build

test:
	CGO_ENABLED=0 go test -count=1 -v ./...

lint:
	CGO_ENABLED=0 go vet ./...
	gofmt -l . | grep -q . && exit 1 || exit 0

build:
	CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/mona-mcp ./cmd/mona-mcp

clean:
	rm -rf bin/