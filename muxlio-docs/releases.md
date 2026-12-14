# Release preparation and verification

This document covers the full lifecycle for preparing and publishing a Muxlio
release: version preparation through pull request, dry-run candidate, platform
verification, clean install, upgrade, rollback, Homebrew ownership, prereleases,
partial failure recovery, and known limitations. See
[Release candidates](release-candidate.md) for the CI pipeline and
[Packaged release upgrades](release-upgrade.md) for upgrade and rollback
procedures.

## Supported platforms, OS, and Node versions

Muxlio archives are built and tested natively on four platforms:

| OS | Architecture |
| --- | --- |
| macOS | arm64 (`darwin/arm64`) |
| macOS | Intel/x64 (`darwin/amd64`) |
| Linux | arm64 (`linux/arm64`) |
| Linux | x64 (`linux/amd64`) |

No other OS or architecture is currently supported.

**Node.js runtime requirement:** the release manifest declares Node.js
`>=20` for packaged releases. CI currently verifies Node.js 22 and 24; Node 20
is declared as the runtime floor but is not in the CI test matrix. JSON
workflow authoring, validation, and submission do not require Node.js.

**Go build requirement:** source builds require Go 1.26 or later. The compiled
binaries in a packaged archive do not require Go at runtime.

The `package-release.sh` script enforces Go ≥ 1.26 and Node.js ≥ 20 at build
time and refuses to cross-compile; every archive is built natively on the
declared runner.

The supported OS/architecture pairs above are the native release build targets
and are exercised by the release pipeline. Do not infer support for other
platforms or claim that Node 20 is CI-tested.

## Preparing a release via pull request

Version preparation is an ordinary reviewed pull request. The PR updates three
things together:

1. **`VERSION`** — the bare SemVer value, for example `0.2.0`. No `v` prefix.
2. **`CHANGELOG.md`** — a matching release heading, for example `## 0.2.0 —
   description`, with the features, fixes, breaking changes, runtime
   requirements, and migration notes for this version.
3. **Go fallback versions** — the `CurrentVersion` in
   `muxlio-core/cmd/muxlio/upgrade.go` and the `Version` in
   `muxlio-core/cmd/muxlio-mcp/main.go`. These must mirror `VERSION`.

No CI script automatically commits or pushes a version bump. The
`npm run test:release-version` suite (run locally or in CI) enforces that the
three values agree, that `VERSION` is valid SemVer, and that the changelog
heading matches.

```sh
# Verify version consistency before opening the PR
npm run test:release-version
```

## Archives, checksums, and provenance verification

Each release produces four platform-specific archives:

```
muxlio_<version>_<os>_<arch>.tar.gz          # archive
muxlio_<version>_<os>_<arch>.tar.gz.sha256   # SHA-256 sidecar (required for install)
muxlio_<version>_<os>_<arch>.manifest.json   # file inventory with per-file checksums
```

The manifest carries a versioned `schemaVersion` field (`"1"` for the current
schema). The `schemaVersion` is the manifest schema version and is not the
product version, database schema version, Plan IR version, or adapter contract
version. These versioning namespaces are independent.

The release also includes:

```
checksums.txt           # aggregate SHA-256s for all four archives
release-manifest.json   # candidate identity: commit, version, platforms, dry-run flag
```

**Verifying integrity** (checksums prove bytes match the recorded digest; they
do not prove who built them):

```sh
shasum -a 256 -c checksums.txt
```

**Verifying provenance** (requires GitHub CLI on a public repository or GitHub
Enterprise Cloud):

```sh
gh attestation verify ./muxlio_<version>_<os>_<arch>.tar.gz \
  -R Muxlio/muxlio --format json
```

Review the attestation's source repository, workflow identity, and source
commit against `release-manifest.json`. Checksum verification alone is not
provenance verification.

## Clean install

A clean install uses either Homebrew (recommended) or `scripts/install-archive.sh`:

