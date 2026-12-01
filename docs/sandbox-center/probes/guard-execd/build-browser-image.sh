#!/bin/sh
# Build the browser runtime with the same Guard and execd as the ordinary image.
set -eu

probe=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
tag=${1:-wave1}
arch=${TARGETARCH:-$(docker version --format '{{.Server.Arch}}')}
base_tag="browser-base-$tag-$arch"
TARGETARCH="$arch" "$probe/build-image.sh" "$base_tag"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT HUP INT TERM
cp "$probe/browser_driver.py" "$probe/patches/browser-network.py" "$work/"
cat > "$work/Dockerfile" <<'DOCKERFILE'
ARG GUARD_IMAGE=agentic-guard-execd:wave1
FROM ${GUARD_IMAGE} AS guard
FROM mcr.microsoft.com/playwright/python:v1.58.0-noble
COPY browser-network.py /opt/browser/patch-network.py
RUN python -m venv --without-pip /opt/browser/venv && python -m pip --python /opt/browser/venv/bin/python install --no-cache-dir playwright==1.58.0 \
    && /opt/browser/venv/bin/python /opt/browser/patch-network.py /opt/browser/venv/lib/python3.12/site-packages/playwright/driver/package/lib/server/chromium/crNetworkManager.js \
    && ln -s /ms-playwright /opt/browser/chromium
COPY --from=guard /guard /guard
COPY --from=guard /execd /execd
COPY browser_driver.py /opt/browser/driver.py
ENTRYPOINT ["/guard"]
DOCKERFILE
docker build --platform "linux/$arch" --build-arg "GUARD_IMAGE=agentic-guard-execd:$base_tag" \
    -t "agentic-guard-browser:$tag" "$work"
docker image inspect "agentic-guard-browser:$tag" --format '{{.Id}}'
