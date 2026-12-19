---
format: https://specscore.org/feature-specification
status: Stable
---

# Feature: Cloud database catalogue

> [SpecsCore.**Studio**](https://specscore.studio): | [Explore](https://specscore.studio/app/github.com/sneat-co/ovdb/spec/features/cloud-database-catalogue?op=explore) | [Edit](https://specscore.studio/app/github.com/sneat-co/ovdb/spec/features/cloud-database-catalogue?op=edit) | [Ask question](https://specscore.studio/app/github.com/sneat-co/ovdb/spec/features/cloud-database-catalogue?op=ask) | [Request change](https://specscore.studio/app/github.com/sneat-co/ovdb/spec/features/cloud-database-catalogue?op=request-change) |
**Status:** Stable
**Source Ideas:** —

## Summary

Read-only, membership-authorized metadata catalogue for existing OpenVaultDB registrations.

## Problem

The OpenVaultDB CLI has no cloud view of registrations a signed-in person can
currently access. Existing server grants and GitHub-backed Space storage
bindings are persisted in the OVDB control plane, but a user cannot list or
inspect their safe metadata without learning internal storage layouts.

## Behavior

Journey:

1. A person signs in again with explicit `account:read databases:read` consent.
   Observable good result: the newly issued device token retains both scopes;
   a pre-existing account-only token is refused with re-login guidance. The
   OAuth client keeps `account:read` as its default only for backwards-compatible
   requests that omit scope; the CLI explicitly asks for both scopes.
2. The person requests the cloud database list. The backend reads existing
   server grants and GitHub Space storage bindings, then checks the current root
   Space record for every candidate. Observable good result: only registrations
   in active Spaces whose `UserIDs` still contain the token subject appear;
   registration metadata contains no credentials, data records, or provider
   failure dump.
3. The person filters to `personal` or one Space, follows a bound opaque cursor,
   or gets one opaque registration ID. Observable good result: the same current
   membership check is repeated, incorrect/removed access is indistinguishable
   from a missing registration, and successful JSON is machine-readable.

The backend owns the read model. It performs no target-server, repository, or
GitHub token request while listing. Server and GitHub registrations are kept as
separate logical targets. A legacy GitHub grant uses `spaces/{spaceId}/`, while
the current GitHub connection uses `sneat/spaces/{spaceId}/`; repository/branch
matches with those different persisted paths are distinct registrations. Only
records with the same Space, normalized repository, branch, and managed path
are de-duplicated.

Implementation assumptions supplied by the parent (not founder quotes): public
DTOs are imported from `github.com/openvaultdb/openvaultdb-go/cloud`; catalogue
IDs and cursor values are opaque URL-safe values; the Cloudflare façade forwards
only the two documented GET paths; and a personal filter is resolved through the
core user record then confirmed against the current root Space. The current
connection schema provides a single active GitHub binding per Space, but the
catalogue result and loader remain plural so a future multi-binding schema can
extend the source without a public-contract change. The legacy `spaces/` path
and current `sneat/spaces/` path are source facts, not a product-policy choice.

## Acceptance Criteria

- `databases:read` is advertised by the OVDB CLI OAuth client, but remains out
  of default scopes so a prior account-only token cannot read registrations.
- The backend routes GET `/v0/ovdb/cloud/databases` and GET
  `/v0/ovdb/cloud/database?id=...` require both proxy authentication and a
  valid device token with `databases:read`.
- The catalogue is persistence-backed and returns all accessible existing server
  and GitHub Space registration metadata, without credentials or target contact.
- Every list/filter/detail path rechecks the current active root Space membership;
  a stale user summary or non-member contact does not authorize a result.
- Pagination values are bounded, opaque, and filter-bound; invalid or repeated
  values fail safely.
- Transport tests cover device token authentication, scope refusal, persisted
  registration lookup, current membership removal, and HTTP error mapping.

## Verification evidence

- Seeded backend integration checks cover persisted registration lookup through
  the list and detail GET paths, including current-Space membership removal.
- On 2026-09-02, post-release live verification used
  [openvaultdb/ovdb v0.6.0](https://github.com/openvaultdb/ovdb/releases/tag/v0.6.0).
  Device login completed with `account:read` and `databases:read` in the
  operating-system keyring. `ovdb cloud databases list --json` and `ovdb cloud
  databases list --space personal --json` returned empty arrays; the human
  list printed `No cloud databases found.` The live catalogue was empty, so
  this is not evidence of a seeded production detail or membership-removal
  case.

## Open Questions

1. How should a future multiple-GitHub-binding-per-Space schema represent a
   binding-specific managed path when a Space has more than the currently
   persisted legacy/current path pair? This is not needed for the current schema.

---
*This document follows the https://specscore.org/feature-specification*
