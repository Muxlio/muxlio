import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";
import test from "node:test";

function makeContext(overrides: Record<string, unknown> = {}) {
  const templates: Record<string, string> = {
    "workspace-picker":
      "<div class=\"workspace-picker\" data-workspace-picker=\"{{name}}\"><label>{{label}}<select name=\"{{name}}\" aria-label=\"{{ariaLabel}}\" data-workspace-preferred=\"{{preferred}}\">{{options}}</select></label><input type=\"search\" class=\"workspace-picker-search\" placeholder=\"Search by ID or alias\" aria-label=\"Search workspaces by ID or alias\" data-workspace-search=\"{{name}}\"{{searchHidden}} /><span class=\"subtle\" data-workspace-status=\"{{name}}\" role=\"status\"{{statusHidden}}>{{status}}</span></div>",
    "workspace-manual-field":
      "<label>{{label}}<input name=\"{{name}}\" type=\"text\" value=\"{{value}}\" placeholder=\"Use workflow or server default\" aria-describedby=\"{{name}}Help\" /><span class=\"subtle\" id=\"{{name}}Help\">{{hint}}</span></label>",
  };
  const viewTemplatesMap: Record<string, string> = {
    "shared/select-option": "<option value=\"{{value0}}\">{{value1}}</option>",
  };
  return vm.createContext({
    componentTemplates: templates,
    viewTemplates: viewTemplatesMap,
    componentBody: (v: string) => ({
      [Symbol("component markup")]: true,
      value: v,
    }),
    componentEscape: (v: unknown) =>
      String(v ?? "").replace(/[&<>"']/g, (c: string) =>
        ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c] ?? c,
      ),
    renderComponent(name: string, slots: Record<string, unknown>): string {
      const tmpl = templates[name];
      if (!tmpl) throw new Error(`Unknown component: ${name}`);
      return tmpl.replace(/\{\{(\w+)\}\}/g, (_: string, key: string) => {
        const v = slots[key];
        return typeof v === "object" && v !== null && "value" in v
          ? String((v as { value: string }).value)
          : String(v ?? "").replace(/[&<>"']/g, (c: string) =>
              ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c] ?? c,
            );
      });
    },
    renderInputField: (label: string, name: string, _type: string, _value: string, attrs: { value: string }) =>
      `<label>${label}<input name="${name}" ${attrs.value}/></label>`,
    viewValue: (v: unknown) => String(v ?? ""),
    renderViewTemplate(name: string, values: string[] = []): string {
      const tmpl = viewTemplatesMap[name];
      if (!tmpl) throw new Error(`Unknown view template: ${name}`);
      return tmpl.replace(/\{\{value(\d+)\}\}/g, (_: string, i: string) => values[Number(i)] ?? "");
    },
    esc: (v: unknown) =>
      String(v ?? "").replace(/[&<>"']/g, (c: string) =>
        ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c] ?? c,
      ),
    uiFetch: async () => {
      throw new Error("uiFetch should not be called in pure unit tests");
    },
    document: {
      getElementById: () => null,
    },
    currentRoute: () => "/workflows",
    CSS: { escape: (s: string) => s },
    URLSearchParams,
    AbortSignal,
    ...overrides,
  });
}

function loadPicker(context: vm.Context) {
  const source = readFileSync(
    new URL("./.generated/components/workspace-picker.js", import.meta.url),
    "utf8",
  );
  vm.runInContext(source, context);
}

test("preferredWorkspaceId: returns empty string when no workspaces", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const result = vm.runInContext("preferredWorkspaceId([])", ctx);
  assert.equal(result, "");
});

test("preferredWorkspaceId: active workspace filter wins over default", () => {
  const ctx = makeContext({
    document: {
      getElementById(id: string) {
        if (id === "workspaceFilter") return { value: "staging" };
        return null;
      },
    },
    currentRoute: () => "/runs",
  });
  loadPicker(ctx);
  const workspaces = [
    { workspaceId: "default", status: "configured" },
    { workspaceId: "staging", status: "configured" },
    { workspaceId: "prod", status: "configured" },
  ];
  const result = vm.runInContext(`preferredWorkspaceId(${JSON.stringify(workspaces)})`, ctx);
  assert.equal(result, "staging");
});

