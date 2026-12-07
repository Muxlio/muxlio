// Safe data-source resolution, JSON pointer navigation, filtering, and pagination.

function evaluateJsonPointer(target: unknown, pointer?: string): unknown {
  if (pointer === undefined || pointer === "" || pointer === null) {
    return target;
  }
  if (typeof pointer !== "string" || !pointer.startsWith("/")) {
    return undefined;
  }
  const parts = pointer.slice(1).split("/");
  let curr: any = target;
  for (const part of parts) {
    if (curr === null || typeof curr !== "object") {
      return undefined;
    }
    const token = part.replace(/~1/g, "/").replace(/~0/g, "~");
    if (
      token === "__proto__" ||
      token === "prototype" ||
      token === "constructor"
    ) {
      return undefined;
    }
    if (Array.isArray(curr)) {
      const idx = Number(token);
      if (!Number.isInteger(idx) || idx < 0 || idx >= curr.length) {
        return undefined;
      }
      curr = curr[idx];
    } else if (Object.prototype.hasOwnProperty.call(curr, token)) {
      curr = curr[token];
    } else {
      return undefined;
    }
  }
  return curr;
}

// Control-driven filters treat an empty search or an unchecked toggle as "no
// filter"; a literal `equals` always filters, including an empty string.
function filterDataRows(
  rows: readonly unknown[],
  filter?: CanvasDataFilter,
  state?: ReadonlyMap<string, CanvasStateValue>,
  controlTypes?: ReadonlyMap<string, CanvasControl["type"]>,
  selectedPoints?: ReadonlyMap<string, string>,
  activeTabs?: ReadonlyMap<string, string>,
): readonly unknown[] {
  if (!filter || !filter.field || !Array.isArray(rows)) {
    return rows;
  }
  const fieldOf = (row: unknown) =>
    row !== null && typeof row === "object"
      ? (row as Record<string, unknown>)[filter.field]
      : undefined;
  const isRow = (row: unknown) => row !== null && typeof row === "object";
  if (filter.equalsSelectedChart) {
    const key = selectedPoints?.get(filter.equalsSelectedChart);
    if (key === undefined) return rows;
    return rows.filter(
      (row) => isRow(row) && String(fieldOf(row)) === String(key),
    );
  }
  if (filter.equalsActiveTab) {
    const tabId = activeTabs?.get(filter.equalsActiveTab);
    if (tabId === undefined) return rows;
    return rows.filter(
      (row) => isRow(row) && String(fieldOf(row)) === String(tabId),
    );
  }
  if (filter.equalsState) {
    const target = state?.get(filter.equalsState);
    const kind = controlTypes?.get(filter.equalsState);
    if (target === undefined || target === "") return rows;
    if (kind === "toggle" && target === false) return rows;
    if (kind === "search") {
      const needle = String(target).toLowerCase();
      return rows.filter(
        (row) =>
          isRow(row) &&
          String(fieldOf(row) ?? "")
            .toLowerCase()
            .includes(needle),
      );
    }
    return rows.filter(
      (row) => isRow(row) && String(fieldOf(row)) === String(target),
    );
  }
  if (filter.equals === undefined) return rows;
  return rows.filter(
    (row) => isRow(row) && String(fieldOf(row)) === String(filter.equals),
  );
}

function sortDataRows(
  rows: readonly unknown[],
  field?: string,
  direction: "asc" | "desc" = "asc",
): readonly unknown[] {
  if (!field || !Array.isArray(rows)) return rows;
  const sorted = [...rows];
  sorted.sort((a: any, b: any) => {
    const valA = a && typeof a === "object" ? a[field] : undefined;
    const valB = b && typeof b === "object" ? b[field] : undefined;
    if (valA === valB) return 0;
    if (valA === undefined || valA === null) return 1;
    if (valB === undefined || valB === null) return -1;
    if (typeof valA === "number" && typeof valB === "number") {
      return direction === "asc" ? valA - valB : valB - valA;
    }
    const strA = String(valA);
    const strB = String(valB);
    const cmp = strA.localeCompare(strB);
    return direction === "asc" ? cmp : -cmp;
  });
  return sorted;
}

function resolveCanvasData(
  ref: unknown,
  context: CanvasRendererContext,
): unknown {
  if (!ref || typeof ref !== "object") {
    return ref;
  }
  if (Array.isArray(ref)) {
    return ref;
  }
  const obj = ref as Record<string, unknown>;
  if (typeof obj.source === "string") {
    const rawSource = context.sources.get(obj.source);
    if (rawSource === undefined) {
      return undefined;
    }
    const extracted = evaluateJsonPointer(
      rawSource,
      typeof obj.pointer === "string" ? obj.pointer : undefined,
    );
    if (Array.isArray(extracted)) {
      let rows: readonly unknown[] = extracted;
      const filters: CanvasDataFilter[] = [];
      if (obj.filter) filters.push(obj.filter as CanvasDataFilter);
      if (Array.isArray(obj.filters)) {
        for (const f of obj.filters) {
          if (f && typeof f === "object") filters.push(f as CanvasDataFilter);
        }
      }
      for (const f of filters) {
        rows = filterDataRows(
          rows,
          f,
          context.state,
          context.controlTypes,
          context.selectedPointState,
          context.activeTabsState,
        );
      }
      return rows;
    }
    return extracted;
  }
  return ref;
}
