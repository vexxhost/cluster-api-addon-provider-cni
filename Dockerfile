# syntax=docker/dockerfile:1
# Copyright 2026 VEXXHOST, Inc.
# SPDX-License-Identifier: Apache-2.0

FROM --platform=$BUILDPLATFORM golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS builder
WORKDIR /workspace

COPY go.mod go.sum ./
# Retry transient errors from the module proxy.
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download || (sleep 10 && go mod download) || (sleep 30 && go mod download)

COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG LDFLAGS="-s -w"
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "${LDFLAGS}" -o /manager .

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=builder /manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
