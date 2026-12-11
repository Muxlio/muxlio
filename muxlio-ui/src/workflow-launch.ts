type WorkflowCatalogEntry = {
  digest: string;
  name?: string;
  createdAt?: string;
  retired?: boolean;
};

type WorkflowVersionBinding = {
  workflowId: string;
  current: boolean;
};

type RegisteredWorkflowVersion = WorkflowCatalogEntry & {
  irVersion?: string;
  workflows?: WorkflowVersionBinding[];
};

type WorkflowGroup = {
  key: string;
  workflowId: string;
  current: RegisteredWorkflowVersion;
  versions: RegisteredWorkflowVersion[];
};

function workflowVersionTimestamp(version: RegisteredWorkflowVersion) {
  // Registry timestamps are UTC. Preserve ordering within the same millisecond.
  return (version.createdAt || "").replace(
    /(?:\.(\d+))?Z$/,
    (_, fraction = "") => "." + fraction.padEnd(9, "0") + "Z",
  );
}

function compareWorkflowVersionsNewestFirst(
  a: RegisteredWorkflowVersion,
  b: RegisteredWorkflowVersion,
) {
  return (
    workflowVersionTimestamp(b).localeCompare(workflowVersionTimestamp(a)) ||
    a.digest.localeCompare(b.digest)
  );
}

function groupWorkflowVersions(
  versions: RegisteredWorkflowVersion[],
): WorkflowGroup[] {
  const sorted = versions.slice().sort(compareWorkflowVersionsNewestFirst);
  const groups = new Map<string, WorkflowGroup>();
  for (const version of sorted) {
    const bindings = version.workflows?.length
      ? version.workflows
      : [{ workflowId: "", current: false }];
    for (const { workflowId, current } of bindings) {
      const key = workflowId
        ? "id:" + workflowId
        : version.name
          ? "name:" + version.name
          : "digest:" + version.digest;
      const group = groups.get(key);
      if (!group) {
        groups.set(key, {
          key,
          workflowId,
          current: version,
          versions: [version],
        });
        continue;
      }
      group.versions.push(version);
      if (current || (!workflowId && group.current.retired && !version.retired)) {
        group.current = version;
      }
    }
  }
  return [...groups.values()].sort(
    (a, b) =>
      compareWorkflowVersionsNewestFirst(a.current, b.current) ||
      a.key.localeCompare(b.key),
  );
}

function activeWorkflowVersionsFromGroups(groups: WorkflowGroup[]) {
  const versions = groups
    .map((group) => group.current)
    .filter((version) => !version.retired);
  return [
    ...new Map(versions.map((version) => [version.digest, version])).values(),
  ];
}

function workflowRunLabel(entry: WorkflowCatalogEntry, workflowId = "") {
  const name = entry.name || workflowId || "Unnamed";
  const parts = [name];
  if (workflowId && workflowId !== name) parts.push(workflowId);
  if (entry.createdAt) parts.push(date(entry.createdAt));
  return parts.join(" · ");
}
// WorkspaceCatalogEntry is defined in src/components/workspace-picker.ts.

function parseWorkflowRunInput(text: string) {
  const raw = text.trim();
  if (!raw) return { error: "Input must be a JSON value." };
  try {
    JSON.parse(raw);
  } catch {
    return { error: "Invalid JSON. Enter a complete JSON value." };
  }
  // Submit the trimmed source so literals (including large integers) stay exact.
  return { raw };
}

