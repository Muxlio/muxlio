// Map declarative canvasEffect objects to trusted data-* attributes on buttons.

function canvasEffectAttributes(
  effect: CanvasEffect,
  buttonId: string,
): Record<string, string> {
  switch (effect.type) {
    case "setState":
      return {
        "data-canvas-action": "setState",
        "data-canvas-state-id": effect.stateId,
        "data-canvas-state-value": JSON.stringify(effect.value),
      };
    case "selectTab":
      return {
        "data-canvas-action": "tab",
        "data-canvas-owner": effect.tabs,
        "data-canvas-target": effect.tabId,
      };
    case "selectPage":
      return {
        "data-canvas-action": "selectPage",
        "data-canvas-page-stack": effect.pageStack,
        "data-canvas-page-id": effect.pageId,
      };
    case "backPage":
      return {
        "data-canvas-action": "backPage",
        "data-canvas-page-stack": effect.pageStack,
      };
    case "clearChartSelection":
      return {
        "data-canvas-action": "clearChart",
        "data-canvas-owner": effect.chartId,
      };
    case "scrollTo":
      return {
        "data-canvas-action": "scrollTo",
        "data-canvas-target": effect.targetId,
      };
    case "focusTab":
      return {
        "data-canvas-action": "focusTab",
        "data-canvas-owner": effect.tabs,
        "data-canvas-target": effect.tabId,
        ...(effect.scrollToId
          ? { "data-canvas-scroll-to": effect.scrollToId }
          : {}),
      };
    default:
      return { "data-canvas-action": "noop", id: buttonId };
  }
}

function renderEffectButtonAttrs(effect: CanvasEffect, buttonId: string): string {
  const attrs = canvasEffectAttributes(effect, buttonId);
  return Object.entries(attrs)
    .map(([k, v]) => k + '="' + componentEscape(v) + '"')
    .join(" ");
}