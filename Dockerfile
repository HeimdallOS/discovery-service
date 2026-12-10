# SPDX-License-Identifier: Apache-2.0
# Copyright The HeimdallOS Authors.

FROM --platform=$BUILDPLATFORM golang:1.26 AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/discovery-service ./cmd/discovery-service

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/discovery-service /discovery-service

USER 65532:65532

# gRPC
EXPOSE 3000
# metrics and health checks
EXPOSE 2122

ENTRYPOINT ["/discovery-service"]
