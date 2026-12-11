#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
AIRLOCK_DIR="${AIRLOCK_DIR:-$(cd "$ROOT_DIR/../airlock" && pwd)}"
SRC_DIR="$AIRLOCK_DIR/gen/airlock/v1"
DST_DIR="$ROOT_DIR/internal/airlockv1"

usage() {
	printf 'usage: %s [sync|check]\n' "$(basename "$0")" >&2
}

copy_files() {
	local dst="$1"
	mkdir -p "$dst"
	cp "$SRC_DIR/api.pb.go" "$dst/api.pb.go"
	cp "$SRC_DIR/types.pb.go" "$dst/types.pb.go"
	cp "$SRC_DIR/deployments.pb.go" "$dst/deployments.pb.go"
	cp "$SRC_DIR/bindings.pb.go" "$dst/bindings.pb.go"
	cp "$SRC_DIR/testing.pb.go" "$dst/testing.pb.go"
	cp "$SRC_DIR/resources.pb.go" "$dst/resources.pb.go"
	cp "$SRC_DIR/action_links.pb.go" "$dst/action_links.pb.go"
	cp "$SRC_DIR/runtime_logs.pb.go" "$dst/runtime_logs.pb.go"
	cp "$SRC_DIR/source_reconciliation.pb.go" "$dst/source_reconciliation.pb.go"
}

mode="${1:-sync}"
case "$mode" in
	sync)
		copy_files "$DST_DIR"
		;;
	check)
		tmp="$(mktemp -d)"
		trap 'rm -rf "$tmp"' EXIT
		copy_files "$tmp"
		diff -u "$tmp/api.pb.go" "$DST_DIR/api.pb.go"
		diff -u "$tmp/types.pb.go" "$DST_DIR/types.pb.go"
		diff -u "$tmp/deployments.pb.go" "$DST_DIR/deployments.pb.go"
		diff -u "$tmp/bindings.pb.go" "$DST_DIR/bindings.pb.go"
		diff -u "$tmp/testing.pb.go" "$DST_DIR/testing.pb.go"
		diff -u "$tmp/resources.pb.go" "$DST_DIR/resources.pb.go"
		diff -u "$tmp/action_links.pb.go" "$DST_DIR/action_links.pb.go"
		diff -u "$tmp/runtime_logs.pb.go" "$DST_DIR/runtime_logs.pb.go"
		diff -u "$tmp/source_reconciliation.pb.go" "$DST_DIR/source_reconciliation.pb.go"
		;;
	-h|--help|help)
		usage
		;;
	*)
		usage
		exit 2
		;;
esac