```sh
# Homebrew
brew tap Muxlio/muxlio https://github.com/Muxlio/muxlio
brew install Muxlio/muxlio/muxlio
muxlio version

# Prebuilt archive into a self-contained prefix
scripts/install-archive.sh \
  --prefix "$HOME/.local/opt/muxlio" \
  --archive muxlio_<version>_<os>_<arch>.tar.gz
```

The `scripts/install-archive.sh` script requires the `.sha256` sidecar file
alongside the archive. The manifest is detected automatically from the archive
basename; pass `--manifest` to override. The installer:

1. Verifies the archive SHA-256 against the sidecar.
2. Validates the manifest (schema version, fields, paths, file checksums,
   component inventory).
3. Checks that the archive targets this host's OS and architecture.
4. Checks that the target prefix is not package-manager owned.
5. Extracts to a staging directory on the same filesystem.
6. Runs the candidate's own release validation (bundled binary version checks,
   adapter descriptors, UI version).
7. Activates by switching the `.muxlio-active` pointer atomically.

After installation, run `muxlio service start`. Verify with `muxlio doctor`.

**Agent CLI installation and authentication are external.** The archive does
not ship, install, or authenticate Claude, Codex, Cursor, Kiro, or any other
agent CLI. Install and sign in to each CLI separately before running workflows
that use it. The `muxlio init` command and worker executor configuration
control which executors the local worker offers; this is distinct from the
credentials required by each agent.

## Diagnosing the installation

```sh
muxlio doctor
muxlio doctor --json   # machine-readable identity and runtime diagnostics
muxlio doctor --integrity --json  # also verify manifest-declared release files
muxlio version --json  # machine-readable release identity without integrity scan
```

`muxlio doctor` reports:

- **Release identity**: product version, commit SHA (first 8 hex digits), OS/arch,
  installation prefix, package-manager ownership, and manifest schema version.
  `scripts/install-archive.sh` embeds the manifest in the active release tree.
  A source or `go run` build has no manifest and is reported as `source`
  without failing. A linked runtime whose manifest is missing, unreadable,
  invalid, or an unsupported schema version fails this check and names that
  reason. A package-managed install (Homebrew Cellar, `/opt/homebrew`, Nix)
  without a manifest stays a passing package install and says the manifest is
  not installed. The running binary's product version is compared with the
  manifest; a mismatch fails the check. Manifest OS/arch is compared with the
  process and reported separately when they differ.
- **Node.js requirement**: the manifest's declared `runtimeRequirements.node`
  field (for packaged releases, `>=20`) compared to the installed Node.js
  version. Unsupported declaration forms fail closed. This comparison does
  not treat Plan IR, SDK, adapter-contract, or database schema versions as
  the product version. The bundled TypeScript compiler additionally requires
  Node.js 22.15 or later; that compiler floor is stricter than the manifest
  declaration, and Node 20 is not in the CI matrix.
- **Shipped-file integrity**: only with `doctor --integrity`, never on routine
  doctor or version invocations. It verifies the SHA-256 of every regular file
  declared in the installed manifest against that release tree. It distinguishes:
  - _Missing_ — a declared file is absent.
  - _Corrupt_ — a path is present but is not the declared regular file or
    symlink, its checksum does not match, or the declared entry is unsafe.
  - _Mixed-version_ — a checksum-valid, version-aware shipped executable
    reports a product version different from the manifest. Executables that
    cannot report a version are not classified as mixed.
  - Component categories (`cli`, `mcp`, `adapters`, `compiler`, `ui`,
    `skills`, `templates`, `license`, `other`) must each list exactly the
    shipped files for that category. Checksums and symlink targets are
    compared; component versions are not assumed to equal the product version.
  - Symlink entries are checked against their declared relative target. A
    missing link is missing. A wrong target, or a regular file in its place,
    is corrupt. Targets that escape the release tree are corrupt and are not
    followed.
  - A regular shipped file replaced by a symlink is corrupt. The check does
    not open the symlink, so it does not hash or execute user data, devices,
    or FIFOs outside the release tree.
  - User-installed adapters (files in the adapters directory that are not
    listed in the manifest) are neither scanned nor treated as corrupt.
  - Mutable runtime paths (`data/`, `config.json`, databases, and similar)
    are not read, even if a tampered manifest lists them.
  - The installer-regenerated `env` and `version` metadata files at the
    release root are excluded from shipped-file checks.
  - Source installs skip integrity instead of failing. A linked install with
    a bad manifest, and `doctor --integrity` on a package install that has no
    manifest, report integrity as unavailable.

