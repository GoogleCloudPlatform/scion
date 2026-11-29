# Hermes Harness Bundle

Scion harness configuration for [Hermes Agent](https://github.com/nousresearch/hermes-agent),
Nous Research's AI coding agent (MIT license).

## Install

From a repository checkout:

```sh
scion harness-config install harnesses/hermes
```

Or directly from GitHub:

```sh
scion harness-config install github.com/GoogleCloudPlatform/scion/tree/main/harnesses/hermes
```

## Auth Modes

| Mode | Env Var | Notes |
|------|---------|-------|
| `api-key` (default) | `ANTHROPIC_API_KEY` | Anthropic key (highest precedence) |
| `api-key` | `OPENAI_API_KEY` | OpenAI key |
| `api-key` | `GOOGLE_API_KEY` | Google AI Studio key |

## Bundle Layout

```
hermes/
  config.yaml       # Harness configuration (provisioner, capabilities, auth)
  provision.py       # Container-side provisioner (pre-start hook)
  capture_auth.py    # Credential capture for no-auth flow
  Dockerfile         # Image build (FROM scion-base)
  cloudbuild.yaml    # Cloud Build configuration
```

## Known Limitations

- **Initial / Resume Prompts**: `hermes-agent` `0.19.0` (`hermes chat`) has no interactive initial-prompt CLI flag or positional prompt argument (`-q`/`--query` runs a single non-interactive query and exits, and `-c` treats a trailing positional token as a session name). Scion refuses starting or resuming a Hermes agent with an initial task/prompt; start or resume without a task and send prompts with `scion message`.

## Build the Image

```sh
# Local Docker build
docker build --build-arg BASE_IMAGE=scion-base:latest -t scion-hermes:latest -f Dockerfile .

# Cloud Build
gcloud builds submit --config cloudbuild.yaml .
```
