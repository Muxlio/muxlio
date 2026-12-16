# Release candidates

The `Release candidate` workflow (`.github/workflows/release.yml`) builds
and validates one release candidate from one reviewed commit. It is
**manually dispatched only**, defaults to a **dry run**, and keeps all
validation/build jobs read-only. When dispatched from `main` with
`dry_run=false`, a separate `publish-release` job waits for every required
acceptance result and approval in the protected `release` environment. That
job rechecks the candidate and exact saved archive bytes, creates
attestations, and publishes an immutable release. Homebrew formula updates
run only after that publication, from the published release manifest, and
land through a pull request.

Version preparation stays an ordinary reviewed pull request that updates
`VERSION`, `CHANGELOG.md`, and the Go fallback versions together (see the
versioning policy in `CHANGELOG.md`). Nothing in CI prepares or pushes a
version bump.

## Dispatching a candidate

Pick the reviewed commit on protected `main` first, then dispatch from
`main`:

```sh
git fetch origin
git log --oneline origin/main -5   # choose the full SHA to release

gh workflow run release.yml --ref main \
  -f candidate_ref=<full-40-char-sha-on-main> \
  -f dry_run=true \
  -f upgrade_baseline_commit=<older-full-sha-on-main> \
  -f real_agent_acceptance=false
```

In the GitHub UI (Actions → Release candidate → Run workflow), choose
`main` as the branch and fill in the same inputs. `dry_run` defaults to
`true`; leave it there unless you intentionally want the run recorded as a
non-dry-run candidate. With `dry_run=true`, the run only creates CI
artifacts. With `dry_run=false`, successful mandatory checks make the
protected publication job eligible; a configured environment reviewer must
approve it before it can create a tag or release.

Inputs:

