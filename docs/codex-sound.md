# Experimental Sound generation with Codex OAuth

Generate sound effects, ambience, and instrumental music for a project. This CLIProxyAPI extension uses the ChatGPT-hosted Sound tool. [OpenAI's Sound guide](https://help.openai.com/en/articles/20001764-generating-sound-in-chatgpt-and-codex) describes availability and usage limits. The upstream interface can change without notice.

## Enable Sound

Use a local Codex OAuth account with Sound access and configure client authentication. The routes return HTTP 404 by default. To enable them, add this setting to the v8 configuration.

```yaml
multimedia:
  codex-sound: true
```

The proxy checks the account's live tool catalog before sending a prompt. It skips API keys, custom base URLs and requests routed to nested SIWC credentials. Home dispatch is unsupported. Use a dedicated account pool when prompts or generations should stay separate from other users. Anyone with access to the selected ChatGPT account may be able to see its Sound history.

## Generate and download a clip

Set `CPA_BASE_URL` to the proxy URL including `/v1` and `CPA_CLIENT_KEY` to your proxy client key. This example needs curl and jq. **Run the POST once per clip.** Each submission can consume account quota, even if the client disconnects before receiving the result.

```sh
curl --fail-with-body --silent --show-error \
  -H "Authorization: Bearer ${CPA_CLIENT_KEY:?}" \
  -H 'Content-Type: application/json' \
  -d '{"model":"codex-sound","prompt":"Quiet rain falling on a wooden roof","seconds":5}' \
  "${CPA_BASE_URL:?}/audio/generations" > sound-job.json
cat sound-job.json
```

The initial request waits for the upstream tool to respond. A completed clip returns HTTP 200 with `status: "completed"` and a relative `content_url`. HTTP 202 means the job is pending. Both responses include an opaque `id` and a `Location` header for the status route.

Use the same client key to check the job. While it returns HTTP 202, wait at least the number of seconds in `Retry-After` before checking again.

```sh
id=$(jq -er '.id' sound-job.json)
curl --fail-with-body --silent --show-error \
  -H "Authorization: Bearer ${CPA_CLIENT_KEY:?}" \
  "${CPA_BASE_URL:?}/audio/generations/${id:?}"
```

Once the job is complete, download the WAV.

```sh
curl --fail --silent --show-error --remove-on-error \
  -H "Authorization: Bearer ${CPA_CLIENT_KEY:?}" \
  "${CPA_BASE_URL:?}/audio/generations/${id:?}/content" -o rain.wav
```

## Request and result limits

| Field | Accepted value |
| --- | --- |
| `model` | `codex-sound` or a configured credential prefix such as `team/codex-sound` |
| `prompt` | Required nonblank description, up to 4,000 characters |
| `seconds` | Required number from 0.1 to 180 in 0.1-second steps |
| `seed` | Optional integer from 0 to 9007199254740991 |

The request body is limited to 64 KiB. Prefix requirements and Codex model exclusions apply. The model name is specific to these routes and stays out of the chat model list. Existing speech and Realtime routes are unchanged.

Each job belongs to its authenticated caller, credential and ChatGPT account. The proxy keeps job metadata and temporary download links in memory. IDs expire after one hour and stop working on restart. Route all requests for a job to the same instance. Each instance allows 1,024 jobs, up to 64 per caller, including in-flight submissions.

The content route returns `audio/wav` for completed jobs, or HTTP 202 with JSON if still pending. WAV downloads are limited to 116,000,000 bytes. The proxy keeps upstream task IDs, signed URLs and continuation data private. It does not expose account history or accept arbitrary tool calls or URLs.

If a POST fails after submission, the proxy never repeats it on another account. Check an existing job with GET. If you did not receive a job ID, check the selected account's Sound history before submitting again. Requests denied by workspace policy or content moderation stop without retrying the prompt.

## Payload configuration

Rules run once on each tool's final arguments with model and protocol `codex-sound` and source protocol `openai`. Generation uses `caption.description`, `seconds` and optional `seed`. Limit generation overrides to requests where `caption.description` exists so they do not add fields to result lookups. Removing required arguments or changing the bound lookup `task_id` rejects the request.

```yaml
requests:
  payload:
    override:
      - models:
          - name: codex-sound
            protocol: codex-sound
            exist: ["caption.description"]
        params:
          seconds: 5
```