function renderPreflightPanel(result: Record<string, any>) {
  const parts = [
    renderNotice(
      `Preflight ${result.feasible ? "feasible" : "infeasible"} · ${result.workersChecked} workers checked`,
      { error: !result.feasible },
    ),
  ];
  const appendLines = (title: string, lines: string[] = []) => {
    if (!lines?.length) return;
    const items = lines
      .map((line) =>
        renderViewTemplate("markdown/blocks-li", [viewValue(esc(line))]),
      )
      .join("");
    parts.push(
      renderViewTemplate("workspace/preflight-section", [
        viewValue(esc(title)),
        viewValue(items),
      ]),
    );
  };
  if (result.workspaceError) appendLines("Workspace", [result.workspaceError]);
  if (result.workerError)
    appendLines("Worker registry", [
      "The coordinator could not read the worker registry.",
    ]);
  if (result.inputError) appendLines("Input schema", [result.inputError]);
  for (const issue of result.planIssues ?? []) {
    const where = [issue.subgraph, issue.nodeId].filter(Boolean).join(" · ");
    const head = [issue.severity, issue.code, where].filter(Boolean).join(" ");
    appendLines(
      "Plan",
      [`${head}: ${issue.message}`, issue.fix].filter(Boolean),
    );
  }
  for (const ex of result.executors ?? []) {
    const lines = [...(ex.blockingReasons ?? []), ...(ex.diagnostics ?? [])];
    appendLines(
      `${ex.executor} (${ex.subgraph} · ${ex.nodeIds.join(", ")})`,
      lines,
    );
  }
  appendLines("Verified checks", result.verified);
  appendLines("Unverified caveats", result.unverified);
  appendLines("Deferred checks", result.deferred);
  return parts.join("");
}

async function workflowRunFetch(path: string, init?: RequestInit) {
  const response = await uiFetch(path, init);
  if (!response.ok) {
    const data = await response.json().catch(() => null);
    throw Object.assign(
      new Error(
        response.status < 500
          ? data?.message || `HTTP ${response.status}`
          : `Coordinator request failed (HTTP ${response.status}).`,
      ),
      { status: response.status },
    );
  }
  return response;
}

function workflowRunPost(path: string, body: string, key?: string) {
  return workflowRunFetch(path, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      ...(key && { "Idempotency-Key": key }),
    },
    body,
  }).then((response) => response.json());
}

function workflowRunOption(value: string, label: string) {
  return renderViewTemplate("shared/select-option", [
    viewValue(esc(value)),
    viewValue(esc(label)),
  ]);
}

// Workspace preference logic lives in src/components/workspace-picker.ts
// (preferredWorkspaceId). The dialog still uses the select/manual layout
// defined in index.html so the existing HTML and tests are unchanged.

const workflowRunDialog =
  document.querySelector<HTMLDialogElement>("#runWorkflowModal")!;
const workflowRunVersion = workflowRunDialog.querySelector<HTMLSelectElement>(
  "#runWorkflowVersion",
)!;
const workflowRunEnvironmentProfile = workflowRunDialog.querySelector<HTMLSelectElement>("#runWorkflowEnvironmentProfile")!;
const workflowRunWorkspace = workflowRunDialog.querySelector<HTMLSelectElement>(
  "#runWorkflowWorkspace",
)!;
const workflowRunWorkspaceCatalog = workflowRunDialog.querySelector<HTMLElement>(
  "#runWorkflowWorkspaceCatalog",
)!;
const workflowRunWorkspaceManual = workflowRunDialog.querySelector<HTMLElement>(
  "#runWorkflowWorkspaceManual",
)!;
const workflowRunWorkspaceId = workflowRunDialog.querySelector<HTMLInputElement>(
  "#runWorkflowWorkspaceId",
)!;
const workflowRunWorkspaceSearch =
  workflowRunDialog.querySelector<HTMLInputElement>(
    "#runWorkflowWorkspaceSearch",
  );
const workflowRunWorkspaceStatus =
  workflowRunDialog.querySelector<HTMLElement>("#runWorkflowWorkspaceStatus");
const workflowRunWorkspaceHelp =
  workflowRunDialog.querySelector<HTMLElement>("#runWorkflowWorkspaceHelp");
const workflowRunInput =
  workflowRunDialog.querySelector<HTMLTextAreaElement>("#runWorkflowInput")!;
