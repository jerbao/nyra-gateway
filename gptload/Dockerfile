ARG GPTLOAD_TAG=v2.0.0-rc.72
ARG GO_IMAGE=golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868
ARG NODE_IMAGE=node:24.18.0-alpine3.24@sha256:a0b9bf06e4e6193cf7a0f58816cc935ff8c2a908f81e6f1a95432d679c54fbfd
ARG RUNTIME_IMAGE=alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

FROM scratch AS upstream
ARG GPTLOAD_TAG
ADD --keep-git-dir=false https://github.com/tbphp/gpt-load.git#${GPTLOAD_TAG} /

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS web
WORKDIR /build
RUN corepack enable && corepack install --global pnpm@11.17.0
COPY --from=upstream /web/package.json /web/pnpm-lock.yaml /web/pnpm-workspace.yaml ./web/
RUN pnpm --dir web install --frozen-lockfile
COPY --from=upstream /internal/webui/page_routes.json /internal/webui/modern_page_routes.json ./internal/webui/
COPY --from=upstream /web ./web
RUN pnpm --dir web run build

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG GPTLOAD_TAG
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOPROXY="https://proxy.golang.org|direct"
WORKDIR /build
RUN apk add --no-cache git
COPY --from=upstream / .
COPY --from=web /build/internal/webui/dist ./internal/webui/dist
COPY gptload/patches /patches
# a failing patch fails the build, so no image is published for an upstream tag the patch does not fit
RUN git apply --verbose /patches/0001-extension-points.patch
COPY gptload/plugin ./plugins/nyra
RUN go mod download
RUN GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -p 8 \
    -ldflags "-s -w -X gpt-load/internal/platform/version.Version=${GPTLOAD_TAG#v}" -o /out/gpt-load

FROM ${RUNTIME_IMAGE} AS runtime
WORKDIR /app
# upgrade instead of pinned versions: Alpine drops old revisions, which would break the scheduled build
RUN apk upgrade --no-cache \
    && apk add --no-cache ca-certificates tzdata \
    && addgroup -S -g 10001 gpt-load \
    && adduser -S -D -H -u 10001 -G gpt-load gpt-load \
    && mkdir -p /app/data \
    && chown 10001:10001 /app/data \
    && chmod 0700 /app/data
ENV HOST=0.0.0.0 DATA_DIR=/app/data
COPY --from=upstream LICENSE THIRD_PARTY_NOTICES.md /app/licenses/
COPY --from=build --chmod=0755 /out/gpt-load /app/gpt-load
EXPOSE 3001
USER 10001:10001
ENTRYPOINT ["/app/gpt-load"]

# BuildKit has no process sandbox: a random port and an explicit stop keep a leftover process from holding the port.
FROM runtime AS smoke
USER root
RUN apk add --no-cache curl jq
COPY gptload/smoke.sh /usr/local/bin/smoke.sh
RUN PORT=$((20000 + $(od -An -N2 -tu2 /dev/urandom) % 40000)) sh /usr/local/bin/smoke.sh /app/gpt-load

# The mount makes the smoke stage a dependency without adding anything to the image.
FROM runtime
RUN --mount=type=bind,from=smoke,source=/usr/local/bin/smoke.sh,target=/mnt/smoke.sh true
