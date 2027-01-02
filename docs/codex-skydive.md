# Skydive signaling with Codex OAuth

Skydive is ChatGPT's realtime computer-use agent. The client streams its screen as WebRTC video and gets `computer.*` commands back on a DataChannel. CPA forwards the request that starts a session, using a Codex OAuth credential picked by the scheduler. The endpoint is not a public API and can change without notice.

## Routes

- `POST /v1/skydive`
- `POST /realtime/sd`, the path Skydive itself uses, for clients where only the host can be changed

Both need a CPA client key and forward to `https://chatgpt.com/realtime/sd`. The body is passed through unchanged:

```json
{
  "session": {"type": "skydive", "computer": {"platform": "macos"}, "context": "..."},
  "transport": {"type": "webrtc", "dcid": 0, "sdp": "<offer>"}
}
```

The response is Skydive's own, errors included:

```json
{"session": {"id": "..."}, "transport": {"type": "webrtc", "sdp": "<answer>"}}
```

## Notes

- Only the offer/answer request goes through CPA. Video, audio and the DataChannel connect directly from the client to the media servers in the SDP answer, so `codex.live-media-relay` does not apply.
- API-key credentials are never used, only Codex OAuth.
- CPA sets `Authorization` and `ChatGPT-Account-Id`. It also sends the Skydive desktop client's `User-Agent` and `OAI-Client-Version`, unless the client already identifies itself as Skydive.
- Sessions use the same ChatGPT plan allowance as Codex.

## Regions

Skydive answers HTTP 403 `forbidden` when a session is started from a region it does not serve. That request leaves from CPA, so run CPA where Skydive is available or set a global or per-credential `proxy-url` with an exit there. The media connection is not checked, so the client can stay where it is.
