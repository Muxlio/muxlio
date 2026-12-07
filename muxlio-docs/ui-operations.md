# Follow your workflows

--8<-- "snippets/root-context.md"

Port layout: [Setup defaults](service.md#setup-defaults). After
`muxlio service start`, open **`http://127.0.0.1:7600/`**. If Muxlio runs on
another machine, use SSH port forwarding to its loopback address, or the HTTPS
address of its authenticated browser gateway.

## Find a run

Use **Run history** to find your workflow and filter by state. Open it to see
its current status, inputs, outputs, and any error.

## See what is happening

The run view brings the execution graph, attempts, events, logs, and artifacts
together. Use **Live** to follow output while steps run. Open artifacts to inspect
the files and reports produced by the workflow.

A successful step has saved outputs. A failed or paused run needs attention:
read its error and latest logs before deciding what to do next.

## Launch a workflow

Open **Workflows** and select **Run workflow** or a row's **Run** button to
open the launch dialog. To run an older active version, open **History** and
select its **Run** button. Confirm the selected version, edit the JSON input if
needed, and select **Start run**. The input starts at `{}`.

The launch dialog preselects a workspace when it can:

- **One authorized workspace** — that workspace is selected automatically.
- **Several workspaces** — `default` is selected when it appears in the catalog
  (typical single-checkout installs). Otherwise the dialog uses the Run history
  **workspace** filter when that ID is still authorized.
- **No match** — choose a workspace or use the workflow or server default.

When the workspace list is unavailable, you can enter a known workspace ID or
leave it blank to let the coordinator resolve the workspace for the run.

For example, if your workstation and the `sbx` Docker worker both offer Codex,
choose `localhost` for the host checkout or `sandbox` for the Docker checkout.
The workflow can use the same `agent/codex` executor in either place. [Host and sandbox example](docker-sandbox.md#choose-a-worker-by-workspace)

Select **Preflight** if you want to check the plan, workspace binding, input
schema, and worker availability before starting. The dialog shows diagnostics
and unverified checks. When the coordinator accepts a submission, the dashboard
opens the run. If a submission response is lost, retry the same version,
workspace, and JSON in the same dashboard tab to reuse its submission key.

Retired versions do not appear in the launch dialog or row **Run** actions.

## Manage registered versions

The **Workflows** table shows one row per workflow with the selected plan's IR
version and digest. Named workflows show their published current version. Plans
registered directly are grouped by name and show the newest active version, or
the newest retired version if none are active. Open **History** to see the other
registered versions and their actions.

- **Retire** — confirms, then retires the version so new runs cannot pin it.
  The action is available on active versions that are not current for a named
  workflow. Requires `workflows:register`.
- **Pin plan** / **Unpin plan** — adds or removes a retention pin on the plan
  bytes so automatic cleanup keeps them longer. Requires retention API access.

Operators can also retire versions with `DELETE /v1/workflow-versions/<digest>` as
described in the [MCP guide](mcp.md#save-and-start-a-registered-workflow).

## Add items to a running workflow

Open a run that declares an appendable collection. Its collection panel shows
the accepted items in order and whether the collection is open. Select **Add item**,
enter JSON that matches the displayed **Item schema**, and choose **Submit item**.
An item with a new ID joins the queue in acceptance order. Select **Close collection**
to finish accepting items and let the queued work drain. These actions require
the `inputs` permission for the run.

For example, the live feature recipe exposes a **features** collection. Submit
`{"id":"next-feature","feature":"Describe the next change"}` to add work on the
current batch branch. That collection closes after 15 minutes without pending
work. [Docker Sandbox example](docker-sandbox.md#run-two-features-on-the-same-branch)

## Take the next action

Pause or cancel a run when needed. Resume a paused run when it is ready to
continue. Retry a failed run after fixing its cause; completed steps are preserved.
If an operation's external outcome is uncertain, inspect it under **Operations**
and resolve it with evidence before retrying.

**Workers** shows which machines and executors are available. **Automation**
manages schedules and webhooks. **Retention** controls which execution data stays
protected from cleanup.

The UI defaults to local operator access. Remote browser hosting requires HTTPS
and an authenticated gateway that supplies each user's scoped credential. Read
the [execution security guide](architecture/execution-security.md#remote-web-and-mcp-access)
before exposing it remotely. API fields and operational details are in the
[operations reference](architecture/operations-reference.md).

## Browser links and analytics

UI pages use normal paths such as `/runs`, `/runs/<run-id>`, and `/analytics`.
These links support direct loading, refresh, and browser back/forward navigation.
Existing hash bookmarks are replaced with their path equivalent when opened.
Analytics filters and chart selections are preserved in the URL query string.

Analytics shows reported usage, trends, executor activity, and timing/retry
breakdowns. Select a chart bar or **View attempts** to open a titled panel of
matching records. **Open run** opens the run workbench; the step link opens its
transcript. Closing the panel or pressing Escape returns to the chart without
reloading the dataset. Advanced state, executor, and timezone filters are under
**More filters**. Reported subtotals retain their coverage and do not imply
complete consumption when some measurements are missing.
