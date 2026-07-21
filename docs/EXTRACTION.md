# OVDB extraction

Source snapshot: `sneat-go` `origin/main` at `70c14239` (2026-07-21).

The following implementation moved into `ovdb/backend`:

- HTTP API and route registration (`api4ovdb`)
- constants, DBOs, DALgo keys, and typed `record.DataWithID` envelopes
- OVDB grant and user-credential facades
- GitHub App token minting and OAuth installation-control verification
- Firestore-to-GitHub migration and mirror verification

Sneat-Go keeps only executable composition: route registration and the concrete
Contactus-backed `SpaceMembershipResolver`. The resolver is an OVDB-owned port,
not a new `ext-ovdb` contract, because it is a host-only binding and no other
extension consumes it.

The module intentionally continues using DALgo records and keys across its own
layers. Replacing `dal4ovdb` entries with duplicate ID/data DTOs would lose
key identity and the typed record envelope; it is therefore not part of this
extraction.

The initial measured backend coverage is **81.4%**. CI enforces a
non-decreasing **81.0%** floor to allow only normal tool rounding noise.
