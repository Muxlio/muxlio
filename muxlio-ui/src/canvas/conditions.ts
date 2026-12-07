// Declarative visibility predicates (safe alternative to embedded scripts).

function evaluateCanvasWhen(
  when: CanvasWhenMatch,
  context: CanvasRendererContext,
): boolean {
  if (when.tabActive) {
    const active = context.activeTabsState?.get(when.tabActive.tabs);
    return active === when.tabActive.tabId;
  }
  if (when.chartSelected) {
    return (
      context.selectedPointState?.has(when.chartSelected) === true
    );
  }
  if (when.stateId) {
    const v = context.state.get(when.stateId);
    if (when.equals !== undefined) {
      return String(v) === String(when.equals);
    }
    if (when.notEquals !== undefined) {
      return String(v) !== String(when.notEquals);
    }
    if (when.truthy === false) return !v;
    return Boolean(v);
  }
  return false;
}

function evaluateCanvasWhenList(
  conditions: readonly CanvasWhenMatch[] | undefined,
  context: CanvasRendererContext,
  mode: "all" | "any",
): boolean {
  const list = conditions || [];
  if (list.length === 0) return false;
  if (mode === "all") {
    return list.every((when) => evaluateCanvasWhen(when, context));
  }
  return list.some((when) => evaluateCanvasWhen(when, context));
}