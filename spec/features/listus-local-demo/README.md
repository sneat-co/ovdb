---
format: https://specscore.org/feature-specification
status: Implementing
---

# Feature: Listus local database demo

> [SpecsCore.**Studio**](https://specscore.studio): | [Explore](https://specscore.studio/app/github.com/sneat-co/ovdb/spec/features/listus-local-demo?op=explore) | [Edit](https://specscore.studio/app/github.com/sneat-co/ovdb/spec/features/listus-local-demo?op=edit) | [Ask question](https://specscore.studio/app/github.com/sneat-co/ovdb/spec/features/listus-local-demo?op=ask) | [Request change](https://specscore.studio/app/github.com/sneat-co/ovdb/spec/features/listus-local-demo?op=request-change) |
**Status:** Implementing
**Source Ideas:** —

## Summary

Run a local file-backed Listus demo through an expiring authenticated Cloudflare tunnel.

## Problem

A person should experience user-owned data through a relatable to-do/shopping
app without configuring a public IP address, router, or Cloudflare account.

## Behavior

### Approved journey

1. Run `ovdb demo serve --app listus`. Clone the public
   `openvaultdb/demo-sneat-space` seed into `~/ovdb/sneat/demo-space/` only when
   absent. Existing local edits are never reset, overwritten, or auto-pushed.
   Good result: a readable inGitDB database and a loopback-only OVDB server.
2. Authenticate through the existing device login when needed and authorize
   demo-session creation. Reuse one dedicated demo Space per user, linked from
   their existing profile; replace only its active connection on later runs.
   Good result: the same logical registration appears in the cloud catalogue.
3. Establish an outbound managed Cloudflare tunnel and open the real Listus app
   with a non-secret Space identifier. Sign in as the owner if required.
   Good result: the existing list UI shows To do and To buy lists, with no local
   IP address or credential in the browser URL.
4. Tick `Tick me`, then read `Check changes in ~/ovdb/sneat/demo-space/`.
   Good result: the file changes on disk, Listus reflects the change, and it
   survives browser refresh and restarting the command. Adding and editing
   demo list items uses the same local database, not Firestore list records.
5. With no further user action, the session ends after at most one hour.
   Good result: cloud requests are refused, the CLI stops its child connector
   and listener, Listus shows an expired/offline state, and local files remain.
   Ctrl-C ends it early. A crash does not extend cloud access. A later command
   creates a new session without replacing the logical Space or saved data.

### Security and ownership

- `sneat-co/ovdb/backend` owns authentication, profile/Space registration and
  tunnel provisioning. `sneat-go` only wires and configures it. Public Go DTOs
  and clients live in `openvaultdb/openvaultdb-go`; the public CLI must build
  without private dependencies. Listus consumes its existing contract facade.
- Cloudflare Workers proxy database traffic directly to the tunnel; Cloud Run
  handles control operations only. KV holds transient session routing state,
  not user profiles or list data. Keep only immutable `expiresAt`, not a
  redundant start timestamp. It is set by a trusted server, never by the CLI.
- A unique session ID binds owner, Space, database, route and expiry. Every
  request rejects missing/expired state, regardless of KV TTL cleanup. KV's
  roughly-minute propagation delay for early revocation/replacement is accepted;
  it is not advertised as a guaranteed 60-second maximum. Reconnects and token
  refresh do not extend a session. Control-plane admission remains transactional.
- Never distribute Cloudflare account API credentials. Deliver the individual
  connector token over authenticated HTTPS and use `cloudflared --token-file`
  with owner-only temporary-file permissions; scrub output and remove it on exit.
- Browser requests use the existing Firebase identity, verified at the edge and
  checked against the session owner. The browser receives no connector token.
  Do not forward Firebase/device tokens to the local origin. A separate expiring
  database-scoped credential authorizes only the mounted demo database.
- Every origin hostname must have an edge authorization/expiry guard; knowing
  the hostname must not bypass the main proxy. No arbitrary destination URLs,
  generic TCP relay, redirects, cookies, HTML hosting, or unbounded response bodies.
- Stop, failed provisioning, expiry and replacement have idempotent cleanup.
  Expiry is enforced on requests even if cleanup is delayed or unavailable.
  Cleanup revokes tokens, disconnects connectors and deletes owned transport
  resources; it does not rely on token rotation alone.

### Coordinated implementation contract

The following API/seed spellings and defaults are implementation assumptions,
not additional founder rulings. Changes must be coordinated across consumers.

- Public control: POST `/api/demo/sessions` accepts `requestId`, `app` (`listus`),
  `localPort`, and `originToken`. Requires a device token with `demo:write`.
  Response: `sessionId`, `ownerUserId`, `spaceId`, `spaceType`, `databaseId`,
  `expiresAt`, `proxyUrl`, `appUrl`, and `tunnelToken`. Tokens are response-body
  only and responses are no-store. DELETE `/api/demo/sessions/{sessionId}` ends
  the caller's session. GET `/api/demo/session?spaceId=...` returns the safe
  metadata subset to the signed-in owner. Backend counterparts use
  `/v0/ovdb/demo/sessions`, `/v0/ovdb/demo/session`, and
  `/v0/ovdb/demo/session/end` (POST with `sessionId`).
- Internal edge control: PUT `/internal/demo/sessions/{sessionId}` publishes
  the metadata plus `originUrl` and `originToken`; DELETE ends it. Both require
  a dedicated backend-to-edge secret. The Worker encrypts the origin credential
  before writing KV and never returns it. Provisioning operations fail closed
  when required configuration is missing.
- Stable data URL:
  `/users/{ownerUserId}/demo-sneat-space/ovdb/v1/databases/demo-sneat-space/...`.
  Worker strips the stable prefix and preserves the OVDB API wire protocol.
  Metadata GET resolves the active session for `spaceId` without exposing origin.
- Local database ID `demo-sneat-space`; seed records `spaces/demo`,
  `lists/do:demo`, `lists/buy:demo` using published Listus DBO shapes. The seed
  carries fictional identifiers only; cloud user/Space IDs are adapted at runtime.
- Dedicated owner-only `group` Space titled `OVDB demo`, created through the
  existing Space facade with stable request ID `ovdb-demo-sneat-space`.
- Initial operation is bounded: one active session per user, one-hour maximum,
  100 provisioned sessions globally, per-owner creation throttling, bounded JSON
  requests/responses, and a deployment kill switch. No auto-renewal.
- UI entry from CLI -> existing sign-in if needed -> normal demo Space lists ->
  list detail -> back to lists. Refresh resolves from the URL/profile, not
  router state. Mutating controls wait for persistence and recover on failure.

## Acceptance Criteria

- Public seed validates with inGitDB and contains both exact tutorial items.
- CLI tests cover existing-directory preservation, scoped login, child-process
  cleanup, credential redaction/permissions, deadline and interruption behavior.
- Backend tests cover repeated/concurrent registration, owner isolation, scope
  refusal, retry-safe provisioning, quota admission and cleanup failures.
- Worker tests cover Firebase issuer/audience/signature checks, owner mismatch,
  fixed expiry at equality, stale KV state, direct-host bypass, revoked session,
  SSRF/redirect refusal, CORS, credential stripping and bounded streaming.
- Listus tests cover cold deep links, normal-space fallback, tick/add/edit,
  refresh, expiry and failed-persistence UI recovery.
- A production-shaped end-to-end test runs the actual CLI/server, Worker and
  Listus UI, observes the file mutation, restarts and checks persistence, then
  advances a controlled session deadline and proves denial. Mock transport tests
  alone do not certify a real managed Cloudflare tunnel.
- Shipping receipts distinguish local tests, merged code, deployed configuration
  and live user smoke; the feature stays Implementing until the journey is proved.

## Open Questions

1. Confirm our account's entitlement for unrestricted customer-managed tunnels
   before opening a public unlimited offering. A bounded demo is the current scope.
2. Verify the actual origin routing/guard deployment with a managed tunnel before
   enabling it. In particular, demonstrate that direct-origin requests cannot
   bypass expiry even if the local server is modified.
3. Production credential availability and DNS/Worker-route permissions are
   deployment prerequisites, not permission to weaken authentication or expose
   unguarded origins. If unavailable, ship validated disabled code and report it.
4. Listus Firebase-token transport to exactly `https://cloud.openvaultdb.com`
   awaits the user's explicit security approval. No browser adapter is enabled
   until that decision and its relay review are recorded.
5. Required-check branch protection and effective rulesets are absent on the
   coordinated contract, SDK, seed, and `sneat-firebase` repositories. Their
   open pull requests must not bypass that missing protection. The seed also
   needs a validation CI job before required checks can guard its release.
6. A live Cloudflare tunnel probe returned HTTP 403 / Cloudflare code 10000;
   it created no resources. Scoped server credentials for Tunnel, DNS, and
   Worker Routes plus a live direct-origin denial proof remain required before
   enabling the lifecycle.
7. New global resource capacity namespaces fail closed until an operator has
   reconciled the complete external resource inventory and explicitly initialized
   the corresponding capacity record. Missing counters are not proof of zero
   Cloudflare or Neon resources; source cutover does not perform this bootstrap.
   The expiry sweep requires a Firestore composite index on
   `ext/ovdb/demoSessions(state ASC, expiresAt ASC)`. The default-database index is
   proposed in [sneat-co/sneat-firebase#16](https://github.com/sneat-co/sneat-firebase/pull/16);
   verify its merged deployment before enabling scheduled cleanup.
8. A Cloudflare create can succeed before its response or resource ID reaches
   the backend (including a crash immediately after POST). Reservations are
   therefore marked uncertain before their first external create and retain
   capacity until exact-name reconciliation proves complete ownership. The
   reconciliation path fails closed on incomplete or ambiguous Cloudflare lists;
   exercise it against scoped live credentials before enabling it or claiming
   operational recovery.
9. A new device/Firebase identity needs a canonical Sneat platform `users/{uid}`
   record before it can create the dedicated Space. The backend now uses the
   trusted Firebase Admin identity plus internal request client metadata to
   create only a missing canonical profile; prove that path with the enabled
   host and browser relay before claiming the new-user demo journey.
10. The disabled host binding does not schedule cleanup, and enabling automatic
    Cloudflare cleanup while disabled was security-denied. Obtain the recorded
    operational approval before changing that behavior; enabled composition
    continues to use the host cron sweep.

## Implementation checkpoint

The feature remains Implementing: local validation and review branches are not
a deployed end-to-end demo. In particular, Listus has no OVDB network adapter
yet, and the real Cloudflare origin-routing guard has not been proved.

| Component | Review checkpoint |
| --- | --- |
| Backend lifecycle and profile registration | [sneat-co/ovdb#15](https://github.com/sneat-co/ovdb/pull/15) |
| Public SDK | [openvaultdb/openvaultdb-go#16](https://github.com/openvaultdb/openvaultdb-go/pull/16) |
| CLI | [openvaultdb/ovdb#7](https://github.com/openvaultdb/ovdb/pull/7), draft; uses the public SDK candidate |
| Disabled edge relay | [openvaultdb/cloud#7](https://github.com/openvaultdb/cloud/pull/7) |
| Listus reader contract | [sneat-co/sneat-ext-contracts#25](https://github.com/sneat-co/sneat-ext-contracts/pull/25) |
| Listus reader UI only | [sneat-co/listus#52](https://github.com/sneat-co/listus/pull/52), draft; token transport is not implemented |
| Public demo seed | [openvaultdb/demo-sneat-space#1](https://github.com/openvaultdb/demo-sneat-space/pull/1) |
| Firestore expiry index | [sneat-co/sneat-firebase#16](https://github.com/sneat-co/sneat-firebase/pull/16), draft; not deployed |

The `sneat-go` host composition is paired with the backend candidate and stays
disabled. Final consumer pins require provider release receipts before landing.

---
*This document follows the https://specscore.org/feature-specification*