const workflowRunInputFields =
  workflowRunDialog.querySelector<HTMLFieldSetElement>("#runWorkflowInputFields")!;
const workflowRunInputJSON =
  workflowRunDialog.querySelector<HTMLDetailsElement>("#runWorkflowInputJSON")!;
const workflowRunInputError = workflowRunDialog.querySelector<HTMLElement>(
  "#runWorkflowInputError",
)!;
const workflowRunInputHelp = workflowRunDialog.querySelector<HTMLElement>(
  "#runWorkflowInputHelp",
)!;
const workflowRunInputGuide = workflowRunDialog.querySelector<HTMLElement>(
  "#runWorkflowInputGuide",
)!;
const workflowRunInputSchema =
  workflowRunDialog.querySelector<HTMLDetailsElement>("#runWorkflowInputSchema")!;
const workflowRunStatus =
  workflowRunDialog.querySelector<HTMLElement>("#runWorkflowStatus")!;
const workflowRunResult = workflowRunDialog.querySelector<HTMLElement>(
  "#runWorkflowPreflight",
)!;
const workflowRunPreflightButton =
  workflowRunDialog.querySelector<HTMLButtonElement>(
    "#runWorkflowPreflightBtn",
  )!;
const workflowRunStartButton =
  workflowRunDialog.querySelector<HTMLButtonElement>("#runWorkflowSubmitBtn")!;
const workflowRunCloseButtons =
  workflowRunDialog.querySelectorAll<HTMLButtonElement>(
    "[data-close-run-workflow]",
  );

let workflowRunSession = 0;
let workflowRunBusy: "preflight" | "start" | null = null;
let workflowRunCatalogLoading = false;
let workflowRunInputRequest: AbortController | null = null;
let workflowRunCatalogRequest: AbortController | null = null;
let workflowRunOpener: HTMLElement | null = null;
const workflowRunKeys = new Map<string, string>();
const workflowRunDrafts = new Map<string, string>();
let workflowRunTextSchema: Record<string, any> | undefined;

function declaredWorkflowInputDefaults(schema: unknown, root = true): unknown {
  if (typeof schema !== "object" || schema === null || Array.isArray(schema))
    return undefined;
  const { properties, required, type, default: value } =
    schema as Record<string, unknown>;
  if (Object.hasOwn(schema, "default")) return value;
  const acceptsObject =
    type === undefined || type === "object" ||
    (Array.isArray(type) && type.includes("object"));
  if (!acceptsObject || typeof properties !== "object" ||
      properties === null || Array.isArray(properties))
    return undefined;
  const defaults = Object.fromEntries(
    Object.entries(properties)
      .map(([name, field]) => [name, declaredWorkflowInputDefaults(field, false)] as const)
      .filter(([, value]) => value !== undefined),
  );
  // A nested object can add requirements that were absent while it was omitted.
  if (!root && Array.isArray(required) && required.some(name => !Object.hasOwn(defaults, name)))
    return undefined;
  return Object.keys(defaults).length ? defaults : undefined;
}

function workflowInputIsDate(field: Record<string, any>) {
  return field.format === "date" ||
    (field.type === "string" && field.pattern === String.raw`^\d{4}-\d{2}-\d{2}$`);
}

function renderWorkflowTextFields() {
  const schema = workflowRunTextSchema;
  workflowRunInputFields.hidden = true;
  if (!schema) return false;
  const input = JSON.parse(parseWorkflowRunInput(workflowRunInput.value).raw ?? "null");
  if (!input || typeof input !== "object" || Array.isArray(input) ||
      Object.entries(input).some(([key, value]) =>
        !Object.hasOwn(schema.properties, key) || typeof value !== "string"
      )) return false;

  workflowRunInputFields.querySelector("div")!.innerHTML = Object.entries(
    schema.properties as Record<string, any>,
  ).map(([name, field]) =>
    renderViewTemplate("workspace/run-workflow-text-input", [
      esc(field.title || name),
      schema.required?.includes(name) ? " (required)" : " (optional)",
      esc(name),
      workflowInputIsDate(field) ? "date" : "text",
      esc(Object.hasOwn(input, name) ? input[name] : ""),
      field.description ? "" : " hidden",
      esc(field.description),
    ])
  ).join("");
  workflowRunInputFields.hidden = false;
  return true;
}

