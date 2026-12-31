#!/usr/bin/env bash
# Demotes the global protoregistry registration of the fork's proto packages
# that are link-conflicting with agio-platform: pkg/meta/authz_pb,
# pkg/meta/keymanager_pb, pkg/meta/snapshot_pb (fork mirrors of platform
# protos) and pkg/meta/pb (the fork's own meta protocol, of which the platform
# keeps a minimal mirror in internal/drive/infrastructure/metaproxy/pb).
#
# Generated code self-registers its descriptor into
# protoregistry.GlobalFiles/GlobalTypes at init; the agio-platform binary
# links each of these packages together with the platform's own registration
# of the same proto package (identical proto package / message / service names
# by design — the copies exist to keep the wire contract), and the second
# global registration panics at init with a name conflict. Nothing in the
# fork performs registry lookups on these descriptors (types and gRPC client
# stubs are used directly), so demoting the registration into private
# registries keeps the descriptors fully usable (marshal/unmarshal, enum
# String, File_* variable) while removing the conflict. The wire contract is
# unchanged. The fork-wide invariant: the fork never registers globally; the
# platform owns the global registrations.
#
# Usage: run from the repository root (or anywhere): call demote from the
# per-package generate.sh scripts after protoc, or standalone:
#   bash pkg/meta/proto_mirrors_postprocess.sh
# Idempotent: already-processed files are skipped.
set -euo pipefail

cd "$(dirname "$0")"

demote() {
	local file="$1" prefix="$2" comment="$3"

	if grep -q "${prefix}_localFiles" "$file"; then
		echo "postprocess: $file already demoted, skipping"
		return 0
	fi

	# 1. protoregistry import next to protoreflect (correct sort order).
	perl -0pi -e 's/(\tprotoreflect "google\.golang\.org\/protobuf\/reflect\/protoreflect"\n)/$1\tprotoregistry "google.golang.org\/protobuf\/reflect\/protoregistry"\n/' "$file"

	# 2. FileRegistry inside the DescBuilder literal, right after NumServices.
	PREFIX="$prefix" COMMENT="$comment" perl -0777 -pi -e '
s/^(\t\t\tNumServices:\s+\d+,\n)/${1}\t\t\t$ENV{COMMENT}\n\t\t\tFileRegistry: $ENV{PREFIX}_localFiles,\n/m' "$file"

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

MIRROR_COMMENT=$'// Mirror copy of an agio-platform proto (see the file header): register\n\t\t\t// the descriptor into private registries instead of protoregistry\n\t\t\t// globals. The platform binary links both copies of the same contract;\n\t\t\t// a second global registration panics with a name conflict. Wire\n\t\t\t// contract is unchanged.'

CORE_PB_COMMENT=$'// Core meta protocol: register the descriptor into private registries\n\t\t\t// instead of protoregistry globals. The agio-platform binary links this\n\t\t\t// package alongside the platform\'s own minimal mirror of the same `pb`\n\t\t\t// proto package (internal/drive/infrastructure/metaproxy/pb), and a\n\t\t\t// second global registration panics with a name conflict. Wire contract\n\t\t\t// is unchanged.'

demote authz_pb/authz.pb.go file_authz_proto "$MIRROR_COMMENT"
demote keymanager_pb/key_manager.pb.go file_key_manager_proto "$MIRROR_COMMENT"
demote snapshot_pb/snapshot.pb.go file_snapshot_proto "$MIRROR_COMMENT"

for f in pb/*.pb.go; do
	case "$f" in
	pb/*_grpc.pb.go) continue ;;
	esac
	base="$(basename "$f" .pb.go)"
	demote "$f" "file_${base}_proto" "$CORE_PB_COMMENT"
done
