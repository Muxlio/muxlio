# Packaged release upgrades

## Installation ownership

`scripts/install-archive.sh` installs a verified prebuilt release into an
explicit self-contained prefix. For example:

```sh
scripts/install-archive.sh \
  --prefix "$HOME/.local/opt/muxlio" \
  --archive ./muxlio_1.2.3_darwin_arm64.tar.gz \
  --manifest ./muxlio_1.2.3_darwin_arm64.manifest.json
```

The archive must have its `.sha256` sidecar. The installer checks the sidecar,
manifest version and platform, every declared file checksum, archive inventory,
and the candidate's bundled runtime before activation. It stages on the target
filesystem, then activates by switching the existing `.muxlio-active` pointer.
It refuses package-manager-owned prefixes, including Homebrew Cellar paths.
Homebrew installations must be upgraded with `brew upgrade`; the self-updater
does not own or modify Homebrew-managed files.

For source-built self-contained installations, `bash scripts/upgrade.sh`
continues to build a candidate and uses the same release staging and activation
path. For a prebuilt archive, use `scripts/install-archive.sh` or
`muxlio upgrade --archive ... --prefix ...`.

## State and recovery

Release files are kept under `.muxlio-releases/`. The `data/` database,
configuration, credentials, workspaces, schedules, artifacts, and
user-installed adapters remain outside that tree. Release activation does not
copy or replace them. The service and bundle locks drain active use before the
pointer changes; if the service cannot drain, activation fails and the old
release remains active.

An interrupted activation before the pointer switch leaves the old release
active. Retry the install after checking the service and locks. Once the pointer
switch has happened, the new release is active; a cleanup warning for retired
links does not mean activation was rolled back. Do not manually delete a
release directory or change `.muxlio-active` while the service is running.

An upgrade never automatically replays an interrupted attempt. Work whose
external effects are uncertain remains blocked for operator reconciliation;
exactly-once effects cannot be inferred from local state. Review the run and its
external system before taking an explicit recovery action. Completed run IDs,
artifacts, queued work, schedules, and configuration are expected to remain in
the existing runtime database and files.

## Database compatibility, backups, and rollback

Archive installation fails closed if the current database schema is newer
than the candidate supports or schema compatibility cannot be established. If
the candidate will migrate a populated database in place, stop the service and
create an explicit consistent backup first:

```sh
muxlio service stop
muxlio runtime backup --output /safe/path/muxlio-before-upgrade.tar.gz
scripts/install-archive.sh \
  --prefix "$HOME/.local/opt/muxlio" \
  --archive ./muxlio_1.2.3_darwin_arm64.tar.gz \
  --manifest ./muxlio_1.2.3_darwin_arm64.manifest.json \
  --backup /safe/path/muxlio-before-upgrade.tar.gz
```

The backup must pass the runtime backup verifier and match the database schema
being migrated. The installer does not silently restore an older database.
Rollback changes code only and is permitted only when the target release
reports schema support that includes the current database schema. If support
cannot be proven, rollback is refused. Never force a code rollback against an
unreadable or newer database. Restore an explicit backup only into a stopped,
separate runtime directory after reviewing the possible loss of state written
since that backup; recovery can discard those later runs, schedules, and
artifacts.

## Supported upgrade baseline

Release compatibility acceptance must start from the latest previous stable
release's immutable archive and verify that archive using its published
manifest and SHA-256 sidecar. It must seed state under the old release before
upgrading and compare run IDs, completed artifacts, queued work, schedules,
configuration, and user adapters after the upgrade. It must also include an
interrupted attempt and verify that uncertain external effects stay blocked.
The test prefix must be disposable and isolated; never run it against a
developer's service or data directory.

If no predecessor archive has been published yet, the release process needs a
pinned, documented historical source SHA known to build as its compatibility
baseline. Do not substitute an unpinned branch or silently skip baseline
coverage. A release must fail compatibility acceptance when neither a verified
predecessor archive nor the pinned first-release baseline is available. The
first shipped release should record that SHA alongside its release artifacts;
until then, no source SHA is implicitly supported as a baseline. The
manual [release-candidate pipeline](release-candidate.md) enforces this:
its upgrade-compatibility job builds the maintainer-supplied pinned
baseline commit and fails closed when none is supplied.

## Homebrew upgrade procedure

Homebrew installs the tested prebuilt archive once the stable formula is
published. Node.js is the runtime dependency. `brew install --HEAD` builds
from source and is a different path from that archive.

Stop the service before upgrading, then start it again. Muxlio's service
commands are the lifecycle; this formula does not use `brew services`.

```sh
brew tap Muxlio/muxlio https://github.com/Muxlio/muxlio
brew install Muxlio/muxlio/muxlio
muxlio service stop
brew upgrade Muxlio/muxlio/muxlio
muxlio service start
```

`muxlio service restart` is the stop-then-start when the installed files are
not changing. Check `muxlio doctor` and the service health endpoint after
startup. Do not point `scripts/install-archive.sh` or the self-updater at a
Homebrew prefix.
