SHELL := /bin/bash

ROOT_DIR := $(abspath .)

.PHONY: install install-cli install-fc test e2e fmt

install: install-cli install-fc

install-cli:
	@go install ./cmd/ossir
	@echo "installed ossir"

install-fc:
	@bash "$(ROOT_DIR)/scripts/install_fc.sh"

fmt:
	@gofmt -w $$(find ./cmd ./internal ./e2e -name '*.go' -type f)

test:
	@go test ./...

e2e:
	@OSSIR_E2E=1 go test ./e2e -v
