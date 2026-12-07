.PHONY: help
help:
	@cat Makefile | grep '^[a-z]*[:]$$'

# CalVer from HEAD's commit date; git tags stay semver (the Go module version).
VERSION = $(shell git log -1 --date=format:'%y.%-m.%-d' --format='v%ad-%h' --abbrev=7 HEAD)

.PHONY: version
version:
	@echo $(VERSION)

.PHONY: install
install:
	go install -ldflags "-X main.version=$(VERSION)" ./cmd/rerun

.PHONY: build
build:
	@rm -rf ./bin/*
	@mkdir -p ./bin
	go build -ldflags "-X main.version=$(VERSION)" -o ./bin/rerun ./cmd/rerun

.PHONY: test
test:
	go test ./...

.PHONY: run
run:
	go run ./cmd/rerun --except bin '*.md' -- echo rerun