function workflowInputFieldGuide(
  name: string,
  field: Record<string, any>,
  required: boolean,
  stringify: (value: unknown, indent?: number) => string,
) {
  const dateOnly = workflowInputIsDate(field);
  const types = [field.type].flat().filter(type => typeof type === "string");
  const typeLabel = dateOnly ? "date (YYYY-MM-DD)" : types.join(" or ") || "JSON value";
  const description = typeof field.description === "string"
    ? renderViewTemplate("shared/paragraph", [esc(field.description)])
    : "";
  let example: unknown;
  if (Array.isArray(field.examples) && field.examples.length) example = field.examples[0];
  else if (Object.hasOwn(field, "const")) example = field.const;
  else if (Array.isArray(field.enum) && field.enum.length) example = field.enum[0];
  const entry = example === undefined ? "" : renderViewTemplate(
    "workspace/run-workflow-input-example",
    [esc(stringify({ [name]: example }, 0))],
  );
  return renderViewTemplate("workspace/run-workflow-input-field", [
    esc(name),
    `${required ? "Required" : "Optional"} · ${esc(typeLabel)}`,
    description,
    entry,
  ]);
}

function showWorkflowInputGuide(
  schema: Record<string, any>,
  stringify: (value: unknown, indent?: number) => string,
) {
  const properties = schema?.properties ?? {};
  const required = new Set<string>(Array.isArray(schema?.required) ? schema.required : []);
  const names = [...new Set([...Object.keys(properties), ...required])];
  if (names.length) {
    workflowRunInputGuide.innerHTML = names.map(name =>
      workflowInputFieldGuide(
        name,
        Object.hasOwn(properties, name) ? properties[name] || {} : {},
        required.has(name),
        stringify,
      )
    ).join("");
    workflowRunInputGuide.hidden = false;
    workflowRunInputHelp.textContent = required.size
      ? "Include required fields in the JSON. Add optional fields as needed."
      : "Add any of these fields to set a value. You can leave optional fields out.";
  } else {
    workflowRunInputHelp.textContent = typeof schema?.type === "string"
      ? `Enter a JSON value of type ${schema.type}.`
      : schema == null ? "" : "Edit the JSON to set the workflow input.";
  }
}