test("preferredWorkspaceId: active URL workspace filter wins over default", () => {
  const ctx = makeContext({
    currentRoute: () => "/runs?workspaceId=staging",
  });
  loadPicker(ctx);
  const workspaces = [
    { workspaceId: "default", status: "configured" },
    { workspaceId: "staging", status: "configured" },
  ];
  const result = vm.runInContext(`preferredWorkspaceId(${JSON.stringify(workspaces)})`, ctx);
  assert.equal(result, "staging");
});

test("preferredWorkspaceId: falls back to default when no filter is active", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const workspaces = [
    { workspaceId: "other", status: "configured" },
    { workspaceId: "default", status: "configured" },
  ];
  const result = vm.runInContext(`preferredWorkspaceId(${JSON.stringify(workspaces)})`, ctx);
  assert.equal(result, "default");
});

test("preferredWorkspaceId: does not auto-select a sole workspace", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const workspaces = [{ workspaceId: "only-workspace", status: "configured" }];
  const result = vm.runInContext(`preferredWorkspaceId(${JSON.stringify(workspaces)})`, ctx);
  assert.equal(result, "");
});

test("preferredWorkspaceId: filter not in catalog returns empty", () => {
  const ctx = makeContext({
    currentRoute: () => "/runs?workspaceId=deleted-workspace",
  });
  loadPicker(ctx);
  const workspaces = [
    { workspaceId: "default", status: "configured" },
    { workspaceId: "other", status: "configured" },
  ];
  const result = vm.runInContext(`preferredWorkspaceId(${JSON.stringify(workspaces)})`, ctx);
  // Deleted workspace not in catalog: falls back to default.
  assert.equal(result, "default");
});

test("renderWorkspaceOptions: includes default option and catalog entries", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const workspaces = [
    { workspaceId: "default", status: "configured" },
    { workspaceId: "staging", status: "owner_offline" },
  ];
  const html = vm.runInContext(`renderWorkspaceOptions(${JSON.stringify(workspaces)})`, ctx) as string;
  assert.match(html, /value="">Use workflow or server default/);
  assert.match(html, /value="default"/);
  assert.match(html, /value="staging"/);
  assert.match(html, /owner offline/);
});

test("renderWorkspaceOptions: includes aliases and ownerWorker when present", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const workspaces = [
    {
      workspaceId: "ws-1",
      status: "configured",
      aliases: ["my-alias", "secondary"],
      ownerWorker: "worker-7",
    },
  ];
  const html = vm.runInContext(`renderWorkspaceOptions(${JSON.stringify(workspaces)})`, ctx) as string;
  assert.match(html, /my-alias/);
  assert.match(html, /secondary/);
  assert.match(html, /worker: worker-7/);
});

test("renderWorkspacePickerField: renders select for ok result", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const result = { kind: "ok", workspaces: [{ workspaceId: "prod", status: "configured" }] };
  const html = vm.runInContext(`renderWorkspacePickerField(${JSON.stringify(result)})`, ctx) as string;
  assert.match(html, /<select/);
  assert.match(html, /value="prod"/);
});

test("renderWorkspacePickerField: renders select with only default for empty result", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const result = { kind: "empty" };
  const html = vm.runInContext(`renderWorkspacePickerField(${JSON.stringify(result)})`, ctx) as string;
  assert.match(html, /<select/);
  assert.match(html, /Use workflow or server default/);
  assert.doesNotMatch(html, /value="[^"]+"/);
  // No workspace-specific options beyond the default.
  const optionCount = (html.match(/<option/g) ?? []).length;
  assert.equal(optionCount, 1);
});

