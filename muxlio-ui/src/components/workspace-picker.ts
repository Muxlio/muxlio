type WorkspaceCatalogEntry = {
  workspaceId: string;
  status: string;
  workerId?: string;
  ownerWorker?: string;
  aliases?: string[];
  aliasesOmitted?: number;
};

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
 *   2. A workspace named "default", if no filter is active.
 *
 * A sole workspace is intentionally not auto-selected: doing so would silently
 * convert an omitted workspace into an explicit override when the user has not
 * expressed a preference.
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

/** Return true if a workspace entry matches a search query by canonical ID or alias. */
function workspaceMatchesQuery(
  entry: WorkspaceCatalogEntry,
  query: string,
): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  if (entry.workspaceId.toLowerCase().includes(q)) return true;
  return (entry.aliases ?? []).some((alias) =>
    alias.toLowerCase().includes(q),
  );
}

/**
 * Render workspace catalog options for use inside a <select> element.
 *
 * The first option is always "Use workflow or server default" (value "").
 * Remaining options use the canonical workspaceId as the value and display
 * the ID, any aliases, the owning worker, and the catalog-reported status.
 */
function renderWorkspaceOptions(
  workspaces: WorkspaceCatalogEntry[],
  {
    missingId = "",
    query = "",
  }: { missingId?: string; query?: string } = {},
): string {
  const defaultOption = renderViewTemplate("shared/select-option", [
    viewValue(""),
    viewValue("Use workflow or server default"),
  ]);
  const q = query.trim().toLowerCase();
  const missingOption =
    missingId &&
    !workspaces.some((entry) => entry.workspaceId === missingId) &&
    (!q || missingId.toLowerCase().includes(q))
      ? renderViewTemplate("shared/select-option", [
          viewValue(esc(missingId)),
          viewValue(esc(`${missingId} · not in catalog`)),
        ])
      : "";
  const catalogOptions = workspaces
    .filter((entry) => workspaceMatchesQuery(entry, query))
    .map((entry) =>
      renderViewTemplate("shared/select-option", [
        viewValue(esc(entry.workspaceId)),
        viewValue(esc(workspaceEntryLabel(entry))),
      ]),
    )
    .join("");
  return defaultOption + missingOption + catalogOptions;
}

/**
 * Render a workspace selection field for use inside a form-dialog.
 *
 * Returns a picker wrapping a <select> + search input (catalog mode) or a text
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
    const hasSearch = workspaces.length > 0;
    const emptyStatus =
      result.kind === "empty" && !missingId
        ? "No workspaces are configured in the catalog. The workflow or server default will be used."
        : "";
    return renderComponent("workspace-picker", {
      label: "Workspace",
      name,
      ariaLabel: "Authorized workspace",
      preferred: currentValue || preferred,
      options: componentBody(options),
      searchHidden: componentBody(hasSearch ? "" : " hidden"),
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
    label: "Workspace ID (optional)",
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
 * Wire search-by-ID-or-alias filtering onto a workspace <select> and search <input>.
 */
function bindWorkspaceSearch(
  select: HTMLSelectElement,
  searchInput: HTMLInputElement | null,
  statusEl: HTMLElement | null,
  workspaces: WorkspaceCatalogEntry[],
  {
    missingId = "",
    emptyMessage = "",
  }: { missingId?: string; emptyMessage?: string } = {},
): void {
  if (!searchInput) return;
  searchInput.oninput = () => {
    const selected = select.value;
    const query = searchInput.value;
    let options = renderWorkspaceOptions(workspaces, {
      missingId,
      query,
    });
    // Keep an explicit selection available while filtering. Rebuilding the
    // select without it would silently change the submitted workspace to the
    // empty (workflow/server default) option.
    if (
      selected &&
      workspaces.some((entry) => entry.workspaceId === selected) &&
      !workspaceMatchesQuery(
        workspaces.find((entry) => entry.workspaceId === selected)!,
        query,
      )
    ) {
      const selectedEntry = workspaces.find(
        (entry) => entry.workspaceId === selected,
      )!;
      options += renderViewTemplate("shared/select-option", [
        viewValue(esc(selectedEntry.workspaceId)),
        viewValue(esc(workspaceEntryLabel(selectedEntry))),
      ]);
    }
    select.innerHTML = options;
    if (selected && [...select.options].some((o) => o.value === selected)) {
      select.value = selected;
    }
    const matches = workspaces.filter((entry) =>
      workspaceMatchesQuery(entry, query),
    );
    if (statusEl) {
      if (query.trim() && matches.length === 0 && !missingId) {
        statusEl.textContent = "No workspaces match the search.";
        statusEl.hidden = false;
      } else if (emptyMessage) {
        statusEl.textContent = emptyMessage;
        statusEl.hidden = false;
      } else {
        statusEl.textContent = "";
        statusEl.hidden = true;
      }
    }
  };
}

/**
 * Initialize a rendered `renderWorkspacePickerField` in the DOM:
 * applies the preferred selection and binds search filtering.
 */
function initWorkspacePicker(
  container: HTMLElement,
  result: WorkspaceCatalogResult,
  {
    name = "workspaceId",
    currentValue = "",
  }: { name?: string; currentValue?: string } = {},
): void {
  applyWorkspacePickerPreferred(container, name);
  if (result.kind !== "ok") return;
  const escaped = CSS.escape(name);
  const select = container.querySelector<HTMLSelectElement>(
    `select[name="${escaped}"]`,
  );
  if (!select) return;
  const searchInput = container.querySelector<HTMLInputElement>(
    `[data-workspace-search="${escaped}"]`,
  );
  const statusEl = container.querySelector<HTMLElement>(
    `[data-workspace-status="${escaped}"]`,
  );
  const missingId =
    currentValue &&
    !result.workspaces.some((entry) => entry.workspaceId === currentValue)
      ? currentValue
      : "";
  bindWorkspaceSearch(select, searchInput, statusEl, result.workspaces, {
    missingId,
  });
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
