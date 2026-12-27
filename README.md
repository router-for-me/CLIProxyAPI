# cpa-translator

A slim, MIT-licensed Go protocol translator module forked from [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) for [GemMux](https://github.com/GemMux/GemMux).

## Scope

Retains **only** the Google (`Gemini` & `Interactions`) upstream translator pairs:

- `Claude Messages <-> Gemini / Interactions`
- `OpenAI Chat Completions <-> Gemini / Interactions`
- `OpenAI Responses <-> Gemini / Interactions`
- `Interactions <-> Gemini`

Removes unrelated upstream providers (`antigravity`, `codex`, `claude-upstream`, `openai-upstream`) and server/WebRTC/TUI/storage runtime packages, exposing `builtin.SetExternalPreviousResponseResolver` so gateways can plug in durable state stores.

## License

MIT (see [LICENSE](LICENSE)).
