#!/bin/sh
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

# Launch OpenCode 2.x in standalone mode so every container run has an
# isolated server that inherits container environment variables rather than
# attaching to a shared background daemon. Disable the built-in self-updater
# so container runs stay on the pinned image version.
export OPENCODE_DISABLE_AUTOUPDATE=1
exec opencode --standalone "$@"
