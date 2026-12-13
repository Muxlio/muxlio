# Release candidates

The `Release candidate` workflow (`.github/workflows/release.yml`) builds
and validates one release candidate from one reviewed commit. It is
**manually dispatched only**, defaults to a **dry run**, and is read-only:
every job runs with `contents: read`, no release secrets are used, and the
workflow never creates a tag, a GitHub release, a formula commit, or any
other change to `main`. Publication is the validated bundle artifact it
uploads at the end; tagging and Homebrew formula updates remain separate,
manual maintainer steps after inspecting that bundle.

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
non-dry-run candidate. Both modes create no tags, releases, or external
writes beyond CI artifacts — the difference is only the `dryRun` flag
recorded in the candidate manifest.

Inputs:

| Input | Meaning |
| --- | --- |
| `candidate_ref` | Reviewed commit SHA or ref. It must already be an ancestor of `origin/main`; the workflow re-checks ancestry at dispatch time and pins the resolved full SHA for every later job. Branch names, short SHAs, and `HEAD` are accepted only if they resolve to a commit on `main`. |
| `dry_run` | Defaults to `true`. Recorded in the candidate manifest and checked by the publish gate. |
| `upgrade_baseline_commit` | Optional older full SHA on `main` (ancestor of the candidate, not the candidate itself). The upgrade-compatibility job builds it into an older installed prefix and upgrades that prefix with the candidate archive. Without it the upgrade job fails closed — see [below](#upgrade-baseline-required-for-publication). |
| `real_agent_acceptance` | Defaults to `false`. When `true`, an additional optional job runs the authenticated real-agent suite on the dedicated self-hosted runner. It never gates publication and is not needed for a candidate to pass. |

## What the pipeline does

1. **Resolve** (`scripts/release-candidate.sh resolve`) — verifies the
   candidate is on `origin/main`, pins its full SHA, reads `VERSION` at
   that commit, validates the matching `CHANGELOG.md` release heading
   (for example `## 1.2.3`), records prerelease status (the version has a
   `-prerelease` part before any `+build` metadata), and rejects:
   - candidates not on protected `main`,
   - an existing `v<VERSION>` tag at the candidate (duplicate) or at any
     other commit (conflict),
   - a candidate already tagged with a different version.
   
   It writes `candidate-manifest.json` with the commit, main SHA,
   version, tag, prerelease and dry-run flags, upgrade baseline, and the
   four platform targets. The manifest is uploaded as
   `muxlio-candidate-<version>-<commit>-manifest`.

2. **TypeScript and Go checks** — re-run the CI command sequences at the
   exact pinned SHA via `scripts/release-ci-checks.sh` (`typescript`:
   dependency install, release-version and release-candidate fixture
   tests, workspace build/test, packaging and release-acceptance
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
   (checkout v4, setup-go v5, setup-node v4, upload-artifact v4, and
   download-artifact v4), so a moved action tag cannot change a run.
   Archives are uploaded with candidate-bound names, for example
   `muxlio_1.2.3_darwin_arm64_<full-sha>`.

4. **Release acceptance** — per platform, downloads that archive and
   runs `scripts/release-acceptance.sh` against the exact downloaded
   bytes with the expected candidate commit and version pinned. A
   per-platform report artifact is uploaded either way.

5. **Upgrade compatibility** — per platform, extracts the candidate
   archive, builds the pinned baseline commit into an older prefix, and
   runs the installed-product suite with that prefix as the upgrade
   source (`scripts/release-ci-checks.sh upgrade`). State seeded under
   the baseline must survive the upgrade to the candidate archive; see
   [Packaged release upgrades](release-upgrade.md).

6. **Publish gate** — runs only if every mandatory job above succeeded.
   `scripts/release-candidate.sh verify-candidate` re-checks the
   candidate manifest against all four archives: exactly one archive,
   manifest, and matching `.sha256` sidecar per platform, each
   per-platform manifest naming the candidate version and commit, and no
   unexpected archives. A missing platform, a checksum mismatch, or any
   earlier failed check blocks this job and therefore publication. On
   success it uploads the final bundle as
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
upgrade job. If you dispatch without one, the upgrade-compatibility job
fails with `no pinned baseline prefix supplied` and the publish gate
stays blocked — deliberately, rather than pretending a same-version
reinstall is cross-version evidence. Dispatch again with an older SHA on
`main` (for example the previous release's commit) as the baseline.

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

## After the bundle passes

Publication beyond the candidate bundle is manual. Inspect the bundle,
then follow the existing release steps — for example
`scripts/release-formula.sh <version>` tags and updates the Homebrew
formula from a maintainer's checkout. The release workflow itself never
does this, in dry-run or otherwise.

## Local checks

The scripts and workflow contract are covered by fixture tests that need
no GitHub access:

```sh
npm run test:release-candidate
npm run test:release-version
```