Diagnostics never disclose credentials, API keys, tokens, database content,
or any user configuration secrets. The doctor command reads the runtime
directory and manifest; it does not read user workspaces or adapter inputs.

## Upgrade

Stop the service before upgrading, then start it again after:

```sh
muxlio service stop

# Homebrew
brew upgrade Muxlio/muxlio/muxlio

# Archive into a self-contained prefix
scripts/install-archive.sh \
  --prefix "$HOME/.local/opt/muxlio" \
  --archive muxlio_<version>_<os>_<arch>.tar.gz
```

If the upgrade will migrate a populated database schema, provide an explicit
consistent backup first:

```sh
muxlio runtime backup --output /safe/path/muxlio-before-upgrade.tar.gz
scripts/install-archive.sh \
  --prefix "$HOME/.local/opt/muxlio" \
  --archive muxlio_<version>_<os>_<arch>.tar.gz \
  --backup /safe/path/muxlio-before-upgrade.tar.gz
```

The installer fails closed when the database schema is newer than the candidate
supports. See [Packaged release upgrades](release-upgrade.md) for schema
migration rules, rollback, and backup policy.

## Rollback

Rollback changes code only and never touches the database. It is permitted only
when the target release positively reports (via `release-install schema`) that
it supports the current on-disk schema version.

```sh
muxlio service stop
muxlio upgrade --rollback \
  --confirm-rollback \
  --prefix "$HOME/.local/opt/muxlio" \
  [--to-version 0.1.9]
muxlio service start
```

`--confirm-rollback` is required and indicates that you have established schema
compatibility and understand the risk of reverting code against an unchanged
database. If the target release cannot prove schema support, rollback fails
closed. Never force a code rollback against an unreadable or newer database;
restore an explicit backup instead.

