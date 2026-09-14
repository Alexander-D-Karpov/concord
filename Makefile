.PHONY: proto build voicetest run-voicetest clean clean-proto-deps test test-unit test-integration test-coverage test-cleanup \
        run-api run-voice lint deps install-tools all \
        up down restart rebuild ps logs logs-api logs-voice logs-db logs-redis \
        update pull images

ifneq (,$(wildcard ./.env))
    include .env
    export
endif

COMPOSE_FILE := deploy/docker-compose.yml
ENV_FILE     := .env
PROJECT := concord
DC := docker compose -p $(PROJECT) --env-file $(ENV_FILE) -f $(COMPOSE_FILE)

proto:
	@sh scripts/gen_proto.sh

build: voicetest
	@echo "Building concord-api..."
	@go build -o bin/concord-api ./cmd/concord-api
	@echo "Building concord-voice..."
	@go build -o bin/concord-voice ./cmd/concord-voice
	@echo "Building concord-cli..."
	@go build -o bin/concord-cli ./cmd/concord-cli

# tools/voicetest is a SEPARATE module (its own go.mod, joined through go.work),
# so `go build ./...` from the repo root does not cover it. It kept importing
# deleted packages through an entire API refactor for exactly that reason, and
# only failed at runtime. Building it here turns a wire change that breaks the
# harness into a build failure instead.
voicetest:
	@echo "Building voicetest (separate module)..."
	@cd tools/voicetest && go build -o voicetest .

# Run the harness against a local API. Override flags with ARGS, e.g.
#   make run-voicetest ARGS="-clients=10 -duration=60s -video"
# Defaults to the real membership path; add -fast-join=true only against an API
# started with -debug=true.
run-voicetest:
	@go run ./tools/voicetest -fast-join=false $(ARGS)

clean:
	@rm -rf bin/ api/gen/

clean-proto-deps:
	@rm -rf api/proto-deps/

test-cleanup:
	@echo "Resetting test database..."
	@PGPASSWORD=postgres psql -h localhost -U postgres -d postgres -c "DROP DATABASE IF EXISTS concord_test;" 2>/dev/null || true
	@PGPASSWORD=postgres psql -h localhost -U postgres -d postgres -c "CREATE DATABASE concord_test;" 2>/dev/null || true
	@echo "Dropping per-process isolated test databases..."
	@PGPASSWORD=postgres psql -h localhost -U postgres -d postgres -tc "SELECT 'DROP DATABASE IF EXISTS \"' || datname || '\";' FROM pg_database WHERE datname LIKE 'concord\_test\_%'" 2>/dev/null | PGPASSWORD=postgres psql -h localhost -U postgres -d postgres 2>/dev/null || true

test: test-cleanup
	@go test -v -race ./...
	@echo "Testing voicetest (separate module)..."
	@cd tools/voicetest && go test -race ./...

test-unit: test-cleanup
	@go test -v -race ./tests/unit/...

test-integration: test-cleanup
	@go test -v -race ./tests/integration/...

test-coverage:
	@go test -coverprofile=coverage.out ./...
	@go tool cover -html=coverage.out -o coverage.html

run-api:
	@go run ./cmd/concord-api

run-voice:
	@go run ./cmd/concord-voice

lint:
	@golangci-lint run ./...

deps:
	@go mod download
	@go mod tidy

install-tools:
	@go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
	@go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest
	@go install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-grpc-gateway@latest
	@go install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-openapiv2@latest
	@go install github.com/bufbuild/buf/cmd/buf@v1.28.1

all: deps proto build


up:
	@echo "Starting docker stack..."
	@$(DC) up -d
	@$(DC) ps

down:
	@echo "Stopping docker stack..."
	@$(DC) down

restart:
	@echo "Restarting docker stack..."
	@$(DC) restart
	@$(DC) ps

rebuild:
	@echo "Rebuilding and restarting docker stack..."
	@$(DC) up -d --build --force-recreate
	@$(DC) ps

ps:
	@$(DC) ps

logs:
	@$(DC) logs -f --tail=200

logs-api:
	@$(DC) logs -f --tail=200 api

logs-voice:
	@$(DC) logs -f --tail=200 voice

logs-db:
	@$(DC) logs -f --tail=200 postgres

logs-redis:
	@$(DC) logs -f --tail=200 redis

pull:
	@echo "Pulling images..."
	@$(DC) pull

images:
	@$(DC) build

update:
	@echo "Updating from git and redeploying..."
	@git pull
	@$(DC) up -d --build --force-recreate
	@$(DC) ps
