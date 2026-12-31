#!/usr/bin/env bash
# Regenerates the Go stubs for the key manager proto mirror. Same toolchain
# pin as the other proto mirrors of the fork (authz_pb, snapshot_pb): protoc +
# protoc-gen-go + protoc-gen-go-grpc from PATH, paths=source_relative so the
# generated files land next to key_manager.proto.
#
# This package is a mirror of agio-platform's
# src/application/authz/proto/key_manager.proto (the wire contract with the
# platform KeyManagerService): keep the message/field/service layout
# identical; only go_package and the file header differ. The hand-written
# header comment is not preserved by protoc — re-add it after regeneration.
#
# After protoc, the global protoregistry registration is demoted into private
# registries by pkg/meta/proto_mirrors_postprocess.sh: the platform binary
# links this mirror together with its own registration of the same contract,
# and the second global registration panics at init.
#
# Usage: run from the repository root:  bash pkg/meta/keymanager_pb/generate.sh
set -euo pipefail

cd "$(dirname "$0")"

protoc -I . \
  --go_out=. --go_opt=paths=source_relative \
  --go-grpc_out=. --go-grpc_opt=paths=source_relative \
  key_manager.proto

bash ../proto_mirrors_postprocess.sh
