.PHONY: help
help:
	@cat Makefile | grep '^[a-z]*[:]$$'

.PHONY: install
install:
	go install -ldflags "-X main.version=$$(git log -1 --date=format:'%y.%-m.%-d' --format='v%ad-%h' --abbrev=7 HEAD)" ./cmd/rerun

.PHONY: build
build:
	@rm -rf ./bin/*
	@mkdir -p ./bin
	go build -o ./bin/rerun ./cmd/rerun

.PHONY: test
test:
	go test ./...

.PHONY: run
run:
	go run ./cmd/rerun --except bin '*.md' -- echo rerun
