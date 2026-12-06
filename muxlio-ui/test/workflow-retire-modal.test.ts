import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";
import { test as regression } from "node:test";

regression("workflow retire modal regression", async () => {
  const workspaceSource = readFileSync(
    new URL("./.generated/workspace.js", import.meta.url),
    "utf8",
  );
  const modalStart = workspaceSource.indexOf("let retireWorkflowResolve");
  assert.ok(modalStart !== -1, "retire workflow modal block must exist");
  const modalEnd = workspaceSource.indexOf("let planModalRequest=0;", modalStart);
  assert.ok(modalEnd !== -1, "expected plan modal anchor after retire modal block");
  const modalSource = workspaceSource.slice(modalStart, modalEnd);

  function makeModal(id: string) {
    return {
      id,
      hidden: true,
      style: {} as Record<string, string>,
      _listeners: {} as Record<string, ((e: unknown) => void)[]>,
      addEventListener(event: string, fn: (e: unknown) => void) {
        (this._listeners[event] = this._listeners[event] || []).push(fn);
      },
      dispatchEvent(event: string, detail = {}) {
        for (const fn of this._listeners[event] || []) fn(detail);
      },
    };
  }

  function makeButton(id: string) {
    return {
      id,
      _listeners: {} as Record<string, (() => void)[]>,
      addEventListener(event: string, fn: () => void) {
        (this._listeners[event] = this._listeners[event] || []).push(fn);
      },
      click() {
        for (const fn of this._listeners["click"] || []) fn();
      },
    };
  }

  function buildContext() {
    const retireModal = makeModal("retireWorkflowModal");
    const unpinModal = makeModal("unpinPlanModal");
    const retireName = { id: "retireWorkflowModalName", textContent: "" };
    const unpinName = { id: "unpinPlanModalName", textContent: "" };
    const keydownListeners: ((e: { key: string; preventDefault: () => void }) => void)[] =
      [];
    const domDocument = {
      getElementById(id: string) {
        if (id === "retireWorkflowModal") return retireModal;
        if (id === "retireWorkflowModalName") return retireName;
        if (id === "retireWorkflowModalCancel") return retireCancel;
        if (id === "retireWorkflowModalConfirm") return retireConfirm;
        if (id === "unpinPlanModal") return unpinModal;
        if (id === "unpinPlanModalName") return unpinName;
        if (id === "unpinPlanModalCancel") return unpinCancel;
        if (id === "unpinPlanModalConfirm") return unpinConfirm;
        return null;
      },
      addEventListener(event: string, fn: (e: { key: string; preventDefault: () => void }) => void) {
        if (event === "keydown") keydownListeners.push(fn);
      },
      _fireKeydown(e: { key: string; preventDefault: () => void }) {
        for (const fn of keydownListeners) fn(e);
      },
    };
    const retireCancel = makeButton("retireWorkflowModalCancel");
    const retireConfirm = makeButton("retireWorkflowModalConfirm");
    const unpinCancel = makeButton("unpinPlanModalCancel");
    const unpinConfirm = makeButton("unpinPlanModalConfirm");
    const ctx = vm.createContext({ document: domDocument });
    vm.runInContext(modalSource, ctx);
    return {
      ctx,
      retireModal,
      unpinModal,
      retireCancel,
      retireConfirm,
      unpinCancel,
      unpinConfirm,
      retireName,
      unpinName,
      domDocument,
    };
  }

  {
    const { ctx, retireModal, retireName } = buildContext();
    const promise = vm.runInContext('openRetireWorkflowModal("Echo workflow")', ctx);
    assert.equal(retireModal.hidden, false);
    assert.equal(retireName.textContent, "Echo workflow");
    const second = vm.runInContext('openRetireWorkflowModal("Other")', ctx);
    assert.equal(await second, false);
    vm.runInContext("closeRetireWorkflowModal(false)", ctx);
    assert.equal(await promise, false);
  }

  {
    const { ctx, retireModal, retireConfirm } = buildContext();
    const promise = vm.runInContext('openRetireWorkflowModal("Plan A")', ctx);
    retireConfirm.click();
    assert.equal(await promise, true);
    assert.equal(retireModal.hidden, true);
  }

  {
    const { ctx, unpinModal, unpinName, unpinConfirm } = buildContext();
    const promise = vm.runInContext('openUnpinPlanModal("Pinned workflow")', ctx);
    assert.equal(unpinModal.hidden, false);
    assert.equal(unpinName.textContent, "Pinned workflow");
    unpinConfirm.click();
    assert.equal(await promise, true);
    assert.equal(unpinModal.hidden, true);
  }
});