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

ARG BASE_IMAGE
FROM ${BASE_IMAGE}

# Exact hermes-agent PyPI release; bump deliberately and verify CLI flags in
# config.yaml (the build-time smoke check below catches flag drift).
ARG HERMES_VERSION=0.19.0

# Install Node.js 22 LTS (required by Hermes for tool execution).
# After installing, remove the nodesource apt-source entries so that
# subsequent RUN layers' apt-get update does not re-fetch the nodesource
# InRelease file, which causes a QEMU arm64 "Cannot allocate memory" crash.
RUN curl -fsSL https://deb.nodesource.com/setup_22.x | bash - \
  && apt-get install -y --no-install-recommends nodejs \
  && rm -f /etc/apt/sources.list.d/nodesource.sources \
           /etc/apt/sources.list.d/nodesource.list \
           /etc/apt/preferences.d/nodejs \
           /etc/apt/preferences.d/nsolid \
           /usr/share/keyrings/nodesource.gpg \
  && apt-get clean && rm -rf /var/lib/apt/lists/*

# Install ripgrep (required by Hermes for code search)
RUN apt-get update && apt-get install -y --no-install-recommends ripgrep \
  && apt-get clean && rm -rf /var/lib/apt/lists/*

# Install pip (not included in scion-base)
RUN apt-get update && apt-get install -y --no-install-recommends python3-pip \
  && apt-get clean && rm -rf /var/lib/apt/lists/*

# Install Hermes Agent with Vertex AI support (google-auth for ADC).
#
# --ignore-installed: this Dockerfile's own `apt-get install python3-pip`
# step above pulls in python3-wheel, which pulls in python3-packaging — both
# dpkg-managed, so neither has a pip RECORD file. hermes-agent[vertex]
# transitively wants a newer packaging than dpkg's, and pip's normal
# "uninstall the old version first" step fails on a RECORD-less package
# ("Cannot uninstall packaging: uninstall-no-record-file"). -I/--ignore-installed
# is a global flag — pip has no per-package form — so this installs the whole
# resolved dependency set into /usr/local/lib/python3.X/dist-packages without
# uninstalling anything. That path precedes /usr/lib/python3/dist-packages on
# Debian's sys.path, so the dpkg copies are shadowed, not modified: apt/dpkg's
# own records and files are untouched.
RUN --mount=type=secret,id=pipconf,target=/etc/pip.conf,required=false \
    if [ -n "${HERMES_VERSION}" ]; then \
      pip install --no-cache-dir --break-system-packages --ignore-installed "hermes-agent[vertex]==${HERMES_VERSION}"; \
    else \
      pip install --no-cache-dir --break-system-packages --ignore-installed "hermes-agent[vertex]"; \
    fi

# Build-time smoke check: prove the freshly installed CLI imports, runs,
# advertises every configured flag in --help, and parses the full argv
# combinations Scion builds from config.yaml before the layer is considered
# good, rather than discovering an import-time or CLI-flag break at start.
RUN --mount=type=bind,source=config.yaml,target=/tmp/config.yaml,readonly \
    --mount=type=bind,source=check_cli_flags.py,target=/tmp/check_cli_flags.py,readonly \
    hermes --version && python3 /tmp/check_cli_flags.py /tmp/config.yaml

RUN mkdir -p /home/scion/.hermes /home/scion/.hermes/skills \
  && chown -R scion:scion /home/scion/.hermes

CMD ["hermes"]
