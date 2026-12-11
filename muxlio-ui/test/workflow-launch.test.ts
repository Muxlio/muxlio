import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";
import test from "node:test";

test("late workflow submission does not navigate after navigation invalidates the dialog", async () => {
  const json = readFileSync(
    new URL("./.generated/json.js", import.meta.url),
    "utf8",
  );
  const source = readFileSync(
    new URL("./.generated/workflow-launch.js", import.meta.url),
    "utf8",
  );

  const identity = readFileSync(
    new URL("./.generated/identity.js", import.meta.url),
    "utf8",
  );

  const workspacePicker = readFileSync(
    new URL("./.generated/components/workspace-picker.js", import.meta.url),
    "utf8",
  );

  let releasePost: (() => void) | undefined;
  const navigated: string[] = [];
  const postStarted = new Promise<void>((resolve) => {
    releasePost = resolve;
  });

  function control(type: string, id = "", value = "") {
    const el: Record<string, unknown> = {
      type,
      id,
      value,
      disabled: false,
      readOnly: false,
      hidden: false,
      textContent: "",
      className: "",
      innerHTML: "",
      options: [{ value: "ws", label: "Workspace" }],
      selectedOptions: [{ disabled: false }],
      selectedIndex: 0,
      setAttribute() {},
      focus() {},
      addEventListener() {},
      closest: () => null,
    };
    if (type === "dialog") {
      el.open = true;
      el.close = () => {
        el.open = false;
      };
      el.querySelector = (selector: string) => controls[selector];
      el.querySelectorAll = () => [];
    }
    return el;
  }

  const controls: Record<string, ReturnType<typeof control>> = {
    "#runWorkflowVersion": control("select", "runWorkflowVersion", "digest"),
    "#runWorkflowEnvironmentProfile": control(
      "select",
      "runWorkflowEnvironmentProfile",
      "",
    ),
    "#runWorkflowWorkspace": control("select", "runWorkflowWorkspace", "ws"),
    "#runWorkflowWorkspaceCatalog": control("label"),
    "#runWorkflowWorkspaceManual": { ...control("label"), hidden: true },
    "#runWorkflowWorkspaceId": control("input"),
    "#runWorkflowInput": control("textarea", "runWorkflowInput", '{"ok":true}'),
    "#runWorkflowInputFields": control("fieldset"),
    "#runWorkflowInputError": control("span", "runWorkflowInputError"),
    "#runWorkflowStatus": control("p", "runWorkflowStatus"),
    "#runWorkflowPreflight": control("div", "runWorkflowPreflight"),
    "#runWorkflowPreflightBtn": control("button", "runWorkflowPreflightBtn"),
    "#runWorkflowSubmitBtn": control("button", "runWorkflowSubmitBtn"),
    "#runWorkflowModal": control("dialog", "runWorkflowModal"),
  };
  controls["#runWorkflowSubmitBtn"].disabled = false;
  controls["#runWorkflowVersion"].value = "digest";
  controls["#runWorkflowWorkspace"].value = "ws";

  const context = vm.createContext({
    document: {
      querySelector(selector: string) {
        return controls[selector] ?? null;
      },
      getElementById() {
        return null;
      },
    },
    CSS: { escape: (s: string) => s.replace(/[^\w-]/g, "\\$&") },
    btoa,
    crypto: {
      getRandomValues(bytes: Uint8Array) {
        bytes.fill(7);
        return bytes;
      },
    },
    esc: String,
    renderNotice: (text: string) => text,
    renderViewTemplate: () => "",
    renderComponent: () => "",
    viewValue: (v: unknown) => String(v ?? ""),
    componentBody: (v: string) => ({ value: v }),
    componentEscape: String,
    renderInputField: () => "",
    currentRoute: () => "/workflows",
    navigateTo(path: string) {
      navigated.push(path);
    },
    uiFetch: async (path: string, init?: RequestInit) => {
      if (path === "/v1/runs" && init?.method === "POST") {
        assert.match(
          (init.headers as Record<string, string>)["Idempotency-Key"],
          /^[A-Za-z0-9_][A-Za-z0-9_-]{15}$/,
        );
        await postStarted;
        return {
          ok: true,
          status: 201,
          json: async () => ({ runId: "late-run" }),
        };
      }
      throw new Error(`unexpected fetch ${path}`);
    },
  });

  vm.runInContext(
    `${json};const MuxlioJson=globalThis.MuxlioJson;\n${identity}\n${workspacePicker}\n${source}`,
    context,
  );

  const submit = vm.runInContext(
    "submitWorkflowRun()",
    context,
  ) as Promise<void>;
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(vm.runInContext("workflowRunBusy", context), "start");

  vm.runInContext("cancelWorkflowRunForNavigation()", context);
  releasePost!();
  await submit;

  assert.deepEqual(navigated, []);
  assert.equal(controls["#runWorkflowModal"].open, false);
});
