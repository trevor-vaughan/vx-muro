#!/usr/bin/env bash
# Usage: check-no-publish.sh [--workflows DIR] [--goreleaser FILE] [--taskfile FILE]
#                            [--scripts DIR] [--actions DIR] [--tree DIR]
# Fails (exit 1, "file:line: rule: message" per violation) if a GitHub workflow,
# .goreleaser.yaml, the offline cosign signing config, a Taskfile, a *.sh, a
# Venom suite script or a local action could publish.
# Defaults are relative to the current directory: run it from the repository
# root (task ci:guard does); argument paths are resolved from where you call it.
# The checker is test/guard (YAML-parsed); its tests hold a case per rule.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
# Built, not `go run`: go run turns the checker's exit status into 1.
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
go build -C "$root" -o "$bin/guard" ./test/guard
"$bin/guard" "$@"
