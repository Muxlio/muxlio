// Validate against the generated, application-owned schema before rendering.
const CANVAS_DOCUMENT_BYTES = 1024 * 1024;
const CANVAS_INLINE_BYTES = 256 * 1024;
const CANVAS_SOURCE_BYTES = 5 * 1024 * 1024;

async function readCanvasText(
  response: Response,
  limit: number,
): Promise<string> {
  if (Number(response.headers.get("content-length")) > limit) {
    await response.body?.cancel();
    throw new Error("Artifact exceeds the " + limit + " byte limit.");
  }
  const reader = response.body?.getReader();
  if (!reader) return "";
  const decoder = new TextDecoder();
  let size = 0;
  let text = "";
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      size += value.byteLength;
      if (size > limit) {
        await reader.cancel();
        throw new Error("Artifact exceeds the " + limit + " byte limit.");
      }
      text += decoder.decode(value, { stream: true });
    }
    return text + decoder.decode();
  } finally {
    reader.releaseLock();
  }
}

let canvasDataRefTypeCache: ReadonlySet<string> | null = null;
// Components whose schema admits a dataRef; other `data` props are inline JSON.
function canvasDataRefTypes(): ReadonlySet<string> {
  canvasDataRefTypeCache ??= new Set(
    (canvasSchema.$defs?.node?.anyOf || [])
      .filter((variant: any) =>
        JSON.stringify(variant?.properties?.data ?? null).includes(
          '"#/$defs/dataRef"',
        ),
      )
      .map((variant: any) => variant.properties.type?.const),
  );
  return canvasDataRefTypeCache;
}

// Match the coordinator's encoding/json size, which escapes <, >, & and
// U+2028/U+2029 that JSON.stringify leaves literal.
function canvasMarshaledBytes(value: unknown): number {
  const text = JSON.stringify(value) ?? "null";
  let extra = 0;
  for (const char of text) {
    if (char === "<" || char === ">" || char === "&") extra += 5;
    else if (char === "\u2028" || char === "\u2029") extra += 3;
  }
  return new TextEncoder().encode(text).byteLength + extra;
}

type CanvasValidateCtx = {
  controls: Set<string>;
  chartIds: Set<string>;
  tabsTabIds: Map<string, Set<string>>;
  pageStackPages: Map<string, Set<string>>;
  componentIds: Set<string>;
};

function isSafeCanvasHref(href: string): boolean {
  const lower = String(href ?? "").trim().toLowerCase();
  return (
    lower.startsWith("https:") ||
    lower.startsWith("http:") ||
    lower.startsWith("mailto:")
  );
}

function collectDataFilterRefs(
  ref: Record<string, unknown>,
  filters: Array<{ kind: "state" | "chart" | "tab"; id: string }>,
): void {
  const push = (f: CanvasDataFilter | undefined) => {
    if (!f) return;
    if (!f.field || typeof f.field !== "string") return;
    if (f.equalsState) filters.push({ kind: "state", id: f.equalsState });
    if (f.equalsSelectedChart) {
      filters.push({ kind: "chart", id: f.equalsSelectedChart });
    }
    if (f.equalsActiveTab) filters.push({ kind: "tab", id: f.equalsActiveTab });
  };
  push(ref.filter as CanvasDataFilter | undefined);
  if (Array.isArray(ref.filters)) {
    for (const f of ref.filters) push(f as CanvasDataFilter);
  }
}

