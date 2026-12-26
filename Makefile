# Platform monorepo — root Makefile. Every target delegates to per-service
# tooling so each service still builds/tests/migrates independently.

SHELL        := /bin/bash
# Deployment profile: iran (default) or arika. Its settings file is read after .env.
DEPLOYMENT   ?= iran
COMPOSE      := docker compose --env-file .env --env-file infrastructure/deploy/$(DEPLOYMENT).env -f infrastructure/docker/docker-compose.yml
GO_MODULES   := shared/go $(wildcard services/*-service) $(wildcard services/provider-engine)
GO_SERVICES  := $(filter services/%,$(GO_MODULES))
# Services with migrations (directory contains at least one *.up.sql).
MIGRATABLE   := $(patsubst %/migrations/,%,$(sort $(dir $(wildcard services/*/migrations/*.up.sql))))
SPECTRAL     := npx -y @stoplight/spectral-cli@6

.DEFAULT_GOAL := help

.PHONY: help env certs up down restart ps logs migrate seed test cover test-int e2e smoke db-isolation lint lint-admin test-admin lint-go lint-contracts gen build images demo clean

help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-14s\033[0m %s\n",$$1,$$2}'

env: ## Create .env from .env.example, or append keys added to .env.example since (dev only)
	@test -f .env || { cp .env.example .env; echo "created .env from .env.example"; }
	@grep -E '^[A-Z_]+=' .env.example | while IFS='=' read -r k v; do \
		grep -qE "^$$k=" .env || { echo "$$k=$$v" >> .env; echo "added $$k to .env"; }; \
	done

certs: ## Generate the self-signed dev TLS certificate for the gateway
	@scripts/gen-dev-certs.sh

up: env certs ## Start the whole stack (docker compose up -d)
	$(COMPOSE) up -d --build --wait

down: ## Stop the stack (keeps volumes)
	$(COMPOSE) down

clean: ## Stop the stack and DELETE all local data volumes
	$(COMPOSE) down -v

restart: down up ## Restart the stack

ps: ## Show stack status
	$(COMPOSE) ps

logs: ## Follow logs (S=<service> to filter)
	$(COMPOSE) logs -f $(S)

migrate: ## Run migrations of every service against its own database
	@if [ -z "$(MIGRATABLE)" ]; then echo "no service migrations yet"; fi
	@for svc in $(MIGRATABLE); do $(MAKE) -C $$svc migrate-up || exit 1; done

seed: ## Load seed data (operators, sample bundles, FX rates, default admin)
	@scripts/seed.sh

test: ## Unit tests for all Go modules
	@for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && GOWORK=off go test -race ./...) || exit 1; done
	@$(MAKE) --no-print-directory test-admin

cover: ## Unit tests with coverage report per module
	@for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && GOWORK=off go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out | tail -1) || exit 1; done

test-int: ## Integration tests (testcontainers: real Postgres/Redis/RabbitMQ; needs Docker)
	@for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && GOWORK=off go test -race -tags integration -count=1 ./...) || exit 1; done

e2e: ## End-to-end top-up flow (Phase 1, M1.10)
	@if [ -x scripts/e2e_topup.sh ]; then scripts/e2e_topup.sh; else echo "e2e_topup.sh arrives in M1.10"; fi

smoke: ## Smoke tests against the running stack (Phase 0 acceptance + identity)
	@scripts/smoke_phase0.sh
	@scripts/smoke_identity.sh
	@scripts/smoke_catalog.sh
	@scripts/smoke_pricing.sh
	@scripts/smoke_orders.sh
	@scripts/smoke_payments.sh
	@scripts/smoke_providers.sh
	@scripts/smoke_saga.sh
	@scripts/smoke_notifications.sh
	@scripts/smoke_admin.sh

db-isolation: ## Verify no service user can connect to another service's database
	@scripts/check_db_isolation.sh

lint: lint-go lint-contracts lint-admin ## golangci-lint + spectral + ruff

lint-admin: ## ruff for the Django admin panel
	@cd services/admin-service && ruff check . && ruff format --check .

test-admin: ## Admin panel tests (pytest-django; Postgres when TEST_DATABASE_URL is set)
	@cd services/admin-service && pytest

lint-go:
	@for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && GOWORK=off golangci-lint run ./...) || exit 1; done

lint-contracts: ## Lint OpenAPI with spectral, validate event JSON Schemas and i18n texts
	$(SPECTRAL) lint --fail-severity=warn contracts/openapi/*.yaml
	@python3 scripts/validate_event_schemas.py
	@python3 scripts/check_i18n.py

gen: ## Generate code from OpenAPI (oapi-codegen) and SQL (sqlc) where configured
	@for svc in $(GO_SERVICES); do \
		if [ -f $$svc/oapi-codegen.yaml ] || [ -f $$svc/sqlc.yaml ]; then $(MAKE) -C $$svc gen || exit 1; fi; \
	done; echo "gen done"

build: ## Build all Go services
	@for svc in $(GO_SERVICES); do (cd $$svc && GOWORK=off go build ./...) || exit 1; done

images: ## Build all service images
	$(COMPOSE) build

demo: up migrate seed ## Everything up with seed data, wait until ready, print where to click
	@printf "waiting for the services"; for p in 8101 8102 8103 8104 8105 8106 8107; do \
	  for i in $$(seq 1 60); do curl -fsS -o /dev/null http://localhost:$$p/readyz && break; printf "."; sleep 2; done; done; echo " ready"
	@echo ""
	@echo "  Buyer app (demo)  http://localhost:8080/demo/   Iranian number → Afghan number → pay on the simulated bank page"
	@echo "                    OTP code (dev):  curl -s 'http://localhost:8101/internal/v1/dev/sms/last?phone=%2B98912...'"
	@echo "                    last 4 digits of the Afghan number pick the simulated supplier: 0004 slow, 0002 answer lost, 0008 all refuse"
	@echo "  Admin panel       http://localhost:8000   superadmin / password in infrastructure/secrets/admin-bootstrap-password (2FA on first sign-in)"
	@echo "  Grafana           http://localhost:3000   dashboards Platform → Order Funnel, Payments, Providers, Infra"
	@echo "  Prometheus        http://localhost:9090/alerts"
	@echo "  RabbitMQ          http://localhost:15672"
	@echo "  Gateway           http://localhost:8080   (TLS: https://localhost:8443)"
	@echo ""
	@echo "  make e2e          the whole flow + the failure scenarios (about 2 minutes)"