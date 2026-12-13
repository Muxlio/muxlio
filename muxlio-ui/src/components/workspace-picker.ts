type WorkspaceCatalogResult =
  | { kind: "ok"; workspaces: WorkspaceCatalogEntry[] }
  | { kind: "unauthorized" }
  | { kind: "unavailable"; message: string }
  | { kind: "empty" };

const workspaceDatalistSessions: Map<
  string,
  { seq: number; controller: AbortController }
> = new Map();

/** Fetch all workspace pages from the coordinator catalog. */
async function fetchWorkspaceCatalog(
  signal: AbortSignal,
): Promise<WorkspaceCatalogResult> {
  const workspaces: WorkspaceCatalogEntry[] = [];
  let offset = 0;
  while (true) {
    let response: Response;
    try {
      response = await uiFetch(`/v1/workspaces?limit=100&offset=${offset}`, {
        signal,
      });
    } catch (err) {
      if ((err as Error).name === "AbortError") throw err;
      return { kind: "unavailable", message: (err as Error).message };
    }
    if (response.status === 401 || response.status === 403) {
      return { kind: "unauthorized" };
    }
    if (!response.ok) {
      const data = await response.json().catch(() => ({}));
      return {
        kind: "unavailable",
        message:
          (data as Record<string, string>).message ||
          `HTTP ${response.status}`,
      };
    }
    const page = await response.json();
    workspaces.push(...(page.workspaces ?? []));
    if (!page.hasMore) break;
    if (
      !Number.isSafeInteger(page.nextOffset) ||
      page.nextOffset <= offset
    ) {
      return {
        kind: "unavailable",
        message: "The workspace catalog returned an invalid page.",
      };
    }
    offset = page.nextOffset;
  }
  if (!workspaces.length) return { kind: "empty" };
  return { kind: "ok", workspaces };
}

/**
 * Choose the workspace that should be pre-selected in a workspace picker.
 *
 * Priority:
 *   1. The active workspace filter (from the runs filter bar or the URL).
 *   2. A workspace named "default" (the reserved workspace).
 *   3. Empty, meaning "use workflow or server default": the coordinator
 *      resolves the reserved default workspace for an omitted workspaceId,
 *      so the picker never invents an explicit workspace the user did not
 *      choose when no default exists.
 */
function preferredWorkspaceId(workspaces: WorkspaceCatalogEntry[]): string {
  if (!workspaces.length) return "";
  const filterEl = document.getElementById(
    "workspaceFilter",
  ) as HTMLInputElement | null;
  const filter =
    filterEl?.value ||
    new URLSearchParams(currentRoute().split("?")[1] || "").get(
      "workspaceId",
    ) ||
    "";
  if (filter && workspaces.some((entry) => entry.workspaceId === filter))
    return filter;
  if (workspaces.some((entry) => entry.workspaceId === "default"))
    return "default";
  return "";
}

/**
 * Render the display label for a single workspace entry.
 *
 * Shows: canonical ID, alias(es), owning worker (if present), and status.
 * Worker availability is advisory — an offline worker does not make the
 * workspace unsuitable for future execution.
 */
function workspaceEntryLabel(entry: WorkspaceCatalogEntry): string {
  const parts: string[] = [entry.workspaceId];
  if (entry.aliases?.length) parts.push(...entry.aliases);
  const worker = entry.workerId || entry.ownerWorker;
  if (worker) parts.push(`worker: ${worker}`);
  parts.push(entry.status.replaceAll("_", " "));
  return parts.join(" · ");
}

/**
 * Render workspace catalog options for use inside a <select> element.
 *
 * The first option is empty ("Use workflow or server default"): submitting
 * an empty workspaceId lets the coordinator resolve the reserved default
 * workspace, preserving the semantics of workflows that omit workspaceId.
 * Callers pre-select "default" explicitly when it exists, which the
 * coordinator treats equivalently.
 */
function renderWorkspaceOptions(
  workspaces: WorkspaceCatalogEntry[],
  { missingId = "" }: { missingId?: string } = {},
): string {
  const missingOption =
    missingId && !workspaces.some((entry) => entry.workspaceId === missingId)
      ? renderViewTemplate("shared/select-option", [
          viewValue(esc(missingId)),
          viewValue(esc(`${missingId} · not in catalog`)),
        ])
      : "";
  const catalogOptions = workspaces
    .map((entry) =>
      renderViewTemplate("shared/select-option", [
        viewValue(esc(entry.workspaceId)),
        viewValue(esc(workspaceEntryLabel(entry))),
      ]),
    )
    .join("");
  const defaultOption = renderViewTemplate("shared/select-option", [
    viewValue(""),
    viewValue("Use workflow or server default"),
  ]);
  return defaultOption + missingOption + catalogOptions;
}

