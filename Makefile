.PHONY: test integration vet build

INTEGRATION_TIMEOUT ?= 60s

test:
	go test -count=1 ./...

integration:
	@test -n "$$TEST_DATABASE_URL" || (echo 'TEST_DATABASE_URL is required'; exit 1)
	@test -n "$$TEST_REDIS_URL" || (echo 'TEST_REDIS_URL is required'; exit 1)
	go test -race -count=1 -timeout=$(INTEGRATION_TIMEOUT) ./...
	go vet ./...

vet:
	go vet ./...

build:
	go build -o bin/server ./cmd/server

SWAG := $(shell go env GOPATH)/bin/swag
FRAMEWORK_DIR := $(shell go list -m -f '{{.Dir}}' github.com/FlyTOmeLight/server-go)
SWAG_SCAN_DIRS := internal/app/agent,internal/app/session,internal/app/run,internal/app/memory,internal/sandboxcenter,sdk/go/agenticv1,pkg/agent,pkg/browserpolicy,pkg/execution,pkg/memory,pkg/workspace,$(FRAMEWORK_DIR)/errors,$(shell go env GOROOT)/src/encoding/json

.PHONY: doc install-doc
install-doc:
	go install github.com/swaggo/swag/cmd/swag@v1.8.4

doc:
	$(SWAG) init -d $(SWAG_SCAN_DIRS) -g doc.go --instanceName=Agentic --parseInternal -o doc/openapi
