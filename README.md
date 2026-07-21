# OpenVaultDB

OpenVaultDB is Sneat's own-your-data storage control plane. Its Go backend
owns OVDB grants, typed DALgo record envelopes, GitHub App token minting, and
the Firestore-to-GitHub migration/reconciliation flow.

The backend module path is `github.com/sneat-co/ovdb/backend`. The executable
composition stays in Sneat-Go: it registers routes and supplies the concrete
space-membership adapter. OVDB does not depend on Sneat-Go or any sibling
implementation backend.

See [backend/README.md](backend/README.md) for boundary and verification
details.
