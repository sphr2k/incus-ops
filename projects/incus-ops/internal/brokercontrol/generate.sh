#!/bin/sh
set -eu
tools=$(mktemp -d)
trap 'rm -rf "$tools"' EXIT
GOBIN="$tools" go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
GOBIN="$tools" go install connectrpc.com/connect/v2/cmd/protoc-gen-connect-go@v2.0.1
PATH="$tools:$PATH" protoc -I . --go_out=. --go_opt=paths=source_relative --connect-go_out=. --connect-go_opt=paths=source_relative wire/v1/control.proto