function validateCanvasWhenPredicate(
  when: unknown,
  ctx: CanvasValidateCtx,
  fail: (message: string) => never,
): void {
  if (!when || typeof when !== "object") fail("when predicate is required");
  const w = when as Record<string, unknown>;
  let selectorCount = 0;
  const tabActive = w.tabActive;
  if (tabActive && typeof tabActive === "object") {
    selectorCount++;
    const tabs = String((tabActive as any).tabs ?? "");
    const tabId = String((tabActive as any).tabId ?? "");
    if (!ctx.tabsTabIds.has(tabs)) fail("tabs component " + tabs + " does not exist");
    if (!ctx.tabsTabIds.get(tabs)!.has(tabId)) {
      fail("tab id " + tabId + " is not defined in tabs " + tabs);
    }
  }
  if (typeof w.chartSelected === "string" && w.chartSelected) {
    selectorCount++;
    if (!ctx.chartIds.has(w.chartSelected)) {
      fail("chart " + w.chartSelected + " does not exist");
    }
  }
  if (typeof w.stateId === "string" && w.stateId) {
    selectorCount++;
    if (!ctx.controls.has(w.stateId)) {
      fail("state variable " + w.stateId + " does not exist");
    }
    if (Object.hasOwn(w, "equals") && Object.hasOwn(w, "notEquals")) {
      fail("when cannot set both equals and notEquals");
    }
  }
  if (selectorCount === 0) {
    fail(
      "when predicate must include stateId, chartSelected, or tabActive",
    );
  }
  if (selectorCount > 1) {
    fail(
      "when predicate must use only one of stateId, chartSelected, or tabActive",
    );
  }
}

function validateCanvasEffect(
  effect: unknown,
  ctx: CanvasValidateCtx,
  fail: (message: string) => never,
): void {
  if (!effect || typeof effect !== "object") fail("effect is required");
  const e = effect as Record<string, unknown>;
  switch (e.type) {
    case "setState": {
      const sid = String(e.stateId ?? "");
      if (!sid) fail("effect stateId is required");
      if (!ctx.controls.has(sid)) {
        fail("state variable " + sid + " does not exist as a control id");
      }
      break;
    }
    case "selectTab": {
      const tabs = String(e.tabs ?? "");
      const tabId = String(e.tabId ?? "");
      if (!ctx.tabsTabIds.has(tabs)) fail("tabs component " + tabs + " does not exist");
      if (!ctx.tabsTabIds.get(tabs)!.has(tabId)) {
        fail("tab id " + tabId + " is not defined in tabs " + tabs);
      }
      break;
    }
    case "selectPage": {
      const stack = String(e.pageStack ?? "");
      const pageId = String(e.pageId ?? "");
      if (!ctx.pageStackPages.has(stack)) {
        fail("pageStack " + stack + " does not exist");
      }
      if (!ctx.pageStackPages.get(stack)!.has(pageId)) {
        fail("page id " + pageId + " is not defined in pageStack " + stack);
      }
      break;
    }
    case "backPage": {
      const stack = String(e.pageStack ?? "");
      if (!ctx.pageStackPages.has(stack)) {
        fail("pageStack " + stack + " does not exist");
      }
      break;
    }
    case "clearChartSelection": {
      const chartId = String(e.chartId ?? "");
      if (!ctx.chartIds.has(chartId)) fail("chart " + chartId + " does not exist");
      break;
    }
    case "scrollTo": {
      const targetId = String(e.targetId ?? "");
      if (!targetId) fail("effect targetId is required");
      if (!ctx.componentIds.has(targetId)) {
        fail("component " + targetId + " does not exist");
      }
      break;
    }
    case "focusTab": {
      const tabs = String(e.tabs ?? "");
      const tabId = String(e.tabId ?? "");
      if (!ctx.tabsTabIds.has(tabs)) fail("tabs component " + tabs + " does not exist");
      if (!ctx.tabsTabIds.get(tabs)!.has(tabId)) {
        fail("tab id " + tabId + " is not defined in tabs " + tabs);
      }
      const scrollToId = String(e.scrollToId ?? "");
      if (scrollToId && !ctx.componentIds.has(scrollToId)) {
        fail("component " + scrollToId + " does not exist");
      }
      break;
    }
    default:
      fail("unknown effect type " + String(e.type ?? ""));
  }
}