test("renderWorkspacePickerField: renders manual input for unauthorized result", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const result = { kind: "unauthorized" };
  const html = vm.runInContext(`renderWorkspacePickerField(${JSON.stringify(result)})`, ctx) as string;
  assert.match(html, /<input/);
  assert.doesNotMatch(html, /<select/);
  assert.match(html, /not accessible/);
});

test("renderWorkspacePickerField: renders manual input for unavailable result", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const result = { kind: "unavailable", message: "connection refused" };
  const html = vm.runInContext(`renderWorkspacePickerField(${JSON.stringify(result)})`, ctx) as string;
  assert.match(html, /<input/);
  assert.doesNotMatch(html, /<select/);
  assert.match(html, /temporarily unavailable/);
});

test("renderWorkspacePickerField: escapes unsafe workspace IDs in HTML attributes", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const unsafe = '"><img src=x onerror=alert(1)>';
  const workspaces = [{ workspaceId: unsafe, status: "configured" }];
  const result = { kind: "ok", workspaces };
  const html = vm.runInContext(`renderWorkspacePickerField(${JSON.stringify(result)})`, ctx) as string;
  // The dangerous string must be HTML-entity-encoded, not raw.
  assert.doesNotMatch(html, /"><img/);
  assert.match(html, /&quot;&gt;&lt;img/);
});

test("renderWorkspacePickerField: preferred value embedded as data attribute", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const workspaces = [
    { workspaceId: "default", status: "configured" },
    { workspaceId: "prod", status: "configured" },
  ];
  const result = { kind: "ok", workspaces };
  const html = vm.runInContext(
    `renderWorkspacePickerField(${JSON.stringify(result)}, { preferred: "prod" })`,
    ctx,
  ) as string;
  assert.match(html, /data-workspace-preferred="prod"/);
});

test("fetchWorkspaceCatalog: paginates correctly and returns ok", async () => {
  let callCount = 0;
  const ctx = makeContext({
    uiFetch: async (path: string) => {
      const url = new URL(path, "http://localhost");
      const offset = Number(url.searchParams.get("offset") ?? 0);
      callCount++;
      if (offset === 0) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            workspaces: [
              { workspaceId: "ws-a", status: "configured" },
              { workspaceId: "ws-b", status: "owner_offline" },
            ],
            hasMore: true,
            nextOffset: 2,
          }),
        };
      }
      return {
        ok: true,
        status: 200,
        json: async () => ({
          workspaces: [{ workspaceId: "ws-c", status: "advertised" }],
          hasMore: false,
        }),
      };
    },
  });
  loadPicker(ctx);
  const result = await (vm.runInContext(
    "fetchWorkspaceCatalog(AbortSignal.timeout(5000))",
    ctx,
  ) as Promise<unknown>);
  assert.equal((result as { kind: string }).kind, "ok");
  const { workspaces } = result as { workspaces: { workspaceId: string }[] };
  assert.equal(workspaces.length, 3);
  assert.equal(workspaces[0].workspaceId, "ws-a");
  assert.equal(workspaces[1].workspaceId, "ws-b");
  assert.equal(workspaces[2].workspaceId, "ws-c");
  assert.equal(callCount, 2);
});

test("fetchWorkspaceCatalog: returns empty when no workspaces", async () => {
  const ctx = makeContext({
    uiFetch: async () => ({
      ok: true,
      status: 200,
      json: async () => ({ workspaces: [], hasMore: false }),
    }),
  });
  loadPicker(ctx);
  const result = await (vm.runInContext(
    "fetchWorkspaceCatalog(AbortSignal.timeout(5000))",
    ctx,
  ) as Promise<unknown>);
  assert.equal((result as { kind: string }).kind, "empty");
});

test("fetchWorkspaceCatalog: returns unauthorized on 403", async () => {
  const ctx = makeContext({
    uiFetch: async () => ({
      ok: false,
      status: 403,
      json: async () => ({ message: "Forbidden" }),
    }),
  });
  loadPicker(ctx);
  const result = await (vm.runInContext(
    "fetchWorkspaceCatalog(AbortSignal.timeout(5000))",
    ctx,
  ) as Promise<unknown>);
  assert.equal((result as { kind: string }).kind, "unauthorized");
});

