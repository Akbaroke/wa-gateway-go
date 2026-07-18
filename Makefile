APP=wa-gateway

.PHONY: run build test fmt tidy

run:
	go run ./cmd/server

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/$(APP) ./cmd/server

fmt:
	gofmt -w ./cmd ./internal

test:
	go test ./...

tidy:
	go mod tidy