function validateCanvasCrossRefs(
  node: any,
  ctx: CanvasValidateCtx,
  fail: (message: string) => never,
): void {
  if (!node || typeof node !== "object") return;
  const ref = canvasDataRefTypes().has(node.type) ? node.data : undefined;
  if (ref && !Array.isArray(ref) && typeof ref === "object") {
    const checkOne = (f: unknown, label: string) => {
      if (!f || typeof f !== "object") return;
      const field = String((f as CanvasDataFilter).field ?? "");
      if (!field) fail(label + " field is required");
    };
    checkOne((ref as CanvasDataRef).filter, "data filter");
    if (Array.isArray((ref as CanvasDataRef).filters)) {
      (ref as CanvasDataRef).filters!.forEach((f, i) =>
        checkOne(f, "data filters/" + i),
      );
    }
  }
  switch (node.type) {
    case "when":
      validateCanvasWhenPredicate(node.when, ctx, fail);
      break;
    case "whenAll":
    case "whenAny":
      for (const cond of node.conditions || []) {
        validateCanvasWhenPredicate(cond, ctx, fail);
      }
      break;
    case "link":
      if (!isSafeCanvasHref(String(node.href ?? ""))) {
        fail("href must use http:, https:, or mailto: scheme");
      }
      break;
    case "action":
      validateCanvasEffect(node.effect, ctx, fail);
      break;
    case "buttonGroup":
      for (const act of node.actions || []) {
        validateCanvasEffect(act?.effect, ctx, fail);
      }
      break;
    case "tabAction": {
      const tabs = String(node.tabs ?? "");
      const tabId = String(node.tabId ?? "");
      if (!ctx.tabsTabIds.has(tabs)) fail("tabs component " + tabs + " does not exist");
      if (!tabId) fail("tabId is required");
      if (!ctx.tabsTabIds.get(tabs)!.has(tabId)) {
        fail("tab id " + tabId + " is not defined in tabs component " + tabs);
      }
      break;
    }
    case "pageAction": {
      const stack = String(node.pageStack ?? "");
      if (!ctx.pageStackPages.has(stack)) {
        fail("pageStack " + stack + " does not match any pageStack component id");
      }
      if (node.action === "selectPage") {
        const pageId = String(node.pageId ?? "");
        if (!pageId) fail("pageId is required when pageAction action is selectPage");
        if (!ctx.pageStackPages.get(stack)!.has(pageId)) {
          fail("page id " + pageId + " is not defined in pageStack " + stack);
        }
      }
      break;
    }
    case "table": {
      const rowNav = node.rowNavigate;
      if (rowNav?.pageStack && !ctx.pageStackPages.has(rowNav.pageStack)) {
        fail("pageStack " + rowNav.pageStack + " does not match any pageStack component id");
      }
      const rowTab = node.rowTabNavigate;
      if (rowTab?.tabs && !ctx.tabsTabIds.has(rowTab.tabs)) {
        fail("tabs component " + rowTab.tabs + " does not exist");
      }
      for (const col of node.columns || []) {
        if (col?.kind === "tabNavigate") {
          const nav = col.tabNavigate;
          if (!nav) fail("tabNavigate column kind requires a tabNavigate object");
          const tabs = String(nav.tabs ?? "");
          if (!ctx.tabsTabIds.has(tabs)) fail("tabs component " + tabs + " does not exist");
          if (!nav.tabId && !nav.tabIdField) {
            fail("tabNavigate column requires tabId or tabIdField");
          }
          if (nav.tabId && !ctx.tabsTabIds.get(tabs)!.has(nav.tabId)) {
            fail("tab id " + nav.tabId + " is not defined in tabs component " + tabs);
          }
        }
        if (col?.kind === "navigate") {
          const nav = col.navigate;
          if (!nav) fail("navigate column kind requires a navigate object");
          const stack = String(nav.pageStack ?? "");
          if (!ctx.pageStackPages.has(stack)) {
            fail("pageStack " + stack + " does not match any pageStack component id");
          }
          if (!nav.pageId && !nav.pageIdField) {
            fail("navigate column requires pageId or pageIdField");
          }
          if (nav.pageId && !ctx.pageStackPages.get(stack)!.has(nav.pageId)) {
            fail("page id " + nav.pageId + " is not defined in pageStack " + stack);
          }
        }
      }
      break;
    }
  }
}

