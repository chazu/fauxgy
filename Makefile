.PHONY: build install test fmt

build:
	go build -o bin/fauxgy .

install:
	go install .

test:
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed:"; gofmt -l .; exit 1; }
	go vet ./...
	go test -race ./...

fmt:
	gofmt -w .
