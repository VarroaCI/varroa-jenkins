#!/usr/bin/env bash
# Replaces the copied Agent Substrate client with the files of one release.
# Usage: hack/update-substrate-client.sh <release>, for example v1.1.0.
# SUBSTRATE_CLIENT_SOURCE replaces the download address of the release tree.
set -euo pipefail

release="${1:?usage: hack/update-substrate-client.sh <release>}"
if ! [[ "$release" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "FATAL: '${release}' is not a release of the form vX.Y.Z" >&2
  exit 1
fi
source_url="${SUBSTRATE_CLIENT_SOURCE:-https://raw.githubusercontent.com/agent-substrate/substrate/${release}}"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
target="${root}/internal/agent/sandbox/substrate/ateapi"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

curl -fsSL "${source_url}/api/ateapi/v1/ateapi.pb.go" -o "${work}/ateapi.pb.go"
curl -fsSL "${source_url}/api/ateapi/v1/ateapi_grpc.pb.go" -o "${work}/ateapi_grpc.pb.go"
curl -fsSL "${source_url}/LICENSE" -o "${work}/LICENSE"

for file in ateapi.pb.go ateapi_grpc.pb.go; do
  if ! grep -qx 'package ateapi' "${work}/${file}"; then
    echo "FATAL: ${file} of ${release} does not declare 'package ateapi'" >&2
    exit 1
  fi
done

# All files are checked before the first one is replaced.
for file in LICENSE ateapi.pb.go ateapi_grpc.pb.go; do
  install -m 0644 "${work}/${file}" "${target}/${file}"
done

echo "Put these values in the table of internal/agent/sandbox/substrate/ateapi/hash_test.go:"
(cd "$target" && sha256sum LICENSE ateapi.pb.go ateapi_grpc.pb.go)
echo "Set the release ${release} in internal/agent/sandbox/substrate/ateapi/doc.go."
