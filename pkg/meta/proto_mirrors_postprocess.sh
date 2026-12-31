#!/usr/bin/env bash
# Demotes the global protoregistry registration of the fork's proto mirror
# stubs (pkg/meta/authz_pb, pkg/meta/keymanager_pb, pkg/meta/snapshot_pb).
#
# These packages are mirrors of agio-platform protos (see the file headers).
# Generated code self-registers its descriptor into
# protoregistry.GlobalFiles/GlobalTypes at init; the agio-platform binary
# links each mirror together with the platform's own registration of the very
# same proto contract (proto package, messages and service names are identical
# by design — the mirror exists to keep the wire contract), and the second
# global registration panics at init with a name conflict. The mirrors only
# use the generated Go types and gRPC client stubs directly, never registry
# lookups, so demoting the registration into private registries keeps the
# descriptors fully usable (marshal/unmarshal, enum String, File_* variable)
# while removing the conflict. The wire contract is unchanged.
#
# Usage: run from the repository root (or anywhere): call demote from the
# per-mirror generate.sh scripts after protoc, or standalone:
#   bash pkg/meta/proto_mirrors_postprocess.sh
# Idempotent: already-processed files are skipped.
set -euo pipefail

cd "$(dirname "$0")"

demote() {
	local file="$1" prefix="$2"

	if grep -q "${prefix}_localFiles" "$file"; then
		echo "postprocess: $file already demoted, skipping"
		return 0
	fi

	# 1. protoregistry import next to protoreflect (correct sort order).
	perl -0pi -e 's/(\tprotoreflect "google\.golang\.org\/protobuf\/reflect\/protoreflect"\n)/$1\tprotoregistry "google.golang.org\/protobuf\/reflect\/protoregistry"\n/' "$file"

	# 2. FileRegistry inside the DescBuilder literal, right after NumServices.
	PREFIX="$prefix" perl -0777 -pi -e '
s/^(\t\t\tNumServices:\s+\d+,\n)/${1}\t\t\t\/\/ Mirror copy of an agio-platform proto (see the file header): register\n\t\t\t\/\/ the descriptor into private registries instead of protoregistry\n\t\t\t\/\/ globals. The platform binary links both copies of the same contract;\n\t\t\t\/\/ a second global registration panics with a name conflict. Wire\n\t\t\t\/\/ contract is unchanged.\n\t\t\tFileRegistry: $ENV{PREFIX}_localFiles,\n/m' "$file"

	# 3. TypeRegistry inside the TypeBuilder literal, right after MessageInfos.
	PREFIX="$prefix" perl -0777 -pi -e '
s/^(\t\tMessageInfos:\s+$ENV{PREFIX}_msgTypes,\n)/${1}\t\tTypeRegistry: $ENV{PREFIX}_localTypes,\n/m' "$file"

	# 4. Private registry variables.
	cat >> "$file" <<EOF

// Private registries for the mirrored descriptor: see ${prefix}_init.
var (
	${prefix}_localFiles = new(protoregistry.Files)
	${prefix}_localTypes = new(protoregistry.Types)
)
EOF

	# Normalize alignment produced by the insertions.
	gofmt -w "$file"

	# Fail loudly if any step stopped matching (protoc-gen-go layout change) —
	# a silently missed demotion brings the init panic back.
	grep -Eq "FileRegistry:[[:space:]]*${prefix}_localFiles," "$file" || {
		echo "postprocess: failed to add FileRegistry to $file" >&2
		return 1
	}
	grep -Eq "TypeRegistry:[[:space:]]*${prefix}_localTypes," "$file" || {
		echo "postprocess: failed to add TypeRegistry to $file" >&2
		return 1
	}
	grep -q 'protoregistry "google.golang.org/protobuf/reflect/protoregistry"' "$file" || {
		echo "postprocess: failed to add protoregistry import to $file" >&2
		return 1
	}
	echo "postprocess: $file demoted"
}

demote authz_pb/authz.pb.go file_authz_proto
demote keymanager_pb/key_manager.pb.go file_key_manager_proto
demote snapshot_pb/snapshot.pb.go file_snapshot_proto