async function loadWorkflowRunInput() {
  cancelWorkflowRunInputLoad();
  const digest = workflowRunVersion.value;
  const draft = workflowRunDrafts.get(digest);
  workflowRunInput.value = draft ?? "{}";
  workflowRunTextSchema = undefined;
  workflowRunInputFields.hidden = true;
  workflowRunInputJSON.open = true;
  workflowRunInputGuide.hidden = true;
  workflowRunInputSchema.hidden = true;
  workflowRunInputSchema.open = false;
  workflowRunInputHelp.textContent = digest ? "Loading workflow input schema…" : "";
  if (!digest) {
    syncWorkflowRunControls();
    return;
  }
  const request = new AbortController();
  workflowRunInputRequest = request;
  syncWorkflowRunControls();
  try {
    const response = await workflowRunFetch(
      `/v1/workflow-versions/${encodeURIComponent(digest)}`,
      { signal: AbortSignal.any([request.signal, AbortSignal.timeout(5000)]) },
    );
    const text = await response.text();
    if (workflowRunInputRequest !== request) return;
    const plan = MuxlioJson.parseJsonForExactCopy(text);
    const { inputSchema } = plan.value;
    const defaults = declaredWorkflowInputDefaults(inputSchema);
    if (defaults !== undefined && !workflowRunDrafts.has(digest))
      workflowRunInput.value = plan.stringify(defaults);
    if (inputSchema !== undefined && inputSchema !== null) {
      workflowRunInputSchema.querySelector("pre")!.textContent =
        plan.stringify(inputSchema);
      workflowRunInputSchema.hidden = false;
    }
    const properties: Record<string, any> = inputSchema?.properties ?? {};
    const fields = Object.values(properties);
    if (inputSchema?.type === "object" && inputSchema.additionalProperties === false &&
        fields.length && fields.every(field => field?.type === "string" &&
          !field.enum && !Object.hasOwn(field, "const"))) {
      workflowRunTextSchema = inputSchema;
    }
    if (renderWorkflowTextFields()) {
      workflowRunInputJSON.open = false;
      workflowRunInputHelp.textContent = "";
    } else {
      showWorkflowInputGuide(inputSchema, plan.stringify);
    }
  } catch {
    if (workflowRunInputRequest !== request) return;
    workflowRunInputHelp.textContent = "Input schema unavailable. You can enter JSON manually.";
  } finally {
    if (workflowRunInputRequest === request) {
      workflowRunInputRequest = null;
      syncWorkflowRunControls();
    }
  }
}

function setWorkflowRunStatus(message: string, error = false) {
  workflowRunStatus.className = error ? "notice error" : "subtle";
  workflowRunStatus.setAttribute("role", error ? "alert" : "status");
  workflowRunStatus.textContent = message;
}

function selectedWorkflowRunWorkspace() {
  return workflowRunWorkspaceManual.hidden
    ? workflowRunWorkspace.value
    : workflowRunWorkspaceId.value.trim();
}

function syncWorkflowRunControls() {
  const { raw, error } = parseWorkflowRunInput(workflowRunInput.value);
  workflowRunInputError.textContent = error ?? "";
  workflowRunInput.setAttribute("aria-invalid", String(!!error));
  const busy = workflowRunBusy !== null;
  workflowRunVersion.disabled = busy;
  workflowRunWorkspace.disabled =
    busy || workflowRunCatalogLoading;
  workflowRunEnvironmentProfile.disabled = busy || workflowRunCatalogLoading;
  workflowRunWorkspaceId.readOnly = busy;
  workflowRunInput.readOnly = busy;
  workflowRunInputFields.disabled = busy;
  const ready =
    !!workflowRunVersion.value &&
    !workflowRunCatalogLoading &&
    !workflowRunInputRequest &&
    raw !== undefined;
  workflowRunPreflightButton.disabled = busy || !ready;
  workflowRunStartButton.disabled = busy || !ready;
  workflowRunStartButton.textContent =
    workflowRunBusy === "start" ? "Starting…" : "Start run";
  for (const button of workflowRunCloseButtons)
    button.disabled = workflowRunBusy === "start";
}

function resetWorkflowRunPreflight() {
  workflowRunResult.innerHTML = "";
}

function cancelWorkflowRunInputLoad() {
  workflowRunInputRequest?.abort();
  workflowRunInputRequest = null;
  workflowRunCatalogRequest?.abort();
  workflowRunCatalogRequest = null;
}

function cancelWorkflowRunForNavigation() {
  if (!workflowRunDialog.open) return;
  workflowRunSession++;
  workflowRunBusy = null;
  cancelWorkflowRunInputLoad();
  workflowRunDialog.close();
  const opener = workflowRunOpener;
  workflowRunOpener = null;
  if (opener?.isConnected) opener.focus();
  else document.getElementById("openRunWorkflow")?.focus();
  resetWorkflowRunPreflight();
  setWorkflowRunStatus("");
  syncWorkflowRunControls();
}