test("fetchWorkspaceCatalog: returns unauthorized on 401", async () => {
  const ctx = makeContext({
    uiFetch: async () => ({
      ok: false,
      status: 401,
      json: async () => ({}),
    }),
  });
  loadPicker(ctx);
  const result = await (vm.runInContext(
    "fetchWorkspaceCatalog(AbortSignal.timeout(5000))",
    ctx,
  ) as Promise<unknown>);
  assert.equal((result as { kind: string }).kind, "unauthorized");
});

test("fetchWorkspaceCatalog: returns unavailable on network error", async () => {
  const ctx = makeContext({
    uiFetch: async () => {
      throw new Error("ECONNREFUSED");
    },
  });
  loadPicker(ctx);
  const result = await (vm.runInContext(
    "fetchWorkspaceCatalog(AbortSignal.timeout(5000))",
    ctx,
  ) as Promise<unknown>);
  assert.equal((result as { kind: string }).kind, "unavailable");
  assert.match((result as { message: string }).message, /ECONNREFUSED/);
});

test("fetchWorkspaceCatalog: returns unavailable on invalid pagination", async () => {
  const ctx = makeContext({
    uiFetch: async () => ({
      ok: true,
      status: 200,
      json: async () => ({
        workspaces: [{ workspaceId: "ws-a", status: "configured" }],
        hasMore: true,
        nextOffset: 0, // invalid: not advancing
      }),
    }),
  });
  loadPicker(ctx);
  const result = await (vm.runInContext(
    "fetchWorkspaceCatalog(AbortSignal.timeout(5000))",
    ctx,
  ) as Promise<unknown>);
  assert.equal((result as { kind: string }).kind, "unavailable");
  assert.match((result as { message: string }).message, /invalid page/);
});

test("renderWorkspaceOptions: supports workerId and filters by ID or alias", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const workspaces = [
    {
      workspaceId: "ws-alpha",
      status: "configured",
      workerId: "worker-1",
      aliases: ["team-a"],
    },
    {
      workspaceId: "ws-beta",
      status: "configured",
      workerId: "worker-2",
      aliases: ["team-b"],
    },
  ];
  const full = vm.runInContext(
    `renderWorkspaceOptions(${JSON.stringify(workspaces)})`,
    ctx,
  ) as string;
  assert.match(full, /worker: worker-1/);
  assert.match(full, /team-a/);
  const byAlias = vm.runInContext(
    `renderWorkspaceOptions(${JSON.stringify(workspaces)}, { query: "TEAM-B" })`,
    ctx,
  ) as string;
  assert.doesNotMatch(byAlias, /value="ws-alpha"/);
  assert.match(byAlias, /value="ws-beta"/);
});

test("renderWorkspaceOptions: preserves deleted workspace as missingId", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const workspaces = [{ workspaceId: "default", status: "configured" }];
  const html = vm.runInContext(
    `renderWorkspaceOptions(${JSON.stringify(workspaces)}, { missingId: "deleted-ws" })`,
    ctx,
  ) as string;
  assert.match(html, /value="deleted-ws">deleted-ws · not in catalog</);
});

test("renderWorkspacePickerField: empty catalog shows distinct notice and hides search", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const html = vm.runInContext(
    `renderWorkspacePickerField({ kind: "empty" })`,
    ctx,
  ) as string;
  assert.match(html, /No workspaces are configured in the catalog/);
  assert.match(html, /data-workspace-search="workspaceId" hidden/);
});

test("renderWorkspacePickerField: unauthorized preserves currentValue in manual input", () => {
  const ctx = makeContext();
  loadPicker(ctx);
  const html = vm.runInContext(
    `renderWorkspacePickerField({ kind: "unauthorized" }, { currentValue: "existing-ws" })`,
    ctx,
  ) as string;
  assert.match(html, /value="existing-ws"/);
});