| Input | Meaning |
| --- | --- |
| `candidate_ref` | Reviewed commit SHA or ref. It must already be an ancestor of `origin/main`; the workflow re-checks ancestry at dispatch time and pins the resolved full SHA for every later job. Branch names, short SHAs, and `HEAD` are accepted only if they resolve to a commit on `main`. |
| `dry_run` | Defaults to `true`. Recorded in the candidate manifest and checked by the publish gate. |
| `upgrade_baseline_commit` | Required full SHA of an older ancestor of the candidate on `main`. The upgrade-compatibility job builds it into an installed prefix and upgrades that prefix with the candidate archive. See [baseline requirements](#upgrade-baseline-required-for-publication). |
| `real_agent_acceptance` | Defaults to `false`. When `true`, an additional optional job runs the authenticated real-agent suite on the dedicated self-hosted runner. It never gates publication and is not needed for a candidate to pass. |

## What the pipeline does

1. **Resolve** (`scripts/release-candidate.sh resolve`) — verifies the
   candidate is on `origin/main`, pins its full SHA, reads `VERSION` at
   that commit, validates the matching `CHANGELOG.md` release heading
   (for example `## 1.2.3`), records prerelease status (the version has a
   `-prerelease` part before any `+build` metadata), and rejects:
   - candidates not on protected `main`,
   - an existing `v<VERSION>` tag at any other commit (conflict), or a
     candidate already tagged with a different version. (A `v<VERSION>`
     tag already at the exact candidate is recorded for safe
   resume/idempotent re-runs; publication planning re-verifies it.)

   It writes `candidate-manifest.json` with the commit, main SHA,
   version, tag, prerelease and dry-run flags, upgrade baseline, and the
   four platform targets. The manifest is uploaded as
   `muxlio-candidate-<version>-<commit>-manifest`.

2. **TypeScript and Go checks** — re-run the CI command sequences at the
   exact pinned SHA via `scripts/release-ci-checks.sh` (`typescript`:
   dependency install, release-version, release-candidate, and release-publication
   fixture tests, workspace build/test, packaging and release-acceptance
   synthetic suites, UI tests; `go`: TypeScript build plus the adapters
   and core Go suites). The scripts fail if the checkout HEAD is not the
   pinned candidate, so no unrelated passing `main` run is relied on.

3. **Build** — four native archives, one per platform, with
   `scripts/package-release.sh`. Runner labels are pinned to the
   architectures documented in GitHub's hosted-runner reference:

   | Platform | Runner label (architecture) |
   | --- | --- |
   | `darwin/arm64` | `macos-15` (arm64) |
   | `darwin/amd64` | `macos-15-intel` (Intel/x64) |
   | `linux/arm64` | `ubuntu-24.04-arm` (arm64) |
   | `linux/amd64` | `ubuntu-24.04` (x64) |

   The packaging script also refuses to build when the host does not
   match the target natively, so a wrong label fails instead of silently
   cross-compiling. Toolchains and actions are pinned to the versions
   already used by CI (Go 1.26 and Node.js 22). Each GitHub Action is
   pinned to a full commit SHA corresponding to the documented major line
   (checkout v4, setup-go v5, setup-node v4, upload-artifact v4,
   download-artifact v4, and attest-build-provenance v2), so a moved
   action tag cannot change a run.
   Archives are uploaded with candidate-bound names, for example
   `muxlio_1.2.3_darwin_arm64_<full-sha>`.

4. **Release acceptance** — per platform, downloads that archive and
   runs `scripts/release-acceptance.sh` against the exact downloaded
   bytes with the expected candidate commit and version pinned. A
   per-platform report artifact is uploaded either way.

5. **Upgrade compatibility** — per platform, extracts the candidate
   archive, builds the pinned baseline commit into an older prefix, and
   seeds runtime state in a disposable copy. The suite runs
   `muxlio upgrade --archive` with the downloaded archive, checks
   preserved runs, artifacts, and configuration, and verifies that
   rollback succeeds only when the baseline reports a compatible
   schema. See
   [Packaged release upgrades](release-upgrade.md).

6. **Publish gate** — runs only if every mandatory job above succeeded.
   `scripts/release-candidate.sh verify-candidate` re-checks the
   candidate manifest against all four archives: exactly one archive,
   manifest, and matching `.sha256` sidecar per platform, each
   per-platform manifest naming the candidate version and commit, and no
   unexpected archives. A missing platform, a checksum mismatch, or any
   earlier failed check blocks this job and therefore publication. A dry run
   also assembles the release assets locally, including checksums and SBOMs,
   using the same assembly code as publication. On success it uploads the final bundle as
   `muxlio-release-candidate-<version>-<full-sha>`, containing the
   candidate manifest, the four archives with manifests and checksums,
   and the acceptance/upgrade reports.

All dispatches share one concurrency group
(`release-candidate`, `cancel-in-progress: false`), so release runs never
overlap or cancel each other. GitHub does not promise that queued runs
execute in dispatch order, and this pipeline does not assume they do:
every run carries its own pinned SHA and candidate-bound artifact names
from resolution to publication.

## Inspecting a run and its artifacts

```sh
# List recent candidate runs
gh run list --workflow release.yml

# Watch one run, or read a single job's log after the fact
gh run watch <run-id>
gh run view <run-id> --log-failed

# Download the validated candidate bundle
gh run download <run-id> \
  --name muxlio-release-candidate-<version>-<full-sha> \
  --dir ./candidate

# Or download just one platform archive from a run
gh run download <run-id> \
  --name muxlio_<version>_<os>_<arch>_<full-sha> \
  --dir ./candidate/platform
```

Verify a downloaded bundle locally before using it:

```sh
cd ./candidate/muxlio-release-candidate-<version>-<full-sha>
cat candidate-manifest.json
shasum -a 256 -c muxlio_<version>_<os>_<arch>.tar.gz.sha256

MUXLIO_EXPECTED_COMMIT=<full-sha> \
MUXLIO_EXPECTED_VERSION="<version>" \
bash scripts/release-acceptance.sh \
  muxlio_<version>_<os>_<arch>.tar.gz \
  muxlio_<version>_<os>_<arch>.manifest.json
```

The run summary on the `resolve` and `publish-candidate` jobs also shows
the candidate manifest and the exact artifact name to download.

## Upgrade baseline required for publication

Cross-version compatibility needs a real older baseline (see
[Supported upgrade baseline](release-upgrade.md#supported-upgrade-baseline)).
This workflow takes that baseline as the pinned
`upgrade_baseline_commit` source SHA above and builds it natively in the
upgrade job. Both dry runs and publication runs require this input.
Candidate resolution rejects a blank baseline before the build matrix starts.
Use the previous release's commit when available.

## Optional real-agent acceptance

Setting `real_agent_acceptance=true` adds one isolated job on the
dedicated `[self-hosted, macOS, muxlio-acceptance]` runner behind the
`client-acceptance` environment, using the operator-supplied
`MUXLIO_REAL_CLIENTS` secret and the candidate's macOS arm64 archive —
the same arrangement as the `Credentialed client acceptance` workflow.
It runs only from a maintainer's manual dispatch (this workflow has no
push or pull-request trigger, so untrusted PR code can never reach it),
it is off by default, the publish gate does not depend on it, and no
candidate requires paid APIs or agent CLI authentication to pass. Its
report artifact contains no transcripts.

## Protected publication, retries, and verification

Configure a GitHub environment named `release` with required reviewers (and
branch restrictions allowing `main`) before enabling publication. The
`publish-release` job runs only for this workflow dispatch on `main`, only
when the recorded candidate says `dryRun=false`, and only after `resolve`,
TypeScript, Go, all four platform builds, release acceptance, upgrade
compatibility, and candidate-bundle verification succeed. Write and
attestation permissions exist only on that job. The optional credentialed
real-agent job is not a required acceptance result and cannot publish by
itself.

The job downloads the candidate bundle from the same workflow run. If that
saved artifact has expired, publication fails explicitly; recover by running
the candidate pipeline again and validating a new candidate bundle. It never
rebuilds or combines archives during publication. It rechecks candidate SHA,
VERSION and changelog at that SHA, candidate manifest, platform inventory,
per-platform manifests, and SHA-256 sidecars. It then generates
`checksums.txt`, `release-manifest.json`, aggregate and per-platform
CycloneDX SBOMs for shipped Go and Node components, and GitHub build
provenance attestations for the exact four archive digests.

The publisher creates an annotated `v<VERSION>` tag at the candidate SHA
only after the acceptance gates pass. It uploads assets to a draft release,
checks remote names, sizes, and SHA-256 digests against the local manifest,
and publishes only when the draft is complete. An interrupted upload can be
retried with the same candidate and bytes; matching assets are skipped and
missing assets are uploaded. Any different tag target, release metadata,
manifest, or asset digest fails closed. An identical already-published
release is an idempotent success. Published releases and tags are never
moved, deleted, or overwritten; fix a post-release defect with a new patch.
SemVer prereleases are marked prerelease and explicitly do not become
`latest`.

Enable repository immutable releases in **Settings → Releases →
Enable release immutability**. A repository administrator can verify the
setting with `gh api repos/Muxlio/muxlio/immutable-releases --jq .enabled`.
The publisher stops if GitHub reports that the setting is disabled. It warns
if the workflow token lacks the Administration read permission needed to
verify it. The setting protects published tags and assets from changes.

Checksums establish **integrity**: they show that downloaded bytes match the
recorded bytes. They do not prove who built the bytes. Verify authenticity
with GitHub's attestation for each downloaded archive, for example:

```sh
shasum -a 256 -c checksums.txt
gh attestation verify ./muxlio_<version>_<os>_<arch>.tar.gz \
  -R Muxlio/muxlio --format json
```

Review the attestation's source repository, workflow identity, and source
commit against `release-manifest.json`; successful checksum verification
alone is not provenance verification. The release asset SBOMs describe
component inventory and likewise do not authenticate the archives. GitHub
artifact attestations are available for public repositories on current plans;
private or internal repositories require GitHub Enterprise Cloud. If this
repository cannot create attestations, the protected publication job fails
closed before release publication.

After publication, `scripts/release-formula.sh <version>` reads the published
`release-manifest.json`, `checksums.txt`, and GitHub release asset digests,
then prepares the Homebrew formula update for the tested prebuilt archives.
It does not create a tag or release, and it does not push. A separate
Homebrew formula workflow opens a pull request for that diff. The publisher
dispatches it after successful publication of a `MAJOR.MINOR.PATCH` release.
Rerun the dispatch job or start the Homebrew workflow manually if dispatch
fails after publication. Retrying an
older release does not downgrade a newer formula. The workflow's
`HOMEBREW_FORMULA_TOKEN` must be a fine-grained token or GitHub App token
that can open pull requests; the workflow does not push with `GITHUB_TOKEN`,
because that token cannot trigger required pull request checks.

## Local checks

The scripts and workflow contract are covered by fixture tests that need
no GitHub access:

```sh
npm run test:release-candidate
npm run test:release-version
npm run test:release-publish
```
