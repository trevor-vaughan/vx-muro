#!/usr/bin/env bash
set -euo pipefail
# docker push is only a comment here
goreleaser release --snapshot --clean
cosign generate-key-pair
cosign verify-blob --key cosign.pub --bundle b.json checksums.txt
curl -s http://127.0.0.1:8080/status
