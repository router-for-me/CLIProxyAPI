# Mistral Vibe bridge

`vibe-bridge` serves an OpenAI-style text model (default `vibe-code`) on loopback. Clients can connect directly or through CLIProxyAPI. The bridge starts the official `vibe-acp` executable for each conversation, using the existing Vibe profile for authentication and inference. [Mistral supports using its Vibe agent via ACP in third-party clients.](https://www.reddit.com/r/MistralAI/comments/1y3nr3a/vibe_update_vibe_allowance_changes/)

## Setup

1. Install the [official Vibe CLI](https://docs.mistral.ai/vibe/code/cli), run `vibe --setup`, and choose browser sign-in with your Mistral account. Use a Vibe profile whose active model is hosted by Mistral, and ensure `~/.vibe/.env` does not contain a `MISTRAL_API_KEY` if you want usage to draw from your Mistral Vibe subscription allowance instead of an API key. If your login lives in a separate profile, set `VIBE_HOME` to that profile's directory when starting the bridge.
2. Set `VIBE_BRIDGE_TOKEN` to a private random token and start the bridge. The default listener is `127.0.0.1:8789`.
   - `-vibe-model ALIAS` selects a Vibe model per process via `VIBE_ACTIVE_MODEL` without modifying `~/.vibe/config.toml`.
   - `-model-id NAME` overrides the exposed OpenAI model ID (default `vibe-code`).
   - `-max-concurrency N` sets the maximum number of concurrent Vibe ACP requests (default `2`).

   ```sh
   export VIBE_BRIDGE_TOKEN="$(openssl rand -hex 32)"
   go run ./cmd/vibe-bridge
   ```

   If you downloaded a prebuilt bridge, run `./vibe-bridge` in place of the Go command.

## Connect directly

Use base URL `http://127.0.0.1:8789/v1`, model `vibe-code`, and the value of `VIBE_BRIDGE_TOKEN` as the API key. After the initial Vibe sign-in, the bridge starts `vibe-acp` on demand. You can close the interactive Vibe CLI and run the bridge on its own.

```sh
curl http://127.0.0.1:8789/v1/chat/completions \
  -H "Authorization: Bearer $VIBE_BRIDGE_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"model":"vibe-code","messages":[{"role":"user","content":"Reply with one sentence about Go."}]}'
```

The direct endpoints are `GET /v1/models` and `POST /v1/chat/completions`.

## Connect through CLIProxyAPI

Add this entry under `api-keys.openai-compatibility` in your existing CLIProxyAPI v8 config. Use the same token you set for the bridge.

```yaml
api-keys:
  openai-compatibility:
    - name: vibe
      base-url: http://127.0.0.1:8789/v1
      keys:
        - api-key: "<your VIBE_BRIDGE_TOKEN>"
      models:
        - name: vibe-code
```

Run both processes on the same host and network namespace. Send requests to your usual CLIProxyAPI URL with its client API key and model `vibe-code`. CLIProxyAPI can translate text requests on `/v1/responses` into Chat Completions.

## Request behavior

The bridge accepts text chat with history, optional SSE streaming, `max_tokens` / `max_completion_tokens` (forwarded as a session-local Vibe setting), and reasoning output (`reasoning_content` when Vibe emits `agent_thought_chunk`). Each request creates a fresh Vibe session and includes the supplied history in its prompt. Vibe uses its own agent instructions and interprets the caller's role labels inside that prompt. The bridge reports token usage when ACP returns it.

Standard sampling and metadata parameters that Vibe ACP does not expose (such as `temperature`, `top_p`, `presence_penalty`, `frequency_penalty`, `stop`, `seed`, and `reasoning_effort`) are accepted and ignored so standard OpenAI clients and CLIProxyAPI translations work out of the box. Client-provided tools, images, non-text `response_format`, and `n > 1` are explicitly rejected. The bridge starts Vibe in an empty working directory with tools, skills, MCP, and connectors disabled.

The bridge uses the official Vibe agent and has no inference API fallback. Vibe's normal account settings still govern billing. Disable pay-as-you-go in the [Mistral billing settings](https://docs.mistral.ai/admin/billing-usage/subscriptions) if you want Vibe to stop at the included allowance.
