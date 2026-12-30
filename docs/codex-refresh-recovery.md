# Codex refresh recovery

A lost refresh response does not establish whether the provider consumed the refresh token. CLIProxyAPI records a claim **before** sending a Codex or local SIWC refresh request. Failures proven to occur before any request bytes can be written (request creation, DNS resolution, TCP/proxy dial, HTTP proxy `CONNECT`, and origin TLS handshake prior to connection handoff) release the pending claim so the grant can be retried later; on macOS, maintenance wakes lacking interactive power capabilities also defer renewal before claiming. Ambiguous post-connection transport failures, unreadable or invalid successful responses, and HTTP responses without a qualified no-effect contract keep the claim and stop replay. A 429 or 5xx status alone is not such a contract. Redirects cannot replay refresh POSTs.

## Recovery

- An unresolved outcome is reported as `refresh_outcome_unknown`, with its failure stage. An unexpired access token remains usable; the refresh grant requires recovery.
- Scheduled and forced refreshes cannot resubmit a claimed grant. There is no lease expiry or time-based reset.
- A successful owner saves a receipt before returning its new credentials. Late callers reuse unexpired receipts and follow subsequent recorded rotations rather than resubmitting old tokens. An expired receipt requires recovery, including when a successful response returned the same refresh token; it is never reported as successful renewal.
- Adopt credentials from the successful refresh owner, or sign in again to obtain a **new** grant. Re-importing the same token, deleting an auth record, or restarting the server is not recovery.
- If a process stops between recording its claim and saving its result, the outcome remains uncertain. A failed journal write also fails closed; do not delete the claim to retry.

## Persistence and deployment

The journal must accompany credentials across backups, migrations, and restores:

| Credential storage | Authoritative journal |
| --- | --- |
| Files | `.codex-refresh/` under the auth directory |
| PostgreSQL | `<auth-table>_refresh_journal` in the configured schema |
| Git | Immutable `refs/tags/cliproxy-refresh/` references in the same remote |
| S3-compatible storage | `codex-refresh/` under the configured object prefix |

Receipts contain credentials. Protect them with the same access controls as auth files. Do not publish the Git repository, bucket, database, or journal directory. Claims and receipts are retained rather than expiring automatically. Revoke the associated grants before administratively removing their journal history. Restoring older credentials without their complete journal history is unsafe.

On Unix, file claims synchronize their canonical directory ancestry within the auth directory's filesystem before an exchange, stopping at filesystem mount boundaries above the auth directory. The claim, journal, and auth directories must always be opened and synced directly; on Linux, when an ancestor above the auth directory on the same filesystem denies directory open permission, the journal falls back to `syncfs(2)` through the last opened directory after verifying the denied ancestor and the opened directory descriptor share the same filesystem. Windows preserves claims across process restarts but does not support directory fsync, so this is not a power-loss durability guarantee.

PostgreSQL initializes the journal before refresh workers start, using a transaction-scoped advisory lock to coordinate concurrent initialization. It requires permission to create the journal table and acquire that lock. Git requires permission to create the journal tags; all journal pushes are non-force. S3 backends must implement atomic `If-None-Match: *` writes. A capability check rejects backends that ignore that condition. Storage failure never falls back to refreshing against a local mirror.

All processes sharing credentials must use the same authoritative journal and this safety protocol. Older deployments or external clients refreshing the same grant cannot be coordinated by a journal they do not participate in.

Direct SDK users can attach a `codex.RefreshJournal` using `WithRefreshJournal` or `SetRefreshJournal`. Without a configured auth directory or explicit journal, protection is process-local only; a caller persisting credentials across restarts must also provide a durable journal.

CLIProxyAPIHome owns its separate outer-token refresh implementation. These changes cover refreshes performed in this repository (including local SIWC refreshes in Home mode); the Home service requires its own corresponding update.

## Claude

Claude OAuth refreshes use the same journal, in the same locations listed above; the `codex` in those names is historical. Claude entries use their own key space, derived from both the refresh token and the access token, so they never collide with Codex entries and a response that omits `refresh_token` still advances to a new entry.

Claude follows the Codex protocol with these differences:

- A failure inside the OAuth TLS dialer (TCP or proxy dial, ClientHello preparation, or the TLS handshake) releases the claim, because no request bytes are written before the dialer returns. Transport failures after that, unreadable or invalid successful responses, redirects and 5xx responses keep the claim and are not retried in process.
- A 429 response releases the claim and blocks the refresh token until `Retry-After`, matching the native client, which sends the same token again after the delay. Other 4xx responses are recorded with only the status and an allowlisted OAuth error code, never response text; `invalid_grant` keeps its retry backoff and an expired refresh token still requires sign-in.
- A receipt whose access token has expired is not a dead end. Its refresh token was never used, so a late caller claims that grant and sends it. This lets an instance that was idle through another instance's rotation recover without sign-in, because PostgreSQL and S3 instances only read the shared credentials at start-up.
- While another instance holds the claim and the local access token is still valid, the refresh is deferred and rechecked; the late instance adopts the receipt once it is written. After the access token expires, a pending claim is reported as `refresh_outcome_unknown` while remaining eligible for journal receipt rechecks without resending the claimed grant.

An instance that has not seen another instance's rotation still holds the older tokens until its next refresh adopts the receipt. Its other writes (a request result, a metadata entry, filling in account details) are conditional: each instance remembers the refresh and access tokens it last loaded, saved or adopted, and a save that changes neither is applied only while the store still holds both. The access token is part of the comparison because a refresh response that omits `refresh_token` keeps the refresh token and changes only the access token. Otherwise the save is skipped, logged at debug level, and the newer stored credential is kept. A save carrying a new refresh or access token is written unconditionally, since the journal already orders refreshes. Each token is read from `refresh_token` and `access_token`, falling back to the legacy `refreshToken` and `accessToken` keys when the snake_case value is missing or empty.

| Credential storage | How a save is made conditional |
| --- | --- |
| Files | The existing file is read before it is replaced. The read and the write are separate steps, so a rotation written by another process between them can still be replaced. |
| PostgreSQL | `UPDATE ... WHERE` the stored `refresh_token` and `access_token` equal the expected ones, or an insert when no row exists. |
| Git | The pulled file is compared before committing; the non-force push rejects later concurrent pushes. |
| S3-compatible storage | `GET`, then `PUT` with `If-Match` on the ETag, or `If-None-Match: *` when absent; 412 means the write is skipped. A backend that ignores `If-Match` falls back to last-writer-wins between the read and the write. When `OBJECTSTORE_ALLOW_UNCONDITIONAL=true` is set (single-instance mode using the local file journal), credential saves use unconditional `PUT` requests. |

A save that adopts a receipt carries a new refresh token and is therefore unconditional. If another instance rotates past that receipt before the adopting save reaches the store, the adopting save can replace the newer stored credential; the journal stops a grant from being sent twice but does not order these saves.

Direct SDK users can attach the journal to `claude.ClaudeAuth` with `SetRefreshJournal` or through the context with `codex.WithRefreshJournal`, and must pass the credential's access token to `RefreshTokensForCredential` so every instance computes the same key.
