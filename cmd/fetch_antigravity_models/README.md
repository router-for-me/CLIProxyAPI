# Export an Antigravity model catalog

Run from the repository root:

```sh
go run ./cmd/fetch_antigravity_models --config config.yaml --auth-id antigravity-user@example.com.json --output antigravity_models.json
```

`--auth-id` is required. When migrating an older invocation that auto-selected an account, add `--auth-id <filename.json>` using the actual filename in the configured auth directory (`--auths-dir` can override the directory). If the access token has expired, sign in again through the normal OAuth flow. This command does not refresh or rotate credentials and does not overwrite its output on an upstream failure.

The default and currently supported export protocol is `v1internal`. `--mode v1alpha` fails without a separately verified single-scope AICode bearer; this exporter does not mint one or reuse the ordinary access token. A stored scope flag is not proof of a narrow bearer. The command uses fixed SDK discovery endpoints and the administrator's configured proxy. It ignores endpoint and proxy URLs in credential metadata and does not retry against another region, credential, or API protocol. Output contains only models described by the upstream catalog after exclusions; it does not invent missing limits or models.
