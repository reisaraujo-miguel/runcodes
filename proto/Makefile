# Regenerates the Go bindings checked into this module.
#
# Requirements:
#   - protoc 33 or newer (its include directory holds google/protobuf/*.proto)
#   - protoc-gen-go v1.36.x      (go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12)
#   - protoc-gen-go-grpc v1.6.x  (go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2)
#
# Both plugins must be on PATH. When protoc was unpacked from a release tarball,
# point PROTOC_INCLUDE at that tarball's include directory.
PROTOC ?= protoc
PROTOC_INCLUDE ?= /usr/include

.PHONY: generate vet

generate:
	$(PROTOC) -I . -I "$(PROTOC_INCLUDE)" \
		--go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		judge/v1/judge.proto

vet:
	go vet ./...
