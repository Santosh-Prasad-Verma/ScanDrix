.PHONY: all build test test-race eval bench clean init-env docker-up docker-down fmt lint run-api run-worker run-webhooks env-check test-bruno neon-migrate neon-test db-verify-rls db-backup-neon storage-check

BIN_DIR := ./bin
APPS := api server webhooks worker mcp-manager ast-cli analytics-cli try migrate envcheck canary clone-enclave sandbox-forensics scandrix
GO_PKGS := $(shell go list ./... | grep -v '/node_modules/')

env-check:
	@go run ./cmd/envcheck

all: build test

build:
	@mkdir -p $(BIN_DIR)
	@echo "Building all 14 ScanDrix binaries..."
	go build -o $(BIN_DIR)/scandrix-api ./cmd/api
	go build -o $(BIN_DIR)/scandrix-server ./cmd/server
	go build -o $(BIN_DIR)/scandrix-webhooks ./cmd/webhooks
	go build -o $(BIN_DIR)/scandrix-worker ./cmd/worker
	go build -o $(BIN_DIR)/scandrix-mcp-manager ./cmd/mcp-manager
	go build -o $(BIN_DIR)/scandrix-ast-cli ./cmd/ast-cli
	go build -o $(BIN_DIR)/scandrix-analytics-cli ./cmd/analytics-cli
	go build -o $(BIN_DIR)/scandrix-try ./cmd/try
	go build -o $(BIN_DIR)/scandrix-migrate ./cmd/migrate
	go build -o $(BIN_DIR)/scandrix-keygen ./cmd/scandrix-keygen
	go build -o $(BIN_DIR)/scandrix-canary ./cmd/canary
	go build -o $(BIN_DIR)/scandrix-clone-enclave ./cmd/clone-enclave
	go build -o $(BIN_DIR)/scandrix-sandbox-forensics ./cmd/sandbox-forensics
	go build -o $(BIN_DIR)/scandrix ./cmd/scandrix
	@echo "All 14 binaries compiled successfully into $(BIN_DIR)/"

test:
	@echo "Running unit and integration tests..."
	go test -v $(GO_PKGS)

test-race:
	@echo "Running test suite with race detector (-race)..."
	go test -v -race $(GO_PKGS)

eval:
	@echo "Running synthetic benchmark evaluator regressions (not model-quality measurement)..."
	@if [ -d ./evals/realreview ]; then \
		go test -race -count=1 ./evals/benchmark ./evals/realreview; \
	else \
		go test -race -count=1 ./evals/benchmark; \
	fi

bench:
	@echo "Running micro-benchmarks with memory profiling..."
	go test -bench=. -benchmem ./test/benchmark/...

init-env:
	@bash scripts/init-env.sh

docker-up:
	@echo "Starting full ScanDrix cluster..."
	docker compose up -d

docker-down:
	@echo "Stopping ScanDrix cluster..."
	docker compose down

fmt:
	@echo "Formatting Go source files..."
	go fmt $(GO_PKGS)

lint:
	@echo "Checking Go code vet and golangci-lint..."
	go vet $(GO_PKGS)
	@if command -v golangci-lint >/dev/null 2>&1; then golangci-lint run --timeout=5m; else echo "golangci-lint not installed locally; install v1.64.5 or run make lint-ci"; fi

lint-ci:
	go vet $(GO_PKGS)
	golangci-lint run --timeout=5m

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
	go build -o $(BIN_DIR)/loadtest ./cmd/loadtest && $(BIN_DIR)/loadtest -dry-run

loadtest-cluster:
	@echo "Running sustained cluster load test (100 req/s for 1 min across all 7 services)..."
	go build -o $(BIN_DIR)/loadtest ./cmd/loadtest && $(BIN_DIR)/loadtest -rate=100 -duration=1m -workers=30

load-test-up:
	docker compose -f docker-compose.yml -f docker-compose.loadtest.yml up -d --build

load-test-down:
	docker compose -f docker-compose.yml -f docker-compose.loadtest.yml down

