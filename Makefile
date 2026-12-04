.PHONY: all build test test-race bench clean docker-up docker-down fmt lint run-api run-worker run-webhooks env-check test-bruno

BIN_DIR := ./bin
APPS := api server webhooks worker cli mcp-manager ast-cli analytics-cli try migrate envcheck canary

env-check:
	@go run ./cmd/envcheck

all: build test

build:
	@mkdir -p $(BIN_DIR)
	@echo "Building all 12 ScanDrix binaries..."
	go build -o $(BIN_DIR)/scandrix-api ./cmd/api
	go build -o $(BIN_DIR)/scandrix-server ./cmd/server
	go build -o $(BIN_DIR)/scandrix-webhooks ./cmd/webhooks
	go build -o $(BIN_DIR)/scandrix-worker ./cmd/worker
	go build -o $(BIN_DIR)/scandrix-cli ./cmd/cli
	go build -o $(BIN_DIR)/scandrix-mcp-manager ./cmd/mcp-manager
	go build -o $(BIN_DIR)/scandrix-ast-cli ./cmd/ast-cli
	go build -o $(BIN_DIR)/scandrix-analytics-cli ./cmd/analytics-cli
	go build -o $(BIN_DIR)/scandrix-try ./cmd/try
	go build -o $(BIN_DIR)/scandrix-migrate ./cmd/migrate
	go build -o $(BIN_DIR)/scandrix-keygen ./cmd/scandrix-keygen
	go build -o $(BIN_DIR)/scandrix-canary ./cmd/canary
	@echo "All 12 binaries compiled successfully into $(BIN_DIR)/"

install: build
	@mkdir -p $(HOME)/.local/bin
	@install -m 755 $(BIN_DIR)/scandrix-cli $(HOME)/.local/bin/scandrix
	@echo "Installed scandrix binary to $(HOME)/.local/bin/scandrix"

test:
	@echo "Running unit and integration tests..."
	go test -v ./...

test-race:
	@echo "Running test suite with race detector (-race)..."
	go test -v -race ./...

bench:
	@echo "Running micro-benchmarks with memory profiling..."
	go test -bench=. -benchmem ./test/benchmark/...

docker-up:
	@echo "Starting full ScanDrix cluster..."
	docker compose up -d

docker-down:
	@echo "Stopping ScanDrix cluster..."
	docker compose down

fmt:
	@echo "Formatting Go source files..."
	go fmt ./...

lint:
	@echo "Checking Go code vet..."
	go vet ./...

clean:
	@echo "Cleaning binaries..."
	rm -rf $(BIN_DIR)

test-bruno:
	@echo "Running Bruno API automated contract tests..."
	cd bruno && npx --yes @usebruno/cli run --env local

# Staged k6 load test (1k -> 5k -> 10k -> 20k -> 50k req/s per service) against the
# LOCAL stack. Start it first with:
#   docker compose -f docker-compose.yml -f docker-compose.loadtest.yml up -d --build
# Requires GITHUB_WEBHOOK_SECRET and RAZORPAY_WEBHOOK_SECRET in the environment.
load-test:
	@echo "Running staged load test (see tests/load/README.md)..."
	bash tests/load/run_stages.sh

loadtest-smoke:
	@echo "Running full-cluster smoke check (10s @ 50 req/s across all 7 services)..."
	./loadtest -dry-run

loadtest-cluster:
	@echo "Running sustained cluster load test (100 req/s for 1 min across all 7 services)..."
	./loadtest -rate=100 -duration=1m -workers=30

load-test-up:
	docker compose -f docker-compose.yml -f docker-compose.loadtest.yml up -d --build

load-test-down:
	docker compose -f docker-compose.yml -f docker-compose.loadtest.yml down
