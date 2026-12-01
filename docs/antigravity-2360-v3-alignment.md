# Antigravity 2.36.0 v3 handoff: alignment and integration gate

The starting CPA `dev` was `bdf40d521`, not the bundle's `f5d017af`. The integration baseline `3d444a02b` also includes seven local commits made outside this change. Home started at `232face`. Neither live upstream interoperability nor parity with a proprietary client is assumed.

## Reproducible static measurement

Run the unmodified `tools/audit-cliproxyapi-dev.py` from the **v3 bundle** with `python3`, the path to the checkout to inspect, and `--batch all --open-only`. The bundle itself is a local input, not part of the candidate commit.

| CPA tree | Baseline | A | B | C | Audit 07 checks | Post-f5 checks | Total DONE |
|---|---:|---:|---:|---:|---:|---:|---:|
| Initial `dev`, `bdf40d521` | 7/7 | 6/6 | 5/6 | 7/7 | 8/9 | 0/10 | **33/45 (73.3%)** |
| Integration baseline, `3d444a02b` | 7/7 | 6/6 | 5/6 | 7/7 | 8/9 | 0/10 | **33/45 (73.3%)** |
| Candidate | 7/7 | 6/6 | 4/6 | 7/7 | 7/9 | 5/10 | **36/45 (80.0%)** |

The denominator is 45 text checks, not 45 integration tests. The checker looks for implementations in named files/functions, does not follow calls, does not inspect Home, and does not cover the entire optional Spec 07 backlog. Its DONE for one subcondition does not certify the others. The whole bundle has no defensible single behavioral percentage.

## Source and regression cross-check

| ID | What the candidate actually implements or excludes |
|---|---|
| B-T0-4 | A region or permission denial is not permission to change account or backend. No denial-triggered fallback was added; intentionally not literal parity. |
| B-T0-6a | `internal/auth/antigravity/aicode_oauth_token.go` validates a single exact grant. A denied scope and a malformed successful grant are separate outcomes in CPA and Home. The exchange delegates to the parser the checker does not follow. |
| AUD-C1 / C3 | Same-caller explicit sessions prefer the latest verified binding across models; caller-scoped release is preserved. Ownership lookups use `owners.Get` to promote active LRU entries. See `sdk/cliproxy/auth/session_ownership_regression_test.go` and `internal/cache/antigravity_signature_ownership_test.go`. |
| V2-F5-1 | Native enum numbers 7–10 are accepted for an explicitly identified native AICode SDK producer only. A compatible HTTP request does not reliably identify which enum descriptor was used. The same numeric values are not reinterpreted on Vertex inputs. **Partial by input surface.** |
| V2-F5-2 | CPA and Home accept bounded, well-formed new `MODEL_*` values in enabled catalog experiences, not arbitrary strings or `MODEL_UNSPECIFIED`. An authoritative empty result clears stale tiered IDs. A syntactically valid name does not grant access. See `sdk/auth/antigravity_models.go` and Home `internal/home/antigravity_model_probe.go`. |
| V2-F5-3 | Maintained SDK login records verified `paid_tier` and clears stale paid tier on downgrade. The named `/v0/management` OAuth flow is frozen under repository policy. **Original item not complete.** |
| V2-F5-4 | Primary and mirror LCP generations are independent. Known Home routes use verified provider identity; unknown routes use caller isolation instead of inferring provider from a model string. Not equivalent to unconditional cross-model reuse. |
| V2-F5-5 | Local ownership expires. Home conflicts adopt the authoritative owner; active renewal compares the owner atomically; cancellation, expired proof, and KV failure cannot authorize replay. See the TTL, CAS, conflict, and cancellation tests in `internal/cache`. |
| V2-F5-6 | Unary continuation recognizes `finish_reason`. Explicit continuation budget exhaustion may yield `MAX_TOKENS`; an upstream denial remains an error. Token lifetimes use wall-clock deadlines; malformed grants do not start a scope cooldown. Home RESP has separate wire outcomes for invalid grants and policy denial. |
| V2-W2-1 / W2-2 | Local project placeholders are rejected in CPA and Home. `required` is deduplicated on schema nodes, not example/argument data; later payload rules still win. Non-stream aggregation preserves literal HTML-significant characters. See `antigravity_protocol_data_test.go` and `gemini_schema_required_test.go`. |
| V2-W2-3 | Typed AICode-domain details have priority without suppressing other terminal reasons. Legacy denial evidence can stop the request without proving a typed credential classification. A cached bare 403 returns a denial, not an alternate route. |
| V2-W2-4 | Wall-clock expiry is implemented. Neither current tree has a separately authorized `listExperiments` source. Merely reading the flag, masking unrelated flags, or issuing extra requests does not implement a source switch. **Source handoff not implemented.** |
| #8619 | A public compaction summary can carry inert function declarations. It cannot execute tools or expose private replay state; unsafe or ambiguous final overrides are rejected rather than rewritten after payload configuration. |

The v3 checker and historical v2 audit were not edited. No translator, legacy management endpoint, or static model list was changed to inflate the score. Optional ideas and live-provider tests are not included in the acceptance claim.

## Verification and merge disposition

Both service binaries built; the temporary `test-output` files were removed. CPA also built with `GOOS=solaris GOARCH=amd64 CGO_ENABLED=0 go build ./...`. A targeted `go test -race -count=1` selection passed in seven CPA packages: `internal/auth/antigravity`, `internal/cache`, `internal/runtime/executor`, its `helps` package, `internal/util`, `sdk/auth`, and `sdk/cliproxy/auth`. Home's final isolated `go test -p 4 -timeout=230s -count=1 ./...` passed. An earlier, more concurrent Home run hit package timeouts. No production binary was started. All test networking was restricted to loopback/local sockets.

**CPA full-suite gate: failed.** The integration baseline `3d444a02b` reported 46 distinct failing top-level `(package, test)` pairs. The final candidate reported 59 across seven failing packages: 43 also reported on that baseline and 16 observed only on the candidate. This is an observed difference, not a claim that all 16 were caused by one patch. In addition, `sdk/api/handlers/openai` timed out in `TestIssue6332ReasoningReplayTwoTurns/held_open`; tests after a package timeout are not certified. The baseline and candidate ran with different package deadlines (210 s and 85 s), so the timeout is not a same-deadline performance comparison.

Candidate-only failures group into:

- Provider/refusal propagation: `TestAntigravityExecutorHTTP500Embedded403TOSPayloadEndToEndFileTokenStore`; three probe/scope-cooldown and token-200 RPC contract tests in `sdk/cliproxy`.
- Credential and Home dispatch: `TestAntigravityHomeRefreshRejectsConcurrentlyReplacedManagerSnapshot`, `TestAntigravityHttpRequest_SetsHostAndCustomAuthHeaders`, `TestIssue7749HomeExecutionRefreshDoesNotUseSameIDLocalAuth`.
- Session and replay: executor Home LCP / forced-failover tests, four explicit session/alias tests, two Home keepalive/cross-account LCP tests, and `TestIssue6332Review7LifecycleNextTurn`. Some expectations conflict with enforcing credential ownership; others still need reconciliation. They are not passes.

Both candidates are retained in separate worktrees, one task commit per repository. The CPA candidate includes the pre-existing local commits on top of the fetched `origin/dev`. **Do not fast-forward either local `dev` as a completed pair on the basis of this report.** No push was requested or performed.