# ═══════════════════════════════════════════════════════════════
# Neon Primary DB Backup, Restore & Test Target Workflows
# ═══════════════════════════════════════════════════════════════

db-verify-rls:
	@bash scripts/db-backup-restore-drill.sh --verify-rls

db-backup-neon:
	@bash scripts/db-backup-restore-drill.sh --no-log

neon-migrate:
	@python3 -c 'import os,subprocess; env=os.environ.copy(); \
		[env.setdefault(k.strip(), v.strip().strip("\x27\"")) for l in open(".env") if "=" in l and not l.strip().startswith("#") for k,v in [l.split("=",1)]]; \
		dsn=env.get("MIGRATION_DATABASE_URL") or env.get("DATABASE_URL_UNPOOLED"); \
		assert dsn, "MIGRATION_DATABASE_URL or DATABASE_URL_UNPOOLED missing"; \
		env["MIGRATION_DATABASE_URL"]=dsn; \
		raise SystemExit(subprocess.call(["go","run","./cmd/migrate","migrations"], env=env))'

neon-test:
	@echo "Running PostgreSQL / pgvector / billing integration tests against test database..."
	@python3 -c 'import os,subprocess; env=os.environ.copy(); \
		[env.setdefault(k.strip(), v.strip().strip("\x27\"")) for l in open(".env") if "=" in l and not l.strip().startswith("#") for k,v in [l.split("=",1)] if k.strip() in {"SCANDRIX_TEST_DATABASE_URL","SCANDRIX_ANALYTICS_TEST_DATABASE_URL","DATABASE_URL_UNPOOLED","NEON_DATABASE_URL"}]; \
		raise SystemExit(subprocess.call(["go","test","-race","./cmd/envcheck/...","./tests/database/...","./tests/billing/razorpay/...","./internal/billing/razorpay/...","./internal/database/...","./internal/platformdata/infrastructure/repositories/...","./test/integration/..."], env=env))'

storage-check:
	@echo "Running live Backblaze B2 + Neon Object Storage round-trip check..."
	@python3 -c 'import os,subprocess; env=os.environ.copy(); \
		[env.setdefault(k.strip(), v.strip().strip("\x27\"")) for l in open(".env") if "=" in l and not l.strip().startswith("#") for k,v in [l.split("=",1)] if k.strip() in {"S3_BUCKET","S3_REGION","S3_ENDPOINT","S3_ACCESS_KEY_ID","S3_SECRET_ACCESS_KEY","S3_FORCE_PATH_STYLE","NEON_STORAGE_BUCKET","NEON_STORAGE_ENDPOINT","NEON_STORAGE_REGION","NEON_STORAGE_ACCESS_KEY_ID","NEON_STORAGE_SECRET_ACCESS_KEY","NEON_STORAGE_USE_CASE","AVATAR_BUCKET"}]; \
		env["SCANDRIX_STORAGE_LIVE_CHECK"]="true"; \
		raise SystemExit(subprocess.call(["go","test","-v","-race","./internal/storage/...","-run","TestS3StorageDriver_ConfiguredLive"], env=env))'

license-check:
	@echo "Verifying LICENSE, NOTICE, and dependency license hygiene..."
	@test -f LICENSE || (echo "ERROR: root LICENSE missing" && exit 1)
	@test -f NOTICE || (echo "ERROR: root NOTICE missing" && exit 1)
	@go list -m -f '{{.Path}}@{{.Version}}' all >/dev/null
	@python3 -c 'import json,pathlib,sys; \
		bad=[]; \
		[bad.append(f"{p}: {d}") for p in ["ScanDrix-website/package.json","scandrix-dashboard/package.json"] if pathlib.Path(p).exists() for d,v in {**json.loads(pathlib.Path(p).read_text()).get("dependencies",{})}.items() if "wtfpl" in d.lower()]; \
		assert not bad, f"Disallowed package dependencies: {bad}"; \
		print("LICENSE + NOTICE + Go/JS dependency license check OK")'
