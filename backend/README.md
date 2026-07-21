# OVDB backend

Module path: `github.com/sneat-co/ovdb/backend`.

This module owns OVDB API handlers, DBOs, DALgo keys and typed record
envelopes, facades, GitHub App installation-token behavior, and the migration
and verification engine. `dal4ovdb` deliberately exports `record.DataWithID`
envelopes so DALgo key identity and typed DBO data remain coupled across the
application boundary; callers must not replace them with look-alike DTOs.

OVDB has one host-bound dependency: `facade4ovdb.SpaceMembershipResolver`.
Sneat-Go configures it with the concrete Contactus implementation at startup.
That keeps the backend independent of a sibling implementation module without
creating an `ext-ovdb` contract, because no reusable consumer contract is
needed for this executable-only binding.

Run from this directory:

```sh
go test ./...
go vet ./...
```

The CI coverage floor is non-decreasing and is enforced in
`.github/workflows/backend-ci.yml`.
