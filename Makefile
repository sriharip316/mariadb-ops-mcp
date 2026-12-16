BINARY := mariadb-ops-mcp
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.serverVersion=$(VERSION)

.PHONY: help build test race cover vet lint fmt tidy integration lab-up lab-serve lab-test lab-run lab-down lab-status lab-logs lab-env clean

help: ## list the targets
	@awk 'BEGIN {FS = ":.*##"; printf "Usage: make \033[36m<target>\033[0m\n"} /^[a-z-]+:.*?##/ {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## build the server binary into bin/
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/mariadb-ops-mcp

test: ## run the unit tests
	go test ./...

race: ## run the unit tests under the race detector
	go test -race ./...

cover: ## run the unit tests with a coverage summary
	go test -covermode=atomic -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

vet: ## run go vet
	go vet ./...

lint: vet ## run golangci-lint
	golangci-lint run ./...
	staticcheck ./...
	govulncheck ./...

fmt: ## format every Go file
	go fmt ./...

tidy: ## fail on go.mod or go.sum drift
	go mod tidy
	git diff --exit-code -- go.mod go.sum

ifdef TLS
export LAB_TLS := $(TLS)
endif

lab-test: ## run the integration tests against a served lab (V=11.8, optional TLS=1)
	scripts/lab/lab.sh test $(V)

integration: lab-test ## the same tests, under the name go test gives them

lab-up: ## start and set up the lab for one MariaDB version (V=11.8, optional TLS=1)
	scripts/lab/lab.sh up $(V)

lab-serve: ## build the server and start it in the lab (V=11.8, optional TLS=1)
	scripts/lab/lab.sh serve $(V)

lab-run: ## lab-up, lab-serve and the integration tests (V=11.8, optional TLS=1)
	scripts/lab/lab.sh run $(V)

lab-down: ## remove the lab for one MariaDB version (V=11.8)
	scripts/lab/lab.sh down $(V)

lab-status: ## show the lab containers for one MariaDB version (V=11.8)
	scripts/lab/lab.sh status $(V)

lab-logs: ## show the primary server log for one MariaDB version (V=11.8)
	scripts/lab/lab.sh logs $(V)

lab-env: ## print shell exports for the lab (V=11.8, optional TLS=1)
	scripts/lab/lab.sh env $(V)

clean: ## remove build output
	rm -rf bin coverage.out
