.PHONY: test integration vet build

INTEGRATION_TIMEOUT ?= 60s
GO_BUILD_TAGS ?= nomsgpack
GO_BUILD_LDFLAGS ?= -s -w
TEST_FLAGS ?=
TEST_PACKAGES ?= ./cmd/... ./internal/... ./pkg/... ./sdk/... ./service/... ./testutil/...

test:
	CGO_ENABLED=0 go test -tags=$(GO_BUILD_TAGS) $(TEST_FLAGS) $(TEST_PACKAGES)

integration:
	@test -n "$$TEST_DATABASE_URL" || (echo 'TEST_DATABASE_URL is required'; exit 1)
	@test -n "$$TEST_REDIS_URL" || (echo 'TEST_REDIS_URL is required'; exit 1)
	go test -tags=$(GO_BUILD_TAGS) -vet=off -race -count=1 -timeout=$(INTEGRATION_TIMEOUT) $(TEST_PACKAGES)
	go vet -tags=$(GO_BUILD_TAGS) ./...

vet:
	CGO_ENABLED=0 go vet -tags=$(GO_BUILD_TAGS) ./...

build:
	CGO_ENABLED=0 go build -tags=$(GO_BUILD_TAGS) -buildvcs=false -ldflags="$(GO_BUILD_LDFLAGS)" -o bin/server ./cmd/server

SWAG = $(shell go env GOPATH)/bin/swag
FRAMEWORK_DIR = $(shell go list -m -f '{{.Dir}}' github.com/FlyTOmeLight/server-go)
SWAG_SCAN_DIRS = internal/app/agent,internal/app/session,internal/app/run,internal/app/memory,internal/sandboxcenter,sdk/go/agenticv1,pkg/agent,pkg/browserpolicy,pkg/execution,pkg/memory,pkg/workspace,$(FRAMEWORK_DIR)/errors,$(FRAMEWORK_DIR)/apierr,$(shell go env GOROOT)/src/encoding/json

.PHONY: doc install-doc
install-doc:
	go install github.com/swaggo/swag/cmd/swag@v1.8.4

doc:
	$(SWAG) init -d $(SWAG_SCAN_DIRS) -g doc.go --instanceName=Agentic --parseInternal --ot json,yaml -o doc/openapi