function closeWorkflowRunModal() {
  if (!workflowRunDialog.open || workflowRunBusy === "start") return;
  workflowRunSession++;
  workflowRunBusy = null;
  cancelWorkflowRunInputLoad();
  workflowRunDialog.close();
  // Workflow rows can be refreshed while the dialog is open.
  const opener = workflowRunOpener;
  workflowRunOpener = null;
  if (opener?.isConnected) opener.focus();
  else document.getElementById("openRunWorkflow")?.focus();
}

async function openWorkflowRunModal(
  versions: WorkflowCatalogEntry[],
  opener: HTMLElement,
  selectedDigest?: string,
) {
  if (workflowRunDialog.open) return;
  const session = ++workflowRunSession;
  workflowRunOpener = opener;
  const runnable = versions.filter((entry) => !entry.retired);
  workflowRunVersion.innerHTML = runnable
    .map((entry) => workflowRunOption(entry.digest, workflowRunLabel(entry)))
    .join("");
  if (selectedDigest) workflowRunVersion.value = selectedDigest;
  workflowRunCatalogLoading = true;
  workflowRunWorkspaceCatalog.hidden = false;
  workflowRunWorkspaceManual.hidden = true;
  workflowRunWorkspaceId.value = "";
  if (workflowRunWorkspaceSearch) {
    workflowRunWorkspaceSearch.value = "";
    workflowRunWorkspaceSearch.hidden = true;
    workflowRunWorkspaceSearch.oninput = null;
  }
  if (workflowRunWorkspaceStatus) {
    workflowRunWorkspaceStatus.textContent = "";
    workflowRunWorkspaceStatus.hidden = true;
  }
  workflowRunWorkspace.innerHTML = workflowRunOption("", "Loading workspaces…");
  workflowRunEnvironmentProfile.innerHTML = workflowRunOption("", "Loading profiles…");
  workflowRunDrafts.clear();
  resetWorkflowRunPreflight();
  setWorkflowRunStatus("");
  void loadWorkflowRunInput();
  workflowRunDialog.showModal();
  const catalogController = new AbortController();
  workflowRunCatalogRequest = catalogController;
  const timeout = AbortSignal.timeout(5000);
  const catalogSignal =
    typeof AbortSignal.any === "function"
      ? AbortSignal.any([catalogController.signal, timeout])
      : catalogController.signal;
  void (async () => {
    try {
      const response = await uiFetch("/v1/environment-profiles", {
        signal: catalogSignal,
      });
      if (!response.ok) throw Object.assign(new Error(`HTTP ${response.status}`), { status: response.status });
      const catalog = await response.json();
      if (session !== workflowRunSession) return;
      const profiles = Array.isArray(catalog.profiles) ? catalog.profiles : [];
      workflowRunEnvironmentProfile.innerHTML =
        workflowRunOption("", profiles.length ? "Use workflow or server default" : "No environment profiles are configured; the workflow or server default will be used.") +
        profiles.map((profile: any) => workflowRunOption(String(profile.name), `${profile.name} · ${profile.runtime} · ${profile.activeCount}/${profile.maxConcurrent} active`)).join("");
    } catch (error) {
      if ((error as Error).name === "AbortError" || session !== workflowRunSession) return;
      const status = (error as { status?: number }).status;
      workflowRunEnvironmentProfile.innerHTML = workflowRunOption(
        "",
        status === 401 || status === 403
          ? "Profile list is not accessible with the current credential."
          : "Profile catalog unavailable; the workflow or server default will be used.",
      );
    }
  })();
  try {
    const result = await fetchWorkspaceCatalog(catalogSignal);
    if (session !== workflowRunSession) return;
    if (result.kind === "ok") {
      workflowRunWorkspace.innerHTML = renderWorkspaceOptions(result.workspaces);
      const preferred = preferredWorkspaceId(result.workspaces);
      if (preferred) workflowRunWorkspace.value = preferred;
      if (workflowRunWorkspaceSearch) {
        workflowRunWorkspaceSearch.hidden = false;
        bindWorkspaceSearch(
          workflowRunWorkspace,
          workflowRunWorkspaceSearch,
          workflowRunWorkspaceStatus,
          result.workspaces,
        );
      }
    } else if (result.kind === "empty") {
      workflowRunWorkspace.innerHTML = renderWorkspaceOptions([]);
      if (workflowRunWorkspaceStatus) {
        workflowRunWorkspaceStatus.textContent =
          "No workspaces are configured in the catalog. The workflow or server default will be used.";
        workflowRunWorkspaceStatus.hidden = false;
      }
    } else {
      // Unauthorized or temporarily unavailable: fall back to manual entry.
      workflowRunWorkspaceCatalog.hidden = true;
      workflowRunWorkspaceManual.hidden = false;
      if (workflowRunWorkspaceHelp) {
        workflowRunWorkspaceHelp.textContent =
          result.kind === "unauthorized"
            ? "Workspace list is not accessible with the current credential."
            : "Workspace list is temporarily unavailable. Enter a workspace ID if needed.";
      }
    }
  } catch {
    if (session !== workflowRunSession) return;
    workflowRunWorkspaceCatalog.hidden = true;
    workflowRunWorkspaceManual.hidden = false;
    if (workflowRunWorkspaceHelp) {
      workflowRunWorkspaceHelp.textContent =
        "Workspace list is temporarily unavailable. Enter a workspace ID if needed.";
    }
  }
  if (workflowRunCatalogRequest === catalogController) {
    workflowRunCatalogRequest = null;
  }
  workflowRunCatalogLoading = false;
  syncWorkflowRunControls();
}