See [Packaged release upgrades — rollback](release-upgrade.md#database-compatibility-backups-and-rollback)
for the full compatibility protocol.

## Homebrew ownership

Homebrew manages its own Cellar prefix. The self-installer
(`scripts/install-archive.sh`, `muxlio upgrade`) and Homebrew must never
share a prefix:

- Do **not** point `scripts/install-archive.sh` or `muxlio upgrade --prefix`
  at a Homebrew Cellar path or at `/opt/homebrew`.
- Do **not** run `brew install` into a self-managed prefix.
- Homebrew installations must be upgraded with `brew upgrade`. The installer
  detects and refuses Homebrew-owned prefixes.

Muxlio does not use `brew services`. Use `muxlio service start/stop/restart`
regardless of how Muxlio was installed.

## Prereleases

A version containing a prerelease identifier (e.g. `0.3.0-beta.1`) is
published as a GitHub prerelease and is not promoted to `latest`. SemVer
build metadata (e.g. `0.3.0+20250601`) appears in the manifest but does not
affect the release tag. Prerelease archives are verified with the same
pipeline as stable releases; the `dryRun` field in the candidate manifest
distinguishes dry-run candidate runs from actual publications.

The Homebrew formula is updated only after a stable (non-prerelease)
publication.

## Dispatching a dry-run candidate

Before publishing, dispatch the release pipeline in dry-run mode:

```sh
git fetch origin
git log --oneline origin/main -5    # choose the full SHA

gh workflow run release.yml --ref main \
  -f candidate_ref=<full-40-char-sha> \
  -f dry_run=true \
  -f upgrade_baseline_commit=<older-full-sha>
```

A dry run builds all four archives, runs release acceptance and upgrade
compatibility, and assembles the candidate bundle — but does not create a tag,
release, or publication. Review the results before dispatching with
`dry_run=false`.

See [Release candidates](release-candidate.md) for the full pipeline
description, required inputs, and artifact inspection commands.

## Publication authorization

The `publish-release` job in the pipeline runs only when:

- The dispatch is on the protected `main` branch.
- `dry_run=false` was explicitly set.
- Every required acceptance job (TypeScript checks, Go checks, all four
  platform builds, release acceptance, upgrade compatibility, and candidate
  bundle verification) succeeded.
- An authorized reviewer approved the protected `release` environment.

Write and attestation permissions exist only on the publish job. The publisher
creates the `v<VERSION>` annotated tag only after all gates pass. It refuses to
edit or overwrite an already-published release; interruptions can be retried
with the same candidate and bytes. See [Release candidates — Protected
publication](release-candidate.md#protected-publication-retries-and-verification)
for the full retry and re-verification protocol.

## Partial failure recovery

**Failed build job:** retry the workflow run. If the build fails because one
platform's runner is unavailable, the publish gate stays blocked. Dispatch a
new candidate run when the runner recovers.

**Failed archive upload:** the publisher skips matching assets and re-uploads
only missing ones. Any different manifest, digest, or release metadata fails
closed. Retry the same workflow run; do not re-dispatch with different inputs.

**Corrupt or incomplete candidate bundle:** the publish gate re-verifies the
downloaded bundle before publication. If a bundle artifact expired, dispatch a
new candidate run to produce a fresh bundle.

**Interrupted activation:** if activation is interrupted before the pointer
switch, the old release remains active. Retry the install command; partial
state in `.muxlio-stage.*` directories is cleaned up on retry. See
[Packaged release upgrades — State and recovery](release-upgrade.md#state-and-recovery).

## First-release historical baseline

The first shipped stable release is `0.2.0`. Its commit SHA on `main` serves
as the historical first-release baseline for upgrade-compatibility testing
in future releases. That commit SHA must be recorded with the release artifacts
(the `commitSha` field in the per-platform `.manifest.json` files and in
`release-manifest.json`).

If no predecessor archive has been published yet, the upgrade-compatibility job
uses the pinned first-release baseline commit supplied via
`upgrade_baseline_commit`. Dispatching the candidate pipeline without a
baseline commit causes the upgrade compatibility job to fail closed rather than
silently skipping cross-version coverage. See
[Upgrade baseline required for publication](release-candidate.md#upgrade-baseline-required-for-publication).

## Known limitations

- **No cross-compilation.** Each archive must be built natively on a matching
  host. `package-release.sh` enforces this and fails if the host does not
  match the declared target.
- **No automatic schema rollback.** Code rollback is supported; schema rollback
  is not. If the new schema cannot be undone, restore from an explicit backup
  into a separate runtime directory.
- **Homebrew formula is not automated.** `scripts/release-formula.sh` prepares
  the formula diff; a separate PR workflow opens the pull request. This cannot
  run before the stable release is published.
- **SBOMs describe inventory, not authenticity.** The CycloneDX SBOMs shipped
  with each release describe component inventory. Verify provenance with
  GitHub attestations, not SBOMs.
- **Real-agent acceptance is optional and not gated.** The credentialed
  real-agent acceptance job (`real_agent_acceptance=true`) is off by default
  and not a required publication gate. No candidate requires paid APIs or
  agent CLI authentication to pass publication checks.
- **Windows is not supported.** The workflow engine and installer use POSIX
  conventions and file locking; there is no Windows build or test path.
- **Artifact attestations require a public repository or GitHub Enterprise
  Cloud.** On repositories that cannot create attestations, the publish job
  fails closed before creating the release.
- **Homebrew kegs do not embed the per-file manifest.** The formula installs
  the archive contents and does not run `scripts/install-archive.sh`, which is
  what writes `.manifest.json` into a self-managed prefix. `muxlio doctor`
  still reports package ownership. `muxlio doctor --integrity` reports that
  shipped-file verification is unavailable instead of scanning the Cellar or
  treating user-installed adapters as corrupt. Checksum verification of an
  installed tree requires the manifest embedded by the archive installer.
