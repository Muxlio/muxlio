# Changelog

This changelog records reviewed product changes. Release entries are finalized
as part of ordinary reviewed pull requests that update `VERSION`; releases do
not require conventional commits. The canonical product version lives only in
`VERSION`, and a release tag must be exactly `v<VERSION>`.

Product release identity is independent of database schema versions, worker
protocol versions, Plan IR versions, and adapter contract versions. Those
contracts evolve on their own compatibility schedules. The TypeScript SDK,
compiler, and testing package versions are intentionally independent package
versions; they are not synchronized to the product release version. The root
workspace is private and has no product version field, so no npm lockfile
version synchronization is required.

## Unreleased

### Features

- Establish a single validated product release version and a reviewed changelog.
- Add a manually dispatched, read-only release-candidate pipeline pinned to
  one reviewed `main` commit (dry-run by default), producing four native
  platform archives gated on exact-SHA checks, release acceptance, and
  upgrade compatibility, with no tags, releases, or `main` changes from CI.

### Fixes

- Reject malformed SemVer values, ambiguous `v`-prefixed version inputs, and
  release versions that disagree with `VERSION` or their `v<VERSION>` tag.

### Breaking changes

- None recorded.

### Runtime requirements

- Preserve existing source installation behavior. Builds continue to use Go
  1.26 for `muxlio-core` and Node.js 22.13 or newer for the UI build; installed
  TypeScript compilation uses Node.js 22.15 or newer.

### Migration

- No migration is required for this change. Product release preparation must
  update `VERSION`, this changelog, and the Go source-build fallback versions
  together through a reviewed pull request.

## 0.2.0 — first official release

This is the first official product release and uses the existing canonical
`VERSION` value without an artificial version bump.

### Features

- Durable workflow coordination, workflow authoring, adapters, and the bundled
  user interface.

### Fixes

- Initial official release; no prior official release fixes to enumerate.

### Breaking changes

- None recorded for the first official release.

### Runtime requirements

- Source and package builds retain the existing Go 1.26 (`muxlio-core`) and
  Node.js 22.13-or-newer UI build requirements; installed TypeScript
  compilation uses Node.js 22.15 or newer.

### Migration

- No migration from a previous official product release.

## Versioning policy

Muxlio follows SemVer 2.0.0 for product release identifiers, including numeric
major, minor, and patch components, optional prerelease identifiers, and
optional build metadata. Version input is the bare value such as `0.2.0`; tags
use the exact `v0.2.0` spelling. The first official release is `0.2.0`.

While the product is in 0.x, use a patch release for compatible fixes and a
minor release for features or explicitly documented breaking changes. A 1.0
release happens only by maintainer decision. Keep product version changes and
their reviewed changelog entries in ordinary pull requests; no release script
automatically commits or pushes version changes to the main branch. Release
builds stamp the coordinator, MCP server, adapters, and bundled UI from
`VERSION`; builds made outside `scripts/build-release.sh` report the Go
fallback versions in `muxlio-core`, which must mirror `VERSION` in the same pull
request (`npm run test:release-version` enforces this).
