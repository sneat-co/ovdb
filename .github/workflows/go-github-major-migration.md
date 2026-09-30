---
name: Go GitHub major migration
description: Create a tested, independently mergeable migration PR for Renovate go-github major updates.
on:
  bots: ["renovate[bot]", "app/renovate"]
  pull_request:
    types: [opened, reopened, synchronize]
    paths:
      - backend/go.mod
      - backend/go.sum
  workflow_dispatch:
if: >-
  github.event_name == 'workflow_dispatch' ||
  ((github.event.pull_request.user.login == 'renovate[bot]' ||
    github.event.pull_request.user.login == 'app/renovate') &&
   (contains(github.event.pull_request.title, 'go-github') ||
    contains(github.event.pull_request.body, 'github.com/google/go-github')))
permissions:
  contents: read
  issues: read
  pull-requests: read
  copilot-requests: write
strict: true
engine: copilot
max-turns: 40
max-ai-credits: 100
runtimes:
  go:
    version: "1.27.0"
tools:
  github:
    mode: gh-proxy
    toolsets: [default]
    min-integrity: approved
network: defaults
safe-outputs:
  create-pull-request:
    title-prefix: "chore: migrate go-github "
    branch-prefix: "automation/go-github/"
    draft: false
    auto-merge: squash
    base-branch: main
    github-token-for-extra-empty-commit: ${{ secrets.AGENTIC_WORKFLOWS_CI_TRIGGER_TOKEN }}
    allowed-files:
      - backend/**/*.go
      - backend/go.mod
      - backend/go.sum
    protected-files: allowed
    max-patch-files: 80
    max-patch-size: 4096
---

# Go GitHub major migration

Act only on a qualifying Renovate pull request. The result, if any, must be a
new migration pull request targeting `main`; do not push to, amend, comment on,
or otherwise mutate the triggering Renovate pull request.

## Eligibility and no-op

1. Confirm the triggering author is `renovate[bot]` or `app/renovate`.
2. Read the triggering pull request title, body, and diff. Locate a change in
   `backend/go.mod` for `github.com/google/go-github/vN`.
3. Continue only when it is a semantic major upgrade from an existing `vN` to a
   larger major `vM`. A first addition, removal, downgrade, patch/minor update,
   or unrelated dependency change is out of scope.
4. If any condition is not met, call `noop` with a concise reason. Do not create
   a pull request, issue, review, or comment.

## Migration

1. Start from the current `main` content and recreate the qualifying target
   version in `backend/go.mod`; do not stack the migration PR on the Renovate
   branch.
2. Replace every `github.com/google/go-github/vN` import in `backend/` with the
   target `vM` import. Use the upstream release notes and compiler errors to
   adapt only APIs affected by the major upgrade. Preserve existing product
   behavior and do not make unrelated refactors.
3. Run `go mod tidy` from `backend/`, then run the repository-native checks:
   `go test ./...` and `go vet ./...` from `backend/`.
4. If a behavior-affecting API ambiguity cannot be resolved from the existing
   code, tests, and upstream documentation, call `noop` and state the precise
   ambiguity. Never guess a product decision.
5. If all checks pass, create exactly one non-draft migration PR against `main`
   using the configured safe output. Summarize the source and target majors,
   adapted APIs, and exact command results in the PR body.

The safe output is configured to request squash auto-merge. Do not request
human review or attempt to merge manually. If GitHub cannot enable auto-merge
or required checks do not pass, leave the created migration PR open and report
the concrete blocker in its body.