function workflowRunRequestError(error, step: "preflight" | "start") {
  if (error.status === 410 || error.status === 404) {
    workflowRunVersion.selectedOptions[0].disabled = true;
    workflowRunVersion.selectedIndex = -1;
    workflowRunInputFields.hidden = true;
    workflowRunInputGuide.hidden = true;
    workflowRunInputSchema.hidden = true;
    workflowRunInputHelp.textContent = "";
    resetWorkflowRunPreflight();
    setWorkflowRunStatus(
      "This workflow version is no longer registered. Choose another version.",
      true,
    );
  } else if (error.status === 409) {
    setWorkflowRunStatus(
      "The submission conflicts with an existing request. Check Runs before starting a new submission.",
      true,
    );
    resetWorkflowRunPreflight();
  } else if (error.status === 401 || error.status === 403) {
    setWorkflowRunStatus(
      step === "preflight"
        ? "This credential cannot preflight the selected workflow."
        : "This credential cannot start the selected workflow.",
      true,
    );
  } else {
    setWorkflowRunStatus(error.message || "Coordinator request failed.", true);
  }
}

async function runWorkflowPreflight() {
  if (workflowRunPreflightButton.disabled) return;
  const session = workflowRunSession;
  const digest = JSON.stringify(workflowRunVersion.value);
  const workspace = JSON.stringify(selectedWorkflowRunWorkspace());
  const environmentProfile = workflowRunEnvironmentProfile.value;
  const environment = environmentProfile
    ? `,"environmentProfile":${JSON.stringify(environmentProfile)}`
    : "";
  const { raw } = parseWorkflowRunInput(workflowRunInput.value);
  workflowRunBusy = "preflight";
  resetWorkflowRunPreflight();
  setWorkflowRunStatus("Running preflight…");
  syncWorkflowRunControls();
  try {
    const result = await workflowRunPost(
      "/v1/runs/preflight",
      `{"planDigest":${digest},"workspaceId":${workspace}${environment},"input":${raw}}`,
    );
    if (session !== workflowRunSession) return;
    if (
      typeof result?.feasible !== "boolean" ||
      !Number.isInteger(result.workersChecked)
    )
      throw new Error(
        "The coordinator returned an invalid preflight response.",
      );
    workflowRunResult.innerHTML = renderPreflightPanel(result);
    setWorkflowRunStatus("");
  } catch (error) {
    if (session === workflowRunSession)
      workflowRunRequestError(error, "preflight");
  } finally {
    if (session === workflowRunSession) {
      workflowRunBusy = null;
      syncWorkflowRunControls();
    }
  }
}

