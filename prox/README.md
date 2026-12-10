# prox fork

This fork is upstream CLIProxyAPI plus:

- Usage-limit 429s report when the first credential in the pool recovers, so T3 Code resumes on time (PR #1).
- `prox-ui/`: the prox management panel, built as `management.html`.
- A `kiro` provider (`--kiro-login`) so Claude Code and other clients can use Kiro subscription models.
- A Model Limits page that pools the subscription limits of every account that can serve one model, for example Claude Opus 5.5 through Kiro, Claude Code, and Devin. Kiro's monthly credits also show on the Quota page.
- Account priority tiers (preference, normal, reserve), set in the Auth Files edit dialog. Requests use the highest tier with an available account.

![Model Limits](screenshots/model-limits.png)

## Staying current

`.github/workflows/prox-sync.yml` runs every 12 hours, or from the Actions tab. It merges the newest upstream release into `main`, refreshes the panel's data layer from the upstream Management Center, and builds and tests both. If all of that passes, it tags `<upstream-tag>-prox.<n>`. The tag starts `release.yaml`, which builds the binaries. A conflict or a failure stops the run before anything is pushed, and the run summary lists what broke.

To ship one of our own changes without waiting for upstream, merge it into `main`, then run the workflow with **release** checked.

The workflow needs the repository secret `SYNC_TOKEN`: a fine-grained token for this repository with Contents and Workflows set to read and write.

## Installing on a host

`prox/update.sh` installs the latest release over `~/cliproxyapi/cli-proxy-api`. It verifies the checksum, restarts `cliproxyapi.service`, and rolls back if the service does not answer. The timer runs it every hour:

```bash
cp prox/update.sh ~/cliproxyapi/update.sh
cp prox/cliproxyapi-update.{service,timer} ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now cliproxyapi-update.timer
```

To use the prox panel, set `management.panel-github-repository` to this repository. The server then downloads `management.html` from these releases.
