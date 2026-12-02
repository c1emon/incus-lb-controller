#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
if [ -z "${KUBEBUILDER_ASSETS:-}" ]; then
    KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.37.x)
fi
if [ -z "$KUBEBUILDER_ASSETS" ]; then
    echo "setup-envtest returned an empty asset path" >&2
    exit 1
fi
for binary in kube-apiserver etcd; do
    if [ ! -f "$KUBEBUILDER_ASSETS/$binary" ] || [ ! -x "$KUBEBUILDER_ASSETS/$binary" ]; then
        echo "Missing executable envtest asset: $binary" >&2
        exit 1
    fi
done
export KUBEBUILDER_ASSETS
exec go test -race -count=1 ./...
