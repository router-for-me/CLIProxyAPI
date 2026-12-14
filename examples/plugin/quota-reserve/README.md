# Quota reserve

This Go example combines `usage.handle` and `request.intercept_after`. It
reserves part of each Claude or Codex credential's allowance for selected
callers. It does not replace the scheduler, poll providers, or change
credential cooldowns.

| Remaining in the most constrained observed window | Ordinary callers | Priority callers |
| --- | --- | --- |
| Above 40% | Normal routing | Normal routing |
| Above 20% through 40% | One new request per 10 seconds per credential, shared across callers | Normal routing |
| 20% or less | Skip that credential | Normal routing |

The host can try another eligible credential. If none is left, the plugin
returns HTTP 429. `Retry-After` describes the rejected credential, not the
whole pool. Provider limits still apply to priority callers.

## Try it on a standalone server

Build inside the example's Go module with CGO enabled. Use a host that
supports credential-scoped termination and caller scopes (tested with
v8.1.14). From the repository root:

```sh
cd examples/plugin/quota-reserve/go
go test -race ./...
dir="../../../../plugins/$(go env GOOS)/$(go env GOARCH)"
mkdir -p "$dir"
go build -buildmode=c-shared -o "$dir/quota-reserve.so" .
```

On macOS use `.dylib` instead of `.so`. The filename determines the plugin ID.

For native client keys, compute each priority caller's opaque
[`session.CallerScope`](../../../sdk/cliproxy/session/identity.go) locally.
The prompt hides the key. Do not put raw keys in plugin settings.

```sh
python3 - <<'PYTHON'
import getpass, hashlib
key = getpass.getpass("Client key: ").strip()
if key:
    print(hashlib.sha256(b"cli-proxy-api:caller-scope:v1\x00" + key.encode()).hexdigest())
PYTHON
```

Merge these settings into the existing configuration. Replace the placeholder
with the printed digest. Other callers, including missing scopes, get no exemption.

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    quota-reserve:
      enabled: true
      priority_scopes:
        - "<64 lowercase hex characters>"
      reserve_percent: 20
      throttle_percent: 40
```

Use `1 <= reserve_percent <= throttle_percent <= 100`. Set both thresholds
equal to disable the intermediate throttle. Disable the plugin to remove the
policy. The plugin does not grant access or management permissions.

## Limits

This is **best-effort admission**, not a spending cap. The example uses
Claude's 5-hour and 7-day utilization headers and Codex's primary and
secondary used percentages. It ignores model-specific windows. A relative
Codex reset is estimated from request completion. For each window it retains
the highest usage for the same reset time until expiry or a newer window.

State is in memory, local to one process. Without a usable observation or
credential index, after a restart, or once the window expires, normal routing
resumes. Delayed callbacks, concurrent requests, and other users of the same
upstream account can overshoot the reserve. Existing streams are not interrupted.
