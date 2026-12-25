#!/bin/sh
# Runs the e2e tests against an image: e2e/run-container.sh IMAGE [go test flags]
# Linux only: host networking lets the browser reach the fixtures on 127.0.0.1.
set -eu
cd "$(dirname "$0")/.."
image=$1
shift
id=$(docker run -d --network host \
    --security-opt seccomp=deploy/seccomp.json \
    --security-opt no-new-privileges --cap-drop ALL \
    -e BROWSER_MCP_LISTEN=127.0.0.1:8080 \
    -e BROWSER_MCP_UI_LISTEN=127.0.0.1:8081 \
    -e BROWSER_MCP_ALLOW_NETWORKS=127.0.0.1/32,::1/128 \
    -e BROWSER_MCP_ENABLE_WEBGL=true \
    "$image")
trap 'code=$?; [ $code = 0 ] || docker logs "$id"; docker rm -f "$id" >/dev/null; exit $code' EXIT
status=starting
for _ in $(seq 60); do
    status=$(docker inspect -f '{{.State.Status}}/{{.State.Health.Status}}' "$id")
    [ "$status" != running/starting ] && break
    sleep 1
done
[ "$status" = running/healthy ] || { echo "container is $status" >&2; exit 1; }
E2E_URL=http://127.0.0.1:8080 go test -count=1 -v "$@" ./e2e
