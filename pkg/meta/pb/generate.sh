#!/usr/bin/env bash
# Regenerates the Go stubs for the core meta protocol package (meta.proto and
# its split files: acl, admin, common, dir_handler, directory, lifecycle,
# locks, streaming, token, xattrs, backup, sts_proxy). Toolchain: protoc +
# protoc-gen-go + protoc-gen-go-grpc from PATH, paths=source_relative so the
# generated files land next to the .proto sources.
#
# The agio-platform binary links this package together with its own minimal
# mirror of the same `pb` proto package
# (internal/drive/infrastructure/metaproxy/pb, rotation.proto): keep the
# message/field/service layout identical to what that mirror declares, and
# never rename the `pb` package.
#
# After protoc, the global protoregistry registration is demoted into private
# registries by pkg/meta/proto_mirrors_postprocess.sh: the platform binary
# links both copies of the same proto package, and the second global
# registration panics at init.
#
# Usage: run from the repository root:  bash pkg/meta/pb/generate.sh
set -euo pipefail

cd "$(dirname "$0")"

for proto in *.proto; do
	protoc -I . \
		--go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		"$proto"
done

bash ../proto_mirrors_postprocess.sh