function validateCanvasDocument(doc: unknown): asserts doc is CanvasDocument {
  const fail = (message: string): never => {
    throw new Error("Invalid Canvas: " + message);
  };
  // Only the vocabulary used by the canonical Canvas schema is needed here.
  const matches = (value: any, schema: any): boolean => {
    if (schema.$ref) {
      const target = schema.$ref
        .slice(2)
        .split("/")
        .reduce((s: any, k: string) => s[k], canvasSchema);
      return matches(value, target);
    }
    if (
      schema.oneOf &&
      schema.oneOf.filter((s: any) => matches(value, s)).length !== 1
    )
      return false;
    if (schema.anyOf && !schema.anyOf.some((s: any) => matches(value, s)))
      return false;
    if ("const" in schema && value !== schema.const) return false;
    if (schema.enum && !schema.enum.includes(value)) return false;
    const typeMatches = (type: string) =>
      type === "null"
        ? value === null
        : type === "array"
          ? Array.isArray(value)
          : type === "object"
            ? value !== null &&
              typeof value === "object" &&
              !Array.isArray(value)
            : type === "integer"
              ? Number.isInteger(value)
              : typeof value === type;
    if (
      schema.type &&
      !(Array.isArray(schema.type) ? schema.type : [schema.type]).some(
        typeMatches,
      )
    )
      return false;
    if (typeof value === "string") {
      const length = Array.from(value).length;
      if (schema.minLength !== undefined && length < schema.minLength)
        return false;
      if (schema.maxLength !== undefined && length > schema.maxLength)
        return false;
      if (schema.pattern && !new RegExp(schema.pattern).test(value))
        return false;
    }
    if (typeof value === "number") {
      if (schema.minimum !== undefined && value < schema.minimum) return false;
      if (schema.maximum !== undefined && value > schema.maximum) return false;
    }
    if (Array.isArray(value)) {
      if (schema.minItems !== undefined && value.length < schema.minItems)
        return false;
      if (schema.items && !value.every((v) => matches(v, schema.items)))
        return false;
    } else if (value !== null && typeof value === "object") {
      if (schema.required?.some((key: string) => !Object.hasOwn(value, key)))
        return false;
      for (const [key, child] of Object.entries(value)) {
        if (Object.hasOwn(schema.properties || {}, key)) {
          if (!matches(child, schema.properties[key])) return false;
        } else if (schema.additionalProperties === false) return false;
        else if (
          typeof schema.additionalProperties === "object" &&
          !matches(child, schema.additionalProperties)
        )
          return false;
      }
    }
    return true;
  };

  // Bound traversal before recursive schema matching or interaction setup.
  const value = doc as any;
  const forbidden = new Set(["__proto__", "prototype", "constructor"]);
  const values: Array<{ value: any; depth: number }> = [{ value, depth: 0 }];
  while (values.length) {
    const item = values.pop()!;
    if (item.depth > 128) fail("JSON nesting limit exceeded.");
    if (item.value && typeof item.value === "object") {
      for (const [key, child] of Object.entries(item.value)) {
        if (forbidden.has(key)) fail("Forbidden property " + key);
        values.push({ value: child, depth: item.depth + 1 });
      }
    }
  }
  const ids = new Set<string>();
  const controls = new Set<string>();
  const remember = (id: string) => {
    if (ids.has(id)) fail("Duplicate component/control id " + id);
    ids.add(id);
  };
  for (const ctrl of Object.values(value?.controls || {}) as any[]) {
    remember(ctrl?.id);
    controls.add(ctrl?.id);
  }
  let count = 0;
  const nodes: Array<{ node: any; depth: number }> = [
    { node: value?.content, depth: 1 },
  ];
  const filters: Array<{ kind: "state" | "chart" | "tab"; id: string }> = [];
  const chartIds = new Set<string>();
  const tabsIds = new Set<string>();
  const tabsTabIds = new Map<string, Set<string>>();
  const pageStackPages = new Map<string, Set<string>>();
  const allNodes: any[] = [];
  while (nodes.length) {
    const { node, depth } = nodes.pop()!;
    if (!node || typeof node !== "object") fail("Missing component node.");
    if (++count > 500) fail("Component count exceeds 500.");
    if (depth > 16) fail("Component depth exceeds 16.");
    remember(node.id);
    allNodes.push(node);
    if (["select", "toggle", "search"].includes(node.type))
      controls.add(node.id);
    if (node.type === "barChart" || node.type === "lineChart") chartIds.add(node.id);
    if (node.type === "tabs") {
      tabsIds.add(node.id);
      const tabSet = new Set<string>();
      for (const tab of node.tabs || []) {
        if (tab?.id) tabSet.add(tab.id);
      }
      tabsTabIds.set(node.id, tabSet);
    }
    if (node.type === "pageStack") {
      const pageSet = new Set<string>();
      for (const page of node.pages || []) {
        if (page?.id) pageSet.add(page.id);
      }
      pageStackPages.set(node.id, pageSet);
    }
    const ref = canvasDataRefTypes().has(node.type) ? node.data : undefined;
    if (ref && !Array.isArray(ref) && typeof ref === "object") {
      if (
        typeof ref.source === "string" &&
        !Object.hasOwn(value.sources || {}, ref.source)
      )
        fail("Unknown source " + ref.source);
      if (typeof ref.pointer === "string" && ref.pointer !== "") {
        if (
          !ref.pointer.startsWith("/") ||
          ref.pointer.split("/").some((p: string) => forbidden.has(p))
        )
          fail("Invalid JSON pointer.");
      }
      collectDataFilterRefs(ref, filters);
    }
    if (Array.isArray(node.children))
      for (const child of node.children)
        nodes.push({ node: child, depth: depth + 1 });
    if (Array.isArray(node.tabs))
      for (const tab of node.tabs) {
        remember(tab?.id);
        if (Array.isArray(tab?.children))
          for (const child of tab.children)
            nodes.push({ node: child, depth: depth + 1 });
      }
    if (Array.isArray(node.pages))
      for (const page of node.pages) {
        remember(page?.id);
        if (Array.isArray(page?.children))
          for (const child of page.children)
            nodes.push({ node: child, depth: depth + 1 });
      }
  }
  if (filters.some((f) => f.kind === "state" && !controls.has(f.id)))
    fail("Filter references an unknown control.");
  if (filters.some((f) => f.kind === "chart" && !chartIds.has(f.id)))
    fail("Filter references an unknown chart.");
  if (filters.some((f) => f.kind === "tab" && !tabsIds.has(f.id)))
    fail("Filter references an unknown tabs component.");
  const crossCtx: CanvasValidateCtx = {
    controls,
    chartIds,
    tabsTabIds,
    pageStackPages,
    componentIds: ids,
  };
  for (const node of allNodes) validateCanvasCrossRefs(node, crossCtx, fail);
  for (const source of Object.values(value?.sources || {}) as any[]) {
    if (
      source &&
      Object.hasOwn(source, "value") &&
      canvasMarshaledBytes(source.value) > CANVAS_INLINE_BYTES
    )
      fail("Inline data exceeds 256 KiB.");
  }
  if (!matches(doc, canvasSchema))
    fail("Document does not match the Canvas v1 schema.");
}
