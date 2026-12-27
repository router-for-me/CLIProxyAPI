# Quota reserve

This example uses `usage.handle` to observe each credential's Claude (5h/7d)
or Codex (primary/secondary) windows. In `request.intercept_after`, the most
constrained active window determines which callers can use the credential:

| Remaining (defaults) | Ordinary callers |
| --- | --- |
| Above 40% | Normal routing |
| Above 20% through 40% | One request per 10 seconds, shared per credential |
| 20% or less | Skip this credential |

Priority callers always use normal routing. Provider limits still apply.
The host can try another credential without changing global cooldowns.
If none is available, HTTP 429 reports the last rejected credential's retry delay.

Codex duplex turns can share a request ID. The hook cannot reliably distinguish
a new turn from a retry, so each streaming Codex attempt counts separately.
This can also throttle a retry on the same credential, including over HTTP.

## Setup

Build with CGO from the repository root (use `.dylib` on macOS). Tested on v8.1.14.

```sh
cd examples/plugin/quota-reserve/go
go test -race ./...
dir="../../../../plugins/$(go env GOOS)/$(go env GOARCH)"
mkdir -p "$dir"
go build -buildmode=c-shared -o "$dir/quota-reserve.so" .
```

For each priority client key, calculate its [caller scope](../../../sdk/cliproxy/session/identity.go)
locally. Put only the digest in the plugin configuration.

```sh
python3 - <<'PYTHON'
import getpass, hashlib
key = getpass.getpass("Client key: ").strip()
if key:
    print(hashlib.sha256(b"cli-proxy-api:caller-scope:v1\x00" + key.encode()).hexdigest())
PYTHON
```

```yaml
plugins:
  enabled: true
  configs:
    quota-reserve:
      enabled: true
      priority_scopes: ["<64 lowercase hex characters>"]
      reserve_percent: 20
      throttle_percent: 40
```

Use `1 <= reserve_percent <= throttle_percent <= 100`. Equal thresholds disable throttling.

**This is not a hard cap.** Each process remembers peak usage per window until
reset. For relative Codex resets, the plugin adds the reported delay to both
request start and completion. Overlapping reset ranges share a peak. A later,
non-overlapping range starts a new window. Missing observations,
expired windows and restarts allow normal routing. Concurrent requests and delayed
updates can exceed the reserve. Existing streams continue; model-specific limits
are not tracked.
