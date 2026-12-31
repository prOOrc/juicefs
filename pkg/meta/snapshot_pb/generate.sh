#!/usr/bin/env bash
# Regenerates the Go stubs for the snapshot proto mirror (change
# add-consolidation-scan-sources, task 4F.1). Same toolchain pin as the other
# proto mirrors of the fork (keymanager_pb, authz_pb): protoc + protoc-gen-go
# + protoc-gen-go-grpc from PATH, paths=source_relative so the generated
# files land next to snapshot.proto.
#
# After protoc, the global protoregistry registration is demoted into private
# registries by pkg/meta/proto_mirrors_postprocess.sh: the platform binary
# links this mirror together with its own registration of the same contract,
# and the second global registration panics at init. The hand-written header
# comment is not preserved by protoc — re-add it after regeneration.
#
# Usage: run from the repository root:  bash pkg/meta/snapshot_pb/generate.sh
set -euo pipefail

cd "$(dirname "$0")"

protoc -I . \
  --go_out=. --go_opt=paths=source_relative \
  --go-grpc_out=. --go-grpc_opt=paths=source_relative \
  snapshot.proto

bash ../proto_mirrors_postprocess.sh
