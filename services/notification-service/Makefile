SERVICE := notification-service
ROOT    := ../..
COMPOSE := docker compose --env-file $(ROOT)/.env -f $(ROOT)/infrastructure/docker/docker-compose.yml

.PHONY: build test test-int lint run image migrate-up migrate-down migrate-version
build:
	GOWORK=off go build -o bin/server ./cmd/server
test:
	GOWORK=off go test -race ./...
test-int:
	GOWORK=off go test -race -tags integration -count=1 ./...
lint:
	GOWORK=off golangci-lint run ./...
image:
	docker build -f Dockerfile -t platform/$(SERVICE):dev $(ROOT)
# Migrations run with the service's own DB user, through its own binary.
migrate-up:
	$(COMPOSE) run --rm --no-deps $(SERVICE) migrate up
migrate-down:
	$(COMPOSE) run --rm --no-deps $(SERVICE) migrate down 1
migrate-version:
	$(COMPOSE) run --rm --no-deps $(SERVICE) migrate version
