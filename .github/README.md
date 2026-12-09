# prox

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) fork inspired by Theo's prox.

![Quota Management](../prox/screenshots/quota-dark.png)

![Per-account view](../prox/screenshots/quota-accounts.png)

<sub>Screenshots use simulated accounts. Regenerate them with `bun run screenshots` in `prox-ui/`.</sub>

## Changes from upstream

- **New management panel** (`prox-ui/`). Quota is shown as a pool per provider: what's left, what was recorded, a projection with every reset, the burn rate, and when the pool or the first account runs dry. Only Quota Management is finished. The other pages are in progress.
- **Correct usage-limit resets.** When every account is out of quota, the 429 reports the reset of the account that recovers first. Codex and Claude Code clients, such as T3 Code, then wait and resume on time instead of failing or waiting for the wrong account.

## Staying in sync

A GitHub Action merges every new upstream release. If it merges cleanly and the build and tests pass, a `<version>-prox.N` release is published automatically. Hosts update themselves with [`prox/update.sh`](../prox/README.md).

Upstream documentation: [README.md](../README.md).
