# List all available recipes
default:
    @just --list

module_dirs := `go list -m -json | grep '"Dir"' | cut -d'"' -f4 | tr '\n' ' '`
module_patterns := `go list -m -json | grep '"Dir"' | cut -d'"' -f4 | sed 's/$/\/.../' | tr '\n' ' '`

# Format code with goimports
fmt:
    goimports -w -local "github.com/AgentDrasil/asgard" {{module_dirs}}
    cd webui && pnpm run fmt

# Run go mod tidy on all modules and sync workspace
tidy:
    @for d in {{module_dirs}}; do \
        echo "Tidying $d..."; \
        (cd "$d" && go mod tidy) || exit 1; \
    done
    go work sync

# Update go mod dependencies across all modules and sync workspace
update-go-deps:
    @for d in {{module_dirs}}; do \
        echo "Updating dependencies in $d..."; \
        (cd "$d" && go get -u -t ./...) || exit 1; \
    done
    @just tidy

# Update pnpm dependencies in webui
update-pnpm-deps:
    cd webui && pnpm update

# Update both Go and pnpm dependencies
update-deps: update-go-deps update-pnpm-deps

# Run golangci-lint
lint:
    golangci-lint run {{module_patterns}}
    cd webui && pnpm run lint

# Build backend and webui
build:
    mkdir -p build && go build -o build/ {{module_patterns}}
    cd webui && pnpm run build

# Test backend and webui
test:
    go test -v {{module_patterns}}
    cd webui && pnpm run test

# Run e2e tests
e2e-test:
    E2E_TEST=true go test -count=1 -v ./agentwrapper/...

# Install aw binary
install-aw:
    go install ./agentwrapper/cmd/aw

# Install agystatusline binary
install-agystatusline:
    go install ./agystatusline/cmd/agystatusline

# Install agent-validate binary
install-agent-validate:
    go install ./cmd/agent-validate

# Install asgard-init binary
install-asgard-init:
    go install ./cmd/asgard-init

# Compile protobuf and gRPC definitions
compile-proto:
    PATH=$PATH:$(go env GOPATH)/bin protoc -I. --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative fakebash/pb/fakebash.proto pkg/runnerpb/runner.proto

# Docker tag form of the commit version: UTC commit time and short commit (':' is not allowed in tags)
image_version := `TZ=UTC git show -s --format=%cd --date=format-local:%Y-%m-%d-%H-%M-%S HEAD` + "-" + `git rev-parse --short=8 HEAD`

# Build the backend Docker image
build-image-backend:
    docker build --target backend -t ghcr.io/agentdrasil/asgard-backend:main -t ghcr.io/agentdrasil/asgard-backend:{{image_version}} -f Dockerfile .

# Build the runner Docker image
build-image-runner:
    docker build --target runner -t ghcr.io/agentdrasil/asgard-runner:main -t ghcr.io/agentdrasil/asgard-runner:{{image_version}} -f Dockerfile .

# Build both Docker images
build-image: build-image-backend build-image-runner
