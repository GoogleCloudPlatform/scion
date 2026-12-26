// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package voiceproto

// SendBodyToolDescription is the send_agent_message "body" parameter
// description shared by every provider adapter so models are told the same
// thing: keep the user's own words rather than rewriting them.
const SendBodyToolDescription = "The message body to send to the agent, copied exactly from the user's own words after the recipient clause (for example, \"Ask Build to tell me a color\" has the body \"tell me a color\"). Do not rephrase, shorten, reword or turn it into a question."
