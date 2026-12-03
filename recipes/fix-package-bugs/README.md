# Find and fix package bugs

Context: [What Muxlio is](../../muxlio-docs/index.md#what-is-muxlio), [Setup defaults](../../muxlio-docs/service.md#setup-defaults).

This recipe walks through packages in a checkout, one at a time. Investigation
and review use `agent/any`, which lets Muxlio choose an eligible agent. Pi handles
verification repairs in a separate conversation for each package and resumes that
conversation on subsequent repairs when available.

1. **Find and fix.** The investigator inspects a package, fixes confirmed bugs,
   and writes a findings report. A package with no bugs stays unchanged.
2. **Review.** The reviewer checks the findings and diff, fixes any
   issues it finds, and writes a review report.
3. **Verify and repair.** Command checks run for the package and repository. If
   they fail, Pi gets up to 20 minutes per execution attempt to repair the
   failure, and the checks run again.
   After 10 failed attempts, the run pauses for inspection.
4. **Commit.** The recipe makes a local commit when there are changes. It never
   pushes. Then it moves to the next package.

Start Muxlio with a worker authorized to write to the checkout and with
[`agent/pi` enabled](../../muxlio-docs/adapters.md#native-cli-adapters-recommended-when-a-provider-cli-is-installed). From the root of that
checkout, with dependencies installed:

```sh
node recipes/fix-package-bugs/discover.mjs --out recipes/fix-package-bugs/input.json
muxlio check recipes/fix-package-bugs/workflow.ts
muxlio run recipes/fix-package-bugs/workflow.ts recipes/fix-package-bugs/input.json \
  --server http://127.0.0.1:7600 --json
```

The discovery script lists Go packages in both modules, npm workspaces, and the
UI. Edit `input.json` to choose the packages and their order. Each item needs a
unique `id`, a workspace-relative `path`, a `kind` (`go`, `npm`, or `ui`), and a
`target` used by its package checks. For example:

```json
{
  "packages": [
    { "id": "core-plan", "path": "muxlio-core", "kind": "go", "target": "./internal/plan" },
    { "id": "sdk", "path": "muxlio-sdk", "kind": "npm", "target": "@muxlio/sdk" }
  ]
}
```

Start with a clean checkout and run only one writer workflow in it. Check the
run's reports and diff before resuming a paused run. Command checks include the
package's tests (and Go vet or npm build), the repository build and tests, UI
tests and smoke checks, and both Go test suites. UI package tests run only once
per verification. Checks share a nine-minute budget, leaving time to write
`checks.json` before the task's ten-minute timeout. An exhausted budget fails
verification and marks unrun checks as skipped in the report. Running these
suites for every package can take time.

Validate the recipe without starting agents:

```sh
npm run build --workspace muxlio-recipes
npm test --workspace muxlio-recipes
```
