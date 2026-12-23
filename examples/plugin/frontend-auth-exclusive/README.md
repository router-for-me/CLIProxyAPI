# Frontend Auth Exclusive Plugin Example

The default build exports both native ABI 1 and 2. New hosts select binary metadata and raw segments. Use `MODE=v2` only after upgrading all hosts. Build from `examples/plugin`; see the [build guide](../README.md).

This example registers a frontend auth provider with `frontend_auth_provider_exclusive: true`.

When enabled and selected, this provider becomes the only request authentication provider. Built-in config API keys and other frontend auth providers do not authenticate requests while this provider is active.

The example accepts requests that include:

```http
X-Example-Frontend-Auth: exclusive
```

Build:

```bash
cd examples/plugin/frontend-auth-exclusive/go
go build -buildmode=c-shared -o /tmp/cliproxy-frontend-auth-exclusive.dylib .
```

