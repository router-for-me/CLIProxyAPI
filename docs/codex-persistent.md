# Persistent mode for Codex models

CPA accepts the [OpenAI Responses SDK](https://github.com/openai/openai-node/blob/master/src/resources/shared.ts) Persistent settings when routing to Codex OAuth. Use a model that advertises `persistent` in `thinking.modes` and has a complete Persistent template in the active Codex client catalog. The bundled catalog includes `gpt-6.3-astra`. Persistent is a work mode separate from the reasoning effort scale.

## OpenAI Responses SDK

Point the SDK at CPA's `/v1` endpoint. Use the ordinary model name, set `reasoning.experimental.persistent.deadline` to `"24h"`, and include the hosted `clock` tool. Omit `reasoning.effort` or set it to `null`. CPA returns HTTP 400 for invalid combinations or an unsupported Codex target.

This Node.js example uses the `openai` package. Set `CPA_BASE` to the CPA server URL without `/v1` and `CPA_API_KEY` to your client key.

```js
import OpenAI from "openai";

const client = new OpenAI({
  baseURL: `${process.env.CPA_BASE}/v1`,
  apiKey: process.env.CPA_API_KEY,
});
const input = [{ role: "user", content: "Use get_node_version to check the Node.js version here." }];
const options = {
  model: "gpt-6.3-astra",
  store: false,
  reasoning: { experimental: { persistent: { deadline: "24h" } } },
  tools: [
    { type: "clock" },
    {
      type: "function",
      name: "get_node_version",
      parameters: { type: "object", properties: {}, required: [], additionalProperties: false },
      strict: true,
    },
  ],
};

for (let step = 0; step < 5; step++) {
  const response = await client.responses.create({ ...options, input });
  const calls = response.output.filter(item => item.type === "function_call");
  if (!calls.length) {
    console.log(response.output_text);
    break;
  }
  input.push(...response.output);
  for (const call of calls) {
    if (call.name !== "get_node_version") throw new Error("Unexpected tool");
    input.push({ type: "function_call_output", call_id: call.call_id, output: process.version });
  }
}
```

Codex OAuth uses stateless HTTP requests. Replay the full input, all returned output items and the tool results with matching `call_id` values. Repeat the settings and tools on the next request. HTTP requests using SDK Persistent with `previous_response_id` receive a 400 asking for full input. WebSocket clients may need to replay the full conversation.

### What reaches the backend

CPA consumes the SDK Persistent field and the hosted `clock` tool. It sets `reasoning.effort` to `"disabled"`, adds developer messages for Persistent mode and the deadline, and supplies the current UTC time on each request. Here is an abbreviated example with the catalog instructions shortened.

```json
{
  "model": "gpt-6.3-astra",
  "store": false,
  "stream": true,
  "reasoning": { "effort": "disabled" },
  "tools": [{ "type": "function", "name": "get_node_version", "parameters": { "type": "object", "properties": {}, "required": [], "additionalProperties": false }, "strict": true }],
  "input": [
    { "type": "message", "role": "developer", "content": [{ "type": "input_text", "text": "<persistent_mode>…</persistent_mode>" }] },
    { "type": "message", "role": "developer", "content": [{ "type": "input_text", "text": "<developer_instructions>…</developer_instructions>\n\nThe task deadline is 2026-12-20 12:05:14 UTC." }] },
    { "role": "user", "content": "Use get_node_version to check the Node.js version here." },
    { "type": "message", "role": "developer", "content": [{ "type": "input_text", "text": "<current_time_reminder>It is 2026-12-19 12:05:14 UTC.</current_time_reminder>" }] }
  ]
}
```

A Codex tool request can arrive as an output item in `response.completed`.

```json
{"type":"function_call","call_id":"call_demo","name":"get_node_version","arguments":"{}"}
```

The client executes the function and appends the original output items followed by its result. For example, Node.js 24.0.0 would produce the following input item.

```json
{"type":"function_call_output","call_id":"call_demo","output":"v24.0.0"}
```

The continuation carries the same deadline and a fresh UTC reminder. CPA preserves client-defined functions, including one named `clock`. It does not execute client tools, start background work or fabricate hosted `clock_call` or `reasoning_deadline` response items.

### Deadlines and configuration changes

- The SDK budget is 24 hours, including time spent waiting for tools. Mid-turn instructions keep the current deadline. The first user message after a final answer starts a new budget.
- A replayed `reasoning_deadline` supplies the current turn's UTC cutoff. CPA consumes hosted clock history and translates Persistent settings in `configuration_update` items. A later explicit effort update switches back to ordinary effort.
- For reliable continuity, use a unique, stable `X-Session-Id` per conversation. Without that header, an identified SDK caller can replay the first tool call to recover its original start time. Without a matching entry or an explicit deadline, a request gets a new budget.
- CPA stores a timestamp under a hashed key scoped to the caller and model in the configured key-value store or bounded process memory. SDK entries have a 48-hour cache lifetime so a tool result arriving just after the 24-hour deadline can still recover the original cutoff.
- The deadline guides the model. The client controls tool execution, cancellation and the number of requests.

## Compatibility

- Native Codex clients keep control of their own mode instructions, effort changes and WebSocket turns, without CPA injecting additional context. Neither a model suffix nor disabled reasoning activates SDK conversion.
- Public OpenAI Responses targets reached through API keys or Sign in with ChatGPT retain their SDK settings. The SDK-to-Codex conversion runs for the Codex backend.
- Payload rules run after the conversion. Token counting includes the generated messages without starting or refreshing a turn. Compaction does not add a new set of mode instructions.
