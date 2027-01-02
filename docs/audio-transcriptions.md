# Audio transcriptions

Send a non-streaming multipart request to `POST /v1/audio/transcriptions` with an audio file and a configured model ID or alias.

```sh
curl http://localhost:8317/v1/audio/transcriptions \
  -H "Authorization: Bearer $API_KEY" \
  -F model=mimo-v2.5-asr \
  -F file=@recording.wav \
  -F language=en \
  -F response_format=json
```

The proxy accepts WAV, MP3, MP4, MPEG, MPGA, M4A, WebM, Ogg and FLAC. The file limit is 25 MiB and the multipart request limit is 26 MiB. A smaller configured request limit still applies.

OpenAI-compatible providers receive the multipart upload at their native `/audio/transcriptions` endpoint. A 404, 405 or 501 triggers one Chat Completions request with `input_audio` on the same credential. Other executors use the chat path directly. Choose a model that supports the audio format you upload. The proxy does not transcode audio.

| Parameter | Native | Chat |
| --- | --- | --- |
| `response_format` | `json` (default), `text`, `verbose_json`, `srt`, `vtt` as supported upstream | `json` (default) or `text` |
| `language`, `prompt` | Forwarded as form fields | Included as transcription hints |
| `temperature` | 0 to 1 | 0 to 1 |
| `timestamp_granularities[]` | Repeat for `word` and `segment` with `verbose_json` | Unsupported |

Chat returns `{"text":"..."}` or plain text. Requests for timestamps, subtitles or verbose JSON on the chat path return HTTP 400. The proxy does not synthesize timings.
