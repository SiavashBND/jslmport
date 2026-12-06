SERVICE := hello-service
ROOT    := ../..

.PHONY: build test test-int lint run image
build:
	GOWORK=off go build -o bin/server ./cmd/server
test:
	GOWORK=off go test -race -cover ./...
test-int:
	GOWORK=off go test -race -tags integration ./...
lint:
	GOWORK=off golangci-lint run ./...
run:
	GOWORK=off go run ./cmd/server
image:
	docker build -f Dockerfile -t platform/$(SERVICE):dev $(ROOT)
