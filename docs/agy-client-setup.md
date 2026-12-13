# Pointing the Antigravity CLI (agy) at this proxy

agy can send model requests to CLIProxyAPI instead of a Google account by
using its Gemini API key mode. The proxy serves the Gemini API under
`/v1beta`, so it works as agy's "Gemini-compatible endpoint".

## agy in a terminal

1. In `~/.gemini/antigravity-cli/settings.json`, set:

   ```json
   {
     "modelProvider": "gemini",
     "model": "Gemini 4 Neon (High)"
   }
   ```

2. Export the proxy's address and one of its `access.api-keys`:

   ```bash
   export GOOGLE_GEMINI_BASE_URL="http://127.0.0.1:8317"
   export GEMINI_API_KEY="<proxy api key>"
   ```

3. Check with `agy login --status`. It should print
   `Signed in via Gemini API key (GEMINI_API_KEY)`.

agy reads the key only from the `GEMINI_API_KEY` environment variable, not
from `.env` files. Its default model, `gemini-3.1-pro-preview`, isn't served
by the proxy and fails with `unknown provider for model`. Use a name from
`agy models`, such as `gemini-4-neon-high`.

## agy inside T3 Code

The terminal setup above doesn't reach T3 Code. T3 runs agy over ACP with
its own `GEMINI_HOME` under `~/.t3/userdata/providers/antigravity/<hash>/`.
That home keeps its own Google sign-in, and T3 rewrites its `settings.json`
each time it starts agy, so editing it has no effect.

Configure it from T3's Antigravity provider settings instead (or from the
matching keys in `~/.t3/userdata/settings.json`):

- **Sign-in method** (`config.authMethod`): `Gemini API key`
  (`gemini-api-key`).
- **API key** (`config.apiKey`): the proxy API key. T3 moves it into its
  secret store.
- **Environment variable**: `GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:8317`.

T3 removes `GEMINI_API_KEY` from the provider's environment variables and
sets it only from `config.apiKey`, so the key has to go there. Other variables,
such as `GOOGLE_GEMINI_BASE_URL`, are passed through.

If an agy session in T3 fails with "Individual quota reached", it is still
using the Google sign-in and not the proxy. Check the sign-in method first.
