---
name: release
description: >-
  Prepare a Cube version bump and changelog for a maintainer-reviewed release.
  Use when asked to release, cut a release, or bump the version.
allowed-tools:
  - Bash
  - Read
  - Glob
  - Grep
  - Edit
argument-hint: "<version>"
---

# Prepare a Cube Release

1. Verify the working tree is clean and the release base is `suanova/cube`'s
   `main`. `genai-io/san` is the fetch-only source for upstream syncs, not the
   release destination. Do not stash, rebase, or push to either `main` branch.
2. Read `var version` in `cmd/cube/main.go`. Check the latest **Cube** release
   with `gh release list --repo suanova/cube --limit 1`. Local tags can include
   upstream San releases, so do not use `git describe` to determine what Cube
   has published. If the intended version was not supplied, suggest the next
   patch or minor version and ask the user. Do not bump the major version.
3. Update `cmd/cube/main.go` and add `## [vX.Y.Z] - YYYY-MM-DD` to
   `CHANGELOG.md`. Group user-facing changes into Added, Changed, or Fixed and
   attribute each entry to its author and PR or commit in the correct repository.
   Keep historical entries in place.
4. Run `make ci`, then create a signed-off commit and open a release PR against
   `suanova/cube:main`. Keep GitHub links and `gh` commands scoped to the Cube
   repository.
5. A Cube maintainer must explicitly authorize publication after reviewing
   [the Cube release procedure](../../../docs/operations/release.md). Preparing
   a release PR does not publish a tag or release.
