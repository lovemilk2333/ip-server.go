# ip-server build entry
#
# Builds the Go IP geolocation server for Linux. Builds use the Go linker to
# strip symbols and debug information; no older glibc compatibility target is
# selected.
#
# Usage:
#   make                   build the amd64 server (default)
#   make server-amd64      -> bin/amd64/ip-server
#   make server-arm64      -> bin/arm64/ip-server
#   make server            build both architectures
#   make DEBUG=1 server    keep debug information and disable optimizations
#   make clean             remove bin/

SHELL := /usr/bin/env bash

BIN_DIR := bin
SERVER_NAME := ip-server
SERVER_PKG := ./cmd

ifdef DEBUG
GO_BUILD_FLAGS := -gcflags=all="-N -l"
STRIP_LDFLAGS :=
else
GO_BUILD_FLAGS := -trimpath
STRIP_LDFLAGS := -s -w
endif

.PHONY: all server server-amd64 server-arm64 clean help

all: server-amd64

help:
	@echo "targets:"
	@echo "  server-amd64  $(BIN_DIR)/amd64/$(SERVER_NAME)"
	@echo "  server-arm64  $(BIN_DIR)/arm64/$(SERVER_NAME)"
	@echo "  server        build both Linux architectures"
	@echo "  clean         remove bin/"
	@echo "  DEBUG=1       keep debug info and disable optimizations"

server: server-amd64 server-arm64

server-amd64:
	mkdir -p $(BIN_DIR)/amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build $(GO_BUILD_FLAGS) \
			-ldflags "$(STRIP_LDFLAGS)" \
			-o $(BIN_DIR)/amd64/$(SERVER_NAME) \
			$(SERVER_PKG)
	@echo "built $(BIN_DIR)/amd64/$(SERVER_NAME)"

server-arm64:
	mkdir -p $(BIN_DIR)/arm64
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
		go build $(GO_BUILD_FLAGS) \
			-ldflags "$(STRIP_LDFLAGS)" \
			-o $(BIN_DIR)/arm64/$(SERVER_NAME) \
			$(SERVER_PKG)
	@echo "built $(BIN_DIR)/arm64/$(SERVER_NAME)"

clean:
	rm -rf bin/*
