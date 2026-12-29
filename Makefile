GOLANG_VERSION=$(shell go env GOVERSION)
GOBIN := $(shell go env GOPATH)/bin
GINKGO := $(GOBIN)/ginkgo

# go tool nm ./luet | grep Commit
override LDFLAGS += -X "github.com/MottainaiCI/ssh-compose/cmd.BuildTime=$(shell date -u '+%Y-%m-%d %I:%M:%S %Z')"
override LDFLAGS += -X "github.com/MottainaiCI/ssh-compose/cmd.BuildCommit=$(shell git rev-parse HEAD)"
override LDFLAGS += -X "github.com/MottainaiCI/ssh-compose/cmd.BuildGoVersion=$(GOLANG_VERSION)"

NAME ?= ssh-compose
PACKAGE_NAME ?= $(NAME)
BUILD_PLATFORMS ?= -osarch="linux/amd64" -osarch="linux/386" -osarch="linux/arm"
ROOT_DIR:=$(shell dirname $(realpath $(lastword $(MAKEFILE_LIST))))

.PHONY: all
all: build

.PHONY: fmt
fmt:
	go fmt ./...

.PHONY: test
test:
	go get github.com/onsi/ginkgo/v2/ginkgo
	go get github.com/onsi/gomega/...
	$(GINKGO) -r -flake-attempts 3 ./...

.PHONY: coverage
coverage:
	go test ./... -coverprofile=coverage.txt -race -covermode=atomic

.PHONY: test-coverage
test-coverage:
	PATH="$(GOBIN):$$PATH" scripts/ginkgo.coverage.sh --codecov

.PHONY: clean
clean:
	rm -rf release/

.PHONY: deps
deps:
	go env
	# Installing dependencies...
	#go get golang.org/x/lint/golint
	#go get github.com/mitchellh/gox
	GOBIN=$(GOBIN) go install -mod=mod github.com/onsi/ginkgo/v2/ginkgo
	#go get github.com/onsi/gomega/...
	$(GINKGO) version

.PHONY: build
build:
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)'

.PHONY: build-small
build-small:
	@$(MAKE) LDFLAGS+="-s -w" build
	upx --brute -1 $(NAME)

.PHONY: lint
lint:
	golint ./... | grep -v "be unexported"

.PHONY: vendor
vendor:
	go mod vendor

.PHONY: goreleaser-snapshot
goreleaser-snapshot:
	rm -rf dist/ || true
	GOVERSION=$(GOLANG_VERSION) goreleaser release --skip=validate,publish --snapshot --verbose
