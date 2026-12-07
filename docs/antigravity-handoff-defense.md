# Antigravity handoff defense notes

## Spec 00A T1-9: Cortex `StopReason`

Spec 00A T1-9 and Spec 06 Wave 305 (`0x14398ace0`) describe a Cortex client-side retry decision on an internal `StopReason` value. They do not identify a field, tag, or enum descriptor for that value on the Antigravity HTTP/JSON or SSE response paths. The handoff protocol definitions instead name `Candidate.finish_reason` (`finishReason` in JSON): `aicode_v1main_prediction_service.proto` defines enum value 11 as `IMAGE_PROHIBITED_CONTENT`, while `aiplatform_master_content.proto` defines it as `IMAGE_SAFETY`. Neither establishes a mapping to the Cortex field. Devin's `StopReason` belongs to its separate wire protocol.

No new retry or rotation rule is registered for `0xb`. Existing structured policy handling and `FinishReason` decoding stay in place, and the local unary/stream mocks keep matching words and numbers in ordinary user text on the data path. A dedicated terminal stop requires a trusted schema or wire fixture that identifies the exact provider, field, and enum.

## Antigravity sign-in and catalog compatibility

Ordinary SDK/CLI sign-in refreshes the credential in its existing backend and keeps its ID and operator policy. An email or legacy filename identifies a possible match, not proof of ownership. An unbound candidate can be reused only if its existing access token returns the same verified Google OAuth2 v2 userinfo ID. If verification is unavailable or multiple candidate files exist, use the explicit credential-recovery workflow: resolve duplicates, verify account ownership out of band, and target the existing credential instead of creating another enabled record. Ordinary sign-in does not refresh a legacy token solely to verify ownership.

Cold-start catalogs that name non-static models are treated as due for immediate re-probe; ID-only data does not defer descriptor discovery for the normal TTL. Model descriptors are not invented, so a failed or unavailable upstream probe can still temporarily leave those models unavailable.

## Spec 07 M-01: AICode OAuth isolation

The SDK catalog probe and the inference executor retain separate bearer caches, singleflight groups, and transport policies. The existing `AntigravityAICodeCacheKey` binds credential identity, grant material, and `RegistrationEpoch`; it does not establish equality of effective egress route or active broad-token generation. The SDK probe uses its catalog proxy configuration; the executor can also use injected/decorated transports and can delegate token acquisition to Home, where sanitized credentials are bound through a stamped grant or observed bearer digest. The existing scope-cooldown coordination is not evidence that bearers can be shared across these modes.

Only pure validation of the local token response and bounded expiry calculation are shared. Invalid, ambiguous or multi-scope responses do not yield a bearer. The SDK probe also refuses a token whose lifetime was consumed by the exchange. No shared bearer entries, cross-route reuse, new retries, transport changes, or Home protocol changes were introduced. The existing separate caches and exchanges remain; this change does not certify or modify their internal routing boundaries.
