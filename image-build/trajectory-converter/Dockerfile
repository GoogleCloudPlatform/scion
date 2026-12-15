# syntax=docker/dockerfile:1
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Slim, non-root distroless image for the standalone trajectory converter job
# (`sciontool trajectory convert`). Contains only a static CGO-free sciontool
# binary and CA certificates from distroless — no shell, no package manager,
# no Hub credentials.

FROM golang:1.26.11-bookworm AS go-builder
WORKDIR /src
ENV GOWORK=off

ARG GIT_COMMIT=""
ARG VERSION=""
ARG BUILD_TIME=""

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY harnesses/ ./harnesses/
COPY internal/ ./internal/
COPY pkg/ ./pkg/
COPY proto/ ./proto/
COPY resources/ ./resources/
COPY third_party/ ./third_party/
COPY web/*.go ./web/
COPY image-build/lib/assert-no-cgo.sh /opt/scion-image-build/lib/assert-no-cgo.sh

RUN BUILD_TIME="${BUILD_TIME:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}" && \
    SCIONTOOL_PKG="github.com/GoogleCloudPlatform/scion/cmd/sciontool/commands" && \
    SCIONTOOL_LDFLAGS="-s -w -X ${SCIONTOOL_PKG}.BuildTime=${BUILD_TIME}" && \
    if [ -n "${GIT_COMMIT}" ]; then \
        SCIONTOOL_LDFLAGS="${SCIONTOOL_LDFLAGS} -X ${SCIONTOOL_PKG}.Commit=${GIT_COMMIT}"; \
    fi && \
    if [ -n "${VERSION}" ]; then \
        SCIONTOOL_LDFLAGS="${SCIONTOOL_LDFLAGS} -X ${SCIONTOOL_PKG}.Version=${VERSION}"; \
    fi && \
    CGO_ENABLED=0 go build -buildvcs=false -tags no_embed_web,sciontool_s3 -ldflags="${SCIONTOOL_LDFLAGS}" -o /usr/local/bin/sciontool ./cmd/sciontool/ && \
    bash /opt/scion-image-build/lib/assert-no-cgo.sh /usr/local/bin/sciontool

FROM gcr.io/distroless/static-debian12:nonroot AS runtime

ARG GIT_COMMIT=""
ARG VERSION=""
LABEL org.opencontainers.image.revision="${GIT_COMMIT}"
LABEL org.opencontainers.image.version="${VERSION}"

COPY --from=go-builder /usr/local/bin/sciontool /usr/local/bin/sciontool

# Run as distroless nonroot (65532:65532); sciontool trajectory convert fails
# closed as root without a privilege-drop target.
USER 65532:65532

ENTRYPOINT ["/usr/local/bin/sciontool", "trajectory", "convert"]
