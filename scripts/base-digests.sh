#!/bin/bash
set -euo pipefail

# Digest именно запускаемого linux/amd64 manifest, а не общего OCI-индекса.
# Публикуемый бот и GitHub Actions image job зафиксированы на этой платформе.
platform_digest() {
    jq -er '
        [.manifests[]? | select(.platform.os == "linux" and .platform.architecture == "amd64") | .digest]
        | if length == 1 and (.[0] | test("^sha256:[0-9a-f]{64}$")) then .[0]
          else error("expected exactly one linux/amd64 image manifest") end
    '
}

golang=$(awk '/^FROM golang/{print $2; exit}' Dockerfile)
alpine=$(awk '/^FROM alpine/{print $2; exit}' Dockerfile)
[ -n "$golang" ] && [ -n "$alpine" ]
# При недоступности Docker Hub берём тот же тег из зеркала Google.
# Ошибка разбора манифеста остаётся фатальной.
resolve_base() {
    local name=$1 tag=$2 ref=$2 manifest digest
    if ! manifest=$(docker buildx imagetools inspect --raw "$ref"); then
        ref="mirror.gcr.io/library/$tag"
        manifest=$(docker buildx imagetools inspect --raw "$ref")
    fi
    digest=$(platform_digest <<< "$manifest")
    printf '%s=%s\n%s_context=%s=docker-image://%s@%s\n' "$name" "$digest" "$name" "$tag" "$ref" "$digest"
}
resolve_base golang "$golang"
resolve_base alpine "$alpine"
