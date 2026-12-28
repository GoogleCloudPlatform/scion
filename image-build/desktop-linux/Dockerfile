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

# Minimal Linux desktop guest: headless sway + wayvnc + a terminal and font.
# wayvnc listens on guest loopback only; the image EXPOSEs no port. Runs as a
# non-root user. Build context: image-build/desktop-linux/.
#
# The base is pinned by digest (debian:trixie-slim multi-arch index). Bumping
# it is an explicit, reviewed change.
FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979

ARG GIT_COMMIT=""
ARG VERSION=""
LABEL org.opencontainers.image.title="scion-desktop-linux" \
      org.opencontainers.image.description="Minimal isolated Linux desktop guest (sway + wayvnc)" \
      org.opencontainers.image.source="https://github.com/GoogleCloudPlatform/scion" \
      org.opencontainers.image.revision="${GIT_COMMIT}" \
      org.opencontainers.image.version="${VERSION}"

RUN apt-get update && \
    apt-get install -y --no-install-recommends sway wayvnc foot fonts-dejavu-core && \
    rm -rf /var/lib/apt/lists/*

RUN groupadd --gid 10001 desktop && \
    useradd --uid 10001 --gid desktop --create-home --shell /usr/sbin/nologin desktop && \
    install -d -m 0700 -o desktop -g desktop /run/user/10001

COPY sway.conf /etc/scion-desktop/sway.conf
COPY --chmod=0755 entrypoint.sh /usr/local/bin/scion-desktop-entrypoint

ENV XDG_RUNTIME_DIR=/run/user/10001
USER 10001:10001
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/scion-desktop-entrypoint"]