/**
 * Render a workspace selection field for use inside a form-dialog.
 *
 * Returns a picker wrapping a <select> (catalog mode) or a text
 * <input> (manual fallback). The `name` attribute is used for form submission.
 *
 * Pass `result` from `fetchWorkspaceCatalog`. When the catalog is unavailable
 * or the caller is unauthorized, renders the manual text entry. When the
 * catalog is empty, renders the select with only the default option and a
 * clear empty-catalog notice.
 */
function renderWorkspacePickerField(
  result: WorkspaceCatalogResult,
  {
    name = "workspaceId",
    preferred = "",
    currentValue = "",
  }: { name?: string; preferred?: string; currentValue?: string } = {},
): string {
  if (result.kind === "ok" || result.kind === "empty") {
    const workspaces = result.kind === "ok" ? result.workspaces : [];
    const missingId =
      currentValue &&
      !workspaces.some((entry) => entry.workspaceId === currentValue)
        ? currentValue
        : "";
    const options = renderWorkspaceOptions(workspaces, { missingId });
    const emptyStatus =
      result.kind === "empty" && !missingId
        ? "No workspaces are configured. An empty choice uses the server default when one is configured."
        : "";
    return renderComponent("workspace-picker", {
      label: "Workspace",
      name,
      ariaLabel: "Authorized workspace",
      preferred: currentValue || preferred,
      options: componentBody(options),
      statusHidden: componentBody(emptyStatus ? "" : " hidden"),
      status: emptyStatus,
    });
  }
  // Manual fallback: unauthorized or temporarily unavailable.
  const hint =
    result.kind === "unauthorized"
      ? "Workspace list is not accessible with the current credential."
      : "Workspace list is temporarily unavailable. Enter a workspace ID if needed.";
  return renderComponent("workspace-manual-field", {
    label: "Workspace ID",
    name,
    value: currentValue || preferred,
    hint,
  });
}

/**
 * After `renderWorkspacePickerField` output is inserted into the DOM,
 * apply the preferred selection. This is a separate step because the select
 * is rendered as HTML before it is attached to the DOM.
 */
function applyWorkspacePickerPreferred(
  container: HTMLElement,
  name: string,
): void {
  const select = container.querySelector<HTMLSelectElement>(
    `select[name="${CSS.escape(name)}"]`,
  );
  if (!select) return;
  const preferred = select.dataset.workspacePreferred ?? "";
  if (preferred && [...select.options].some((o) => o.value === preferred)) {
    select.value = preferred;
  }
  delete select.dataset.workspacePreferred;
}

/**
 * Initialize a rendered `renderWorkspacePickerField` in the DOM:
 * applies the preferred selection.
 */
function initWorkspacePicker(
  container: HTMLElement,
  name = "workspaceId",
): void {
  applyWorkspacePickerPreferred(container, name);
}

/**
 * Populate a <datalist> element with authorized workspace options for filter inputs.
 * Aborts any in-flight request for the same datalist so stale responses are ignored.
 */
async function populateWorkspaceDatalist(datalistId: string): Promise<void> {
  const datalist = document.getElementById(
    datalistId,
  ) as HTMLDataListElement | null;
  if (!datalist) return;
  const prev = workspaceDatalistSessions.get(datalistId);
  prev?.controller.abort();
  const seq = (prev?.seq ?? 0) + 1;
  const controller = new AbortController();
  workspaceDatalistSessions.set(datalistId, { seq, controller });
  const timeout = AbortSignal.timeout(5000);
  const signal =
    typeof AbortSignal.any === "function"
      ? AbortSignal.any([controller.signal, timeout])
      : controller.signal;
  try {
    const result = await fetchWorkspaceCatalog(signal);
    if (workspaceDatalistSessions.get(datalistId)?.seq !== seq) return;
    if (result.kind === "ok") {
      datalist.innerHTML = result.workspaces
        .map((entry) =>
          renderViewTemplate("shared/select-option", [
            viewValue(esc(entry.workspaceId)),
            viewValue(esc(workspaceEntryLabel(entry))),
          ]),
        )
        .join("");
    } else {
      datalist.innerHTML = "";
    }
  } catch (err) {
    if ((err as Error).name !== "AbortError") {
      if (workspaceDatalistSessions.get(datalistId)?.seq === seq) {
        datalist.innerHTML = "";
      }
    }
  }
}

/**
 * Read the submitted workspace value from a form element.
 *
 * Returns the trimmed text input value or the select value. An empty string
 * means "use workflow or server default".
 */
function getFormWorkspaceId(
  form: HTMLFormElement,
  name = "workspaceId",
): string {
  const el = form.elements.namedItem(name) as
    | HTMLSelectElement
    | HTMLInputElement
    | null;
  if (!el) return "";
  // A select element (catalog picker) uses its value directly.
  // A text input (manual fallback) trims surrounding whitespace.
  return (el as HTMLElement).tagName === "SELECT"
    ? (el as HTMLSelectElement).value
    : ((el as HTMLInputElement).value ?? "").trim();
}
