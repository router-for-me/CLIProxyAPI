# Next

## 2026-12-02 — Native HTTP Responses continuation guard

Part of [verJSON/verjson-cli#448](https://github.com/verJSON/verjson-cli/issues/448).

- Reject nonempty `previous_response_id` with HTTP 400 and `full_replay_required` before already-resolved standalone native Codex, Claude, xAI, or Antigravity HTTP execution can discard conversation history, including mixed-provider routes.
- Preserve complete-history requests, explicit model names, WebSocket GET requests, compatible passthrough providers, and plugin-owned execution.
- Verify streaming and nonstreaming behavior against loopback Codex/Claude fixtures; no live account qualification is implied.

Design: validate the already-resolved native provider set before auth selection. Do not create a replay store or mutate business payloads. Clients must replay complete portable history without the provider-specific response pointer; this guard does not establish portability of encrypted or compacted continuation state.

Home-managed dispatch is outside this guard: it selects its native executor later and requires separate continuation qualification.