async function submitWorkflowRun() {
  if (workflowRunStartButton.disabled) return;
  const session = workflowRunSession;
  const { raw } = parseWorkflowRunInput(workflowRunInput.value);
  const digest = JSON.stringify(workflowRunVersion.value);
  const workspace = JSON.stringify(selectedWorkflowRunWorkspace());
  const environmentProfile = workflowRunEnvironmentProfile.value;
  const environment = environmentProfile
    ? `,"environmentProfile":${JSON.stringify(environmentProfile)}`
    : "";
  const body = `{"planDigest":${digest},"workspaceId":${workspace}${environment},"input":${raw}}`;
  let key = workflowRunKeys.get(body);
  if (!key) {
    key = newID();
    workflowRunKeys.set(body, key);
  }
  workflowRunBusy = "start";
  setWorkflowRunStatus("Submitting run…");
  syncWorkflowRunControls();
  try {
    const result = await workflowRunPost("/v1/runs", body, key);
    if (session !== workflowRunSession) return;
    if (typeof result?.runId !== "string" || !result.runId.trim())
      throw new Error(
        "The coordinator returned no run ID. Retry to confirm the submission.",
      );
    workflowRunKeys.delete(body);
    workflowRunBusy = null;
    closeWorkflowRunModal();
    navigateTo(`/runs/${encodeURIComponent(result.runId)}`);
  } catch (error) {
    if (session !== workflowRunSession) return;
    // Keep the same key after an ambiguous response, including across reopens.
    if (
      error.status >= 400 &&
      error.status < 500 &&
      error.status !== 408 &&
      error.status !== 409 &&
      error.status !== 429
    )
      workflowRunKeys.delete(body);
    workflowRunRequestError(error, "start");
  } finally {
    if (session === workflowRunSession) {
      workflowRunBusy = null;
      syncWorkflowRunControls();
    }
  }
}

for (const button of workflowRunCloseButtons)
  button.addEventListener("click", closeWorkflowRunModal);
workflowRunDialog.addEventListener("cancel", (event) => {
  event.preventDefault();
  closeWorkflowRunModal();
});
workflowRunVersion.addEventListener("change", () => {
  void loadWorkflowRunInput();
  workflowRunEdited();
});
workflowRunWorkspace.addEventListener("change", workflowRunEdited);
workflowRunEnvironmentProfile.addEventListener("change", workflowRunEdited);
workflowRunWorkspaceId.addEventListener("input", workflowRunEdited);
workflowRunInputFields.addEventListener("input", event => {
  const field = event.target as HTMLInputElement;
  const input = JSON.parse(workflowRunInput.value);
  if (field.value === "") delete input[field.name];
  else Object.defineProperty(input, field.name, {
    value: field.value, enumerable: true, configurable: true, writable: true,
  });
  workflowRunInput.value = JSON.stringify(input, null, 2);
  saveWorkflowRunInput();
});
workflowRunInput.addEventListener("input", () => {
  renderWorkflowTextFields();
  saveWorkflowRunInput();
});
workflowRunPreflightButton.addEventListener("click", runWorkflowPreflight);
workflowRunStartButton.addEventListener("click", submitWorkflowRun);

function saveWorkflowRunInput() {
  workflowRunDrafts.set(workflowRunVersion.value, workflowRunInput.value);
  workflowRunEdited();
}

function workflowRunEdited() {
  resetWorkflowRunPreflight();
  setWorkflowRunStatus("");
  syncWorkflowRunControls();
}
