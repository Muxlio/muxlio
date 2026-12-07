// Canvas component registry mapping public vocabulary types to trusted renderers.

function formatCanvasAxisValue(
  val: unknown,
  format?: string,
): string {
  if (val === null || val === undefined) return "";
  if (format === "date" || format === "datetime") {
    const d = new Date(String(val));
    if (!Number.isNaN(d.getTime())) {
      if (format === "date") return d.toLocaleDateString();
      return d.toLocaleString(undefined, {
        month: "short",
        day: "numeric",
        hour: "2-digit",
        minute: "2-digit",
      });
    }
  }
  if (format === "number" && typeof val === "number") {
    return val.toLocaleString();
  }
  return String(val);
}

function formatCanvasYValue(val: unknown, format?: string): string {
  const num = Number(val);
  if (format === "percent" && Number.isFinite(num)) {
    return (num * 100).toFixed(1) + "%";
  }
  if (Number.isFinite(num)) return num.toLocaleString();
  return String(val ?? "");
}

function chartRowPointKey(row: Record<string, unknown>, field: string): string {
  const raw = row[field];
  return raw === null || raw === undefined ? "" : String(raw);
}

function renderCanvasStack(
  node: CanvasStackNode,
  context: CanvasRendererContext,
  renderChild: (n: CanvasNode) => ComponentHTML,
): ComponentHTML {
  const gapClass = node.gap ? "canvas-stack--" + node.gap : "canvas-stack--comfortable";
  const renderedChildren = (node.children || [])
    .map((c) => renderChild(c).value)
    .join("");
  return componentBody(
    renderComponent("canvas-stack", {
      id: node.id,
      gapClass,
      children: componentBody(renderedChildren),
    }),
  );
}

function renderCanvasGrid(
  node: CanvasGridNode,
  context: CanvasRendererContext,
  renderChild: (n: CanvasNode) => ComponentHTML,
): ComponentHTML {
  const gapClass = node.gap ? "canvas-grid--" + node.gap : "canvas-grid--comfortable";
  let gridStyle = "";
  if (node.columns === "auto-fit") {
    gridStyle = "grid-template-columns:repeat(auto-fit,minmax(240px,1fr))";
  } else if (typeof node.columns === "number" && node.columns > 0) {
    gridStyle = "grid-template-columns:repeat(" + Math.min(12, Math.max(1, node.columns)) + ",1fr)";
  }
  const renderedChildren = (node.children || [])
    .map((c) => renderChild(c).value)
    .join("");
  return componentBody(
    renderComponent("canvas-grid", {
      id: node.id,
      gridClass: gapClass,
      gridStyle,
      children: componentBody(renderedChildren),
    }),
  );
}

function renderCanvasRow(
  node: CanvasRowNode,
  context: CanvasRendererContext,
  renderChild: (n: CanvasNode) => ComponentHTML,
): ComponentHTML {
  let rowClass = node.gap ? "canvas-row--" + node.gap : "canvas-row--compact";
  if (node.wrap) {
    rowClass += " canvas-row--wrap";
  }
  const renderedChildren = (node.children || [])
    .map((c) => renderChild(c).value)
    .join("");
  return componentBody(
    renderComponent("canvas-row", {
      id: node.id,
      rowClass,
      children: componentBody(renderedChildren),
    }),
  );
}

function renderCanvasSection(
  node: CanvasSectionNode,
  context: CanvasRendererContext,
  renderChild: (n: CanvasNode) => ComponentHTML,
): ComponentHTML {
  const renderedChildren = (node.children || [])
    .map((c) => renderChild(c).value)
    .join("");
  if (node.collapsible === false) {
    return componentBody(
      renderComponent("canvas-section-static", {
        id: node.id,
        title: node.title || "",
        description: node.description || "",
        children: componentBody(renderedChildren),
      }),
    );
  }
  const isCollapsed = context.collapsedSections
    ? context.collapsedSections.has(node.id)
    : !!node.collapsed;
  const openAttr = isCollapsed ? "" : "open";
  return componentBody(
    renderComponent("canvas-section", {
      id: node.id,
      title: node.title || "",
      description: node.description || "",
      openAttr,
      children: componentBody(renderedChildren),
    }),
  );
}

function renderCanvasTabs(
  node: CanvasTabsNode,
  context: CanvasRendererContext,
  renderChild: (n: CanvasNode) => ComponentHTML,
): ComponentHTML {
  const tabs = node.tabs || [];
  const requested =
    (context.activeTabsState && context.activeTabsState.get(node.id)) ||
    node.initial;
  const activeTabId = tabs.some((t) => t.id === requested)
    ? requested
    : tabs.length > 0
      ? tabs[0].id
      : "";

  const renderedButtons = tabs
    .map((t) => {
      const isSelected = t.id === activeTabId;
      return renderComponent("canvas-tab-btn", {
        btnId: "btn-" + node.id + "-" + t.id,
        panelId: "panel-" + node.id + "-" + t.id,
        tabId: t.id,
        ownerId: node.id,
        label: t.label,
        selected: isSelected ? "true" : "false",
        activeClass: isSelected ? "tab-btn--active" : "",
      });
    })
    .join("");

  const renderedPanels = tabs
    .map((t) => {
      const isSelected = t.id === activeTabId;
      const childrenHtml = (t.children || [])
        .map((c) => renderChild(c).value)
        .join("");
      return renderComponent("canvas-tab-panel", {
        panelId: "panel-" + node.id + "-" + t.id,
        btnId: "btn-" + node.id + "-" + t.id,
        hiddenAttr: isSelected ? "" : "hidden",
        children: componentBody(childrenHtml),
      });
    })
    .join("");

  const variant = node.variant === "app" ? "canvas-tabs--app" : "canvas-tabs--inline";
  const sticky =
    node.variant === "app" && node.sticky !== false
      ? "canvas-tabs--sticky"
      : node.sticky
        ? "canvas-tabs--sticky"
        : "";

  return componentBody(
    renderComponent("canvas-tabs", {
      id: node.id,
      variantClass: variant,
      stickyClass: sticky,
      tabButtons: componentBody(renderedButtons),
      tabPanels: componentBody(renderedPanels),
    }),
  );
}

function renderCanvasWhen(
  node: CanvasWhenNode,
  context: CanvasRendererContext,
  renderChild: (n: CanvasNode) => ComponentHTML,
): ComponentHTML {
  if (!evaluateCanvasWhen(node.when, context)) {
    return componentBody("");
  }
  const html = (node.children || []).map((c) => renderChild(c).value).join("");
  return componentBody(html);
}

function renderCanvasWhenCombinator(
  node: CanvasWhenCombinatorNode,
  mode: "all" | "any",
  context: CanvasRendererContext,
  renderChild: (n: CanvasNode) => ComponentHTML,
): ComponentHTML {
  if (!evaluateCanvasWhenList(node.conditions, context, mode)) {
    return componentBody("");
  }
  const html = (node.children || []).map((c) => renderChild(c).value).join("");
  return componentBody(html);
}

const CANVAS_COPY_CELL_MAX = 512;

function canvasCopyCellText(raw: string): string {
  if (raw.length <= CANVAS_COPY_CELL_MAX) return raw;
  return raw.slice(0, CANVAS_COPY_CELL_MAX);
}

function renderMiniSparkBars(values: readonly number[]): string {
  if (!values.length) return "";
  const maxVal = Math.max(0, ...values);
  return values
    .map((v) => {
      const h = maxVal > 0 ? (v / maxVal) * 28 : 0;
      return renderComponent("canvas-spark-bar", {
        colStyle: "height:" + Math.max(2, Math.round(h)) + "px",
        title: String(v),
      });
    })
    .join("");
}

function sparklineNumbersFromCell(
  val: unknown,
  valueField?: string,
): number[] {
  if (!Array.isArray(val)) return [];
  return val
    .map((it) => {
      if (typeof it === "number") return it;
      if (it && typeof it === "object" && valueField) {
        const n = Number((it as Record<string, unknown>)[valueField]);
        return Number.isFinite(n) ? n : 0;
      }
      return 0;
    })
    .filter((n) => Number.isFinite(n));
}

function renderCanvasAction(node: CanvasActionNode): ComponentHTML {
  const variant =
    node.variant === "primary"
      ? "primary"
      : node.variant === "secondary"
        ? "secondary"
        : "ghost";
  return componentBody(
    renderComponent("canvas-action-btn", {
      id: node.id,
      label: node.label,
      variantClass: variant,
      effectAttrs: componentBody(renderEffectButtonAttrs(node.effect, node.id)),
    }),
  );
}

function renderCanvasButtonGroup(node: CanvasButtonGroupNode): ComponentHTML {
  const buttons = (node.actions || [])
    .map((act, i) => {
      const variant =
        act.variant === "primary"
          ? "primary"
          : act.variant === "secondary"
            ? "secondary"
            : "ghost";
      return renderComponent("canvas-action-btn", {
        id: node.id + "-btn-" + i,
        label: act.label,
        variantClass: variant,
        effectAttrs: componentBody(
          renderEffectButtonAttrs(act.effect, node.id + "-btn-" + i),
        ),
      });
    })
    .join("");
  return componentBody(
    renderComponent("canvas-button-group", {
      id: node.id,
      buttons: componentBody(buttons),
    }),
  );
}

function renderCanvasItemList(
  node: CanvasItemListNode,
  context: CanvasRendererContext,
): ComponentHTML {
  const raw = context.resolveData(node.data);
  if (!Array.isArray(raw) || raw.length === 0) {
    return componentBody(
      renderEmptyState(node.title || "List", "No items to display"),
    );
  }
  const bounded = raw.slice(0, 100);
  const cards = bounded
    .map((row: any, idx) => {
      const title =
        node.titleField && row && typeof row === "object"
          ? String(row[node.titleField] ?? "")
          : "Item " + (idx + 1);
      const subtitle =
        node.subtitleField && row && typeof row === "object"
          ? String(row[node.subtitleField] ?? "")
          : "";
      const fields = (node.fields || [])
        .map((f) => {
          const val =
            row && typeof row === "object" ? row[f.field] : undefined;
          let text = val === null || val === undefined ? "—" : String(val);
          if (f.kind === "percent" && typeof val === "number") {
            text = (val * 100).toFixed(1) + "%";
          }
          if (f.kind === "badge") {
            const badgeLabel =
              val === null || val === undefined ? "—" : String(val);
            return renderComponent("canvas-item-field", {
              label: f.label,
              value: componentBody(
                renderComponent("status-badge", {
                  label: badgeLabel,
                  tone: "unknown",
                }),
              ),
            });
          }
          return renderComponent("canvas-item-field", {
            label: f.label,
            value: text,
          });
        })
        .join("");
      return renderComponent("canvas-item-list-card", {
        title: componentEscape(title),
        subtitle: componentEscape(subtitle),
        fields: componentBody(fields),
      });
    })
    .join("");
  const titleBlock = node.title
    ? renderComponent("canvas-item-list-title", { title: node.title })
    : "";
  return componentBody(
    renderComponent("canvas-item-list", {
      id: node.id,
      titleBlock: componentBody(titleBlock),
      items: componentBody(cards),
    }),
  );
}

function renderCanvasProgress(node: CanvasProgressNode): ComponentHTML {
  const max = Math.max(1, node.max ?? 100);
  const value = Math.max(0, Math.min(max, Number(node.value) || 0));
  const pct = (value / max) * 100;
  const display =
    node.format === "percent"
      ? pct.toFixed(0) + "%"
      : value.toLocaleString() + " / " + max.toLocaleString();
  return componentBody(
    renderComponent("canvas-progress", {
      id: node.id,
      label: node.label || "",
      display,
      max: String(max),
      value: String(value),
      pct: pct.toFixed(1),
    }),
  );
}

function renderCanvasTabAction(node: CanvasTabActionNode): ComponentHTML {
  const variant =
    node.variant === "primary"
      ? "primary"
      : node.variant === "secondary"
        ? "secondary"
        : "ghost";
  return componentBody(
    renderComponent("canvas-tab-action", {
      id: node.id,
      label: node.label,
      tabsId: node.tabs,
      tabId: node.tabId,
      variantClass: variant,
    }),
  );
}

function renderCanvasPageStack(
  node: CanvasPageStackNode,
  context: CanvasRendererContext,
  renderChild: (n: CanvasNode) => ComponentHTML,
): ComponentHTML {
  const pages = node.pages || [];
  const requested =
    (context.activePagesState && context.activePagesState.get(node.id)) ||
    node.initial;
  const activePageId = pages.some((p) => p.id === requested)
    ? requested
    : pages[0]?.id;
  const activePage = pages.find((p) => p.id === activePageId);

  let headerHtml = "";
  if (node.showBack) {
    const hist = context.pageHistoryState?.get(node.id) || [];
    if (hist.length > 0) {
      headerHtml = renderComponent("canvas-page-action", {
        id: "back-" + node.id,
        label: "Back",
        action: "backPage",
        pageStack: node.id,
        variantClass: "ghost",
        pageId: "",
      });
    }
  }
  if (activePage?.label) {
    headerHtml += renderComponent("canvas-page-stack-title", {
      title: activePage.label,
    });
  }

  const bodyHtml = activePage
    ? (activePage.children || []).map((c) => renderChild(c).value).join("")
    : renderEmptyState("Pages", "No page content");

  return componentBody(
    renderComponent("canvas-page-stack", {
      id: node.id,
      header: componentBody(headerHtml),
      body: componentBody(bodyHtml),
    }),
  );
}

function renderCanvasPageAction(node: CanvasPageActionNode): ComponentHTML {
  const variant =
    node.variant === "primary"
      ? "primary"
      : node.variant === "secondary"
        ? "secondary"
        : "ghost";
  const action = node.action === "back" ? "backPage" : "selectPage";
  const pageId =
    node.action === "selectPage" && node.pageId ? node.pageId : "";
  return componentBody(
    renderComponent("canvas-page-action", {
      id: node.id,
      label: node.label,
      action,
      pageStack: node.pageStack,
      variantClass: variant,
      pageId,
    }),
  );
}

function renderCanvasDivider(node: CanvasDividerNode): ComponentHTML {
  const spacingClass = node.spacing
    ? "canvas-divider--" + node.spacing
    : "canvas-divider--comfortable";
  return componentBody(
    renderComponent("canvas-divider", {
      id: node.id,
      spacingClass,
    }),
  );
}

function renderCanvasHeading(node: CanvasHeadingNode): ComponentHTML {
  const level = Math.min(6, Math.max(1, node.level || 2));
  return componentBody(
    renderComponent("canvas-heading", {
      id: node.id,
      level,
      text: node.text || "",
    }),
  );
}

function renderCanvasText(node: CanvasTextNode): ComponentHTML {
  const variantClass = node.variant
    ? "canvas-text--" + node.variant
    : "canvas-text--body";
  return componentBody(
    renderComponent("canvas-text", {
      id: node.id,
      variantClass,
      text: node.text || "",
    }),
  );
}

function renderCanvasMarkdown(node: CanvasMarkdownNode): ComponentHTML {
  const rendered = typeof renderMarkdown === "function"
    ? renderMarkdown(node.text)
    : componentEscape(node.text);
  return componentBody(
    renderComponent("canvas-markdown", {
      id: node.id,
      body: componentBody(rendered),
    }),
  );
}

function renderCanvasCode(node: CanvasCodeNode): ComponentHTML {
  return componentBody(
    renderComponent("canvas-code", {
      id: node.id,
      language: node.language ? "language-" + node.language : "",
      code: node.text || "",
    }),
  );
}

function renderCanvasCallout(node: CanvasCalloutNode): ComponentHTML {
  return componentBody(
    renderComponent("canvas-callout", {
      id: node.id,
      tone: node.tone || "info",
      title: node.title || "",
      text: node.text || "",
    }),
  );
}

function renderCanvasMetric(node: CanvasMetricNode): ComponentHTML {
  return componentBody(renderMetricCard(node.label, node.value, node.note || ""));
}

function renderCanvasKeyValue(node: CanvasKeyValueNode): ComponentHTML {
  return componentBody(renderDefinitionRow(node.label, node.value, node.note));
}

function renderCanvasStatus(node: CanvasStatusNode): ComponentHTML {
  return componentBody(
    renderComponent("status-badge", {
      label: node.label,
      tone: node.tone || node.state || "unknown",
    }),
  );
}

function renderCanvasSummary(node: CanvasSummaryNode): ComponentHTML {
  const cards = (node.items || []).map((it) => ({
    label: it.label,
    value: it.value,
    tone: it.tone === "neutral" ? undefined : it.tone,
  }));
  return componentBody(
    renderComponent("canvas-summary", {
      id: node.id,
      items: componentBody(renderSummaryCards(cards)),
    }),
  );
}

function renderCanvasTable(
  node: CanvasTableNode,
  context: CanvasRendererContext,
): ComponentHTML {
  const rawData = context.resolveData(node.data);
  if (!Array.isArray(rawData)) {
    return componentBody(
      renderEmptyState(
        node.title || "Table",
        "Data not yet available or unresolvable",
      ),
    );
  }

  // Local sorting
  const sortInfo =
    node.sortable && context.tableSortState
      ? context.tableSortState.get(node.id)
      : undefined;
  const sorted = sortDataRows(rawData, sortInfo?.field, sortInfo?.direction || "asc");

  // Local paging
  const pageSize = Math.min(100, Math.max(1, node.pageSize || 25));
  const currentPage = (context.tablePageState && context.tablePageState.get(node.id)) || 1;
  const totalRows = sorted.length;
  const pageCount = Math.max(1, Math.ceil(totalRows / pageSize));
  const validPage = Math.min(Math.max(1, currentPage), pageCount);
  const start = (validPage - 1) * pageSize;
  const pageRows = sorted.slice(start, start + pageSize);

  // Headers
  const renderedHeaders = (node.columns || [])
    .map((col) => {
      let sortIndicator = "";
      if (node.sortable) {
        if (sortInfo && sortInfo.field === col.field) {
          sortIndicator = sortInfo.direction === "asc" ? " ▲" : " ▼";
        }
      }
      return renderComponent("canvas-table-header", {
        thClass: node.sortable ? "canvas-th-sortable" : "",
        action: node.sortable ? "sort" : "",
        ownerId: node.id,
        field: col.field,
        label: col.label,
        sortIndicator,
      });
    })
    .join("");

  // Rows
  const renderedRows = pageRows
    .map((row: any, rIdx) => {
      const renderedCells = (node.columns || [])
        .map((col) => {
          const val = row && typeof row === "object" ? row[col.field] : "";
          let formatted = val === null || val === undefined ? "—" : String(val);
          if (col.kind === "percent" && typeof val === "number") {
            formatted = (val * 100).toFixed(1) + "%";
          }
          if (col.kind === "navigate" && col.navigate) {
            const nav = col.navigate;
            const pageId =
              nav.pageIdField && row && typeof row === "object"
                ? String(row[nav.pageIdField] ?? "")
                : nav.pageId || "";
            const label =
              val === null || val === undefined ? "Open" : String(val);
            formatted = renderComponent("canvas-nav-cell-page", {
              pageStack: nav.pageStack,
              pageId,
              label,
            });
          }
          if (col.kind === "tabNavigate" && col.tabNavigate) {
            const nav = col.tabNavigate;
            const tabId =
              nav.tabIdField && row && typeof row === "object"
                ? String(row[nav.tabIdField] ?? "")
                : nav.tabId || "";
            const label =
              val === null || val === undefined ? "Open" : String(val);
            formatted = renderComponent("canvas-nav-cell-tab", {
              tabsId: nav.tabs,
              tabId,
              label,
            });
          }
          if (col.kind === "badge") {
            const label =
              val === null || val === undefined ? "—" : String(val);
            formatted = renderComponent("status-badge", {
              label,
              tone: "unknown",
            });
          }
          if (col.kind === "copy") {
            const copyText = canvasCopyCellText(
              val === null || val === undefined ? "" : String(val),
            );
            formatted = renderComponent("canvas-copy-btn", {
              label: copyText ? "Copy" : "—",
              copyText,
            });
          }
          if (col.kind === "sparkline") {
            const nums = sparklineNumbersFromCell(
              val,
              col.sparkline?.valueField,
            ).slice(0, 32);
            formatted = renderComponent("canvas-table-spark", {
              bars: componentBody(renderMiniSparkBars(nums)),
            });
          }
          const cellContent =
            col.kind === "navigate" ||
            col.kind === "tabNavigate" ||
            col.kind === "badge" ||
            col.kind === "copy" ||
            col.kind === "sparkline"
              ? componentBody(formatted)
              : formatted;
          return renderComponent("canvas-table-cell", {
            cellClass: col.kind ? "canvas-cell--" + col.kind : "",
            content: cellContent,
          });
        })
        .join("");
      let rowNavAttrs = "";
      let rowNavClass = "";
      if (node.rowNavigate && row && typeof row === "object") {
        const pageId = String(row[node.rowNavigate.pageIdField] ?? "");
        if (pageId) {
          rowNavClass = "canvas-row-tr--navigate";
          rowNavAttrs = renderComponent("canvas-attrs-row-page", {
            pageStack: node.rowNavigate.pageStack,
            pageId,
          });
        }
      } else if (node.rowTabNavigate && row && typeof row === "object") {
        const tabId = String(row[node.rowTabNavigate.tabIdField] ?? "");
        if (tabId) {
          rowNavClass = "canvas-row-tr--navigate";
          rowNavAttrs = renderComponent("canvas-attrs-row-tab", {
            tabsId: node.rowTabNavigate.tabs,
            tabId,
          });
        }
      }
      return renderComponent("canvas-table-row", {
        rowIndex: start + rIdx,
        rowNavClass,
        rowNavAttrs: componentBody(rowNavAttrs),
        cells: componentBody(renderedCells),
      });
    })
    .join("");

  // Pager footer
  let footerHtml = "";
  if (pageCount > 1) {
    footerHtml = renderPagination({
      label: node.title || "Table pages",
      summary: "Page " + validPage + " of " + pageCount + " · " + totalRows + " rows",
      previous: {
        attributes: {
          "data-canvas-action": "page",
          "data-canvas-owner": node.id,
          "data-canvas-page": String(validPage - 1),
        },
        disabled: validPage <= 1,
      },
      next: {
        attributes: {
          "data-canvas-action": "page",
          "data-canvas-owner": node.id,
          "data-canvas-page": String(validPage + 1),
        },
        disabled: validPage >= pageCount,
      },
    });
  }

  return componentBody(
    renderComponent("canvas-table", {
      id: node.id,
      title: node.title || "Data Table",
      searchControl: "",
      headers: componentBody(renderedHeaders),
      rows: componentBody(renderedRows),
      footer: componentBody(footerHtml),
    }),
  );
}

function renderCanvasJson(
  node: CanvasJsonNode,
  context: CanvasRendererContext,
): ComponentHTML {
  // The schema types json `data` as arbitrary inline JSON, not a dataRef.
  const rawData = node.data;
  let panelHtml = "";
  if (typeof MuxlioJson !== "undefined" && typeof MuxlioJson.jsonPanelFromValue === "function") {
    const panel = MuxlioJson.jsonPanelFromValue(rawData, componentEscape, {
      title: node.title || "JSON Document",
      statePath: "canvas:" + node.id,
      ...(node.collapsed ? { openDepth: 0 } : {}),
    });
    panelHtml = panel.html;
  } else {
    panelHtml = renderComponent("canvas-code", {
      id: "raw-" + node.id,
      language: "json",
      code: JSON.stringify(rawData ?? null, null, 2),
    });
  }
  return componentBody(panelHtml);
}

function renderCanvasBarChart(
  node: CanvasBarChartNode,
  context: CanvasRendererContext,
): ComponentHTML {
  const rawData = context.resolveData(node.data);
  if (!Array.isArray(rawData) || rawData.length === 0) {
    return componentBody(
      renderEmptyState(node.title || "Chart", "No chart data available"),
    );
  }

  // Bound chart points to 2,000 max
  const bounded = rawData.slice(0, 2000);
  const selectedKey = context.selectedPointState
    ? context.selectedPointState.get(node.id)
    : node.selectedKey;

  const numericVals = bounded.map((it: any) => {
    const v = it && typeof it === "object" ? Number(it[node.valueField]) : 0;
    return Number.isFinite(v) ? v : 0;
  });
  // Percent values share a fixed 0–1 scale; other values scale to the largest.
  const maxVal =
    node.format === "percent"
      ? Math.max(1, ...numericVals)
      : Math.max(0, ...numericVals);

  const renderedBars = bounded
    .map((it: any) => {
      const label = it && typeof it === "object" ? String(it[node.categoryField] ?? "") : "";
      const rawVal = it && typeof it === "object" ? it[node.valueField] : 0;
      const numVal = Number(rawVal);
      const val = Number.isFinite(numVal) ? numVal : 0;
      const pct =
        maxVal > 0 && val > 0
          ? Math.max(1, Math.min(100, (val / maxVal) * 100))
          : 0;
      let displayVal = String(rawVal);
      if (node.format === "percent" && Number.isFinite(numVal)) {
        displayVal = (numVal * 100).toFixed(1) + "%";
      }

      const isSelected = selectedKey === label;
      const barStyle = "width:" + pct.toFixed(1) + "%;background:var(--teal)";

      return renderComponent("canvas-bar-item", {
        ownerId: node.id,
        pointKey: label,
        label,
        val: displayVal,
        barStyle,
        selectedClass: isSelected ? "canvas-bar-row--selected" : "",
      });
    })
    .join("");

  return componentBody(
    renderComponent("canvas-bar-chart", {
      id: node.id,
      title: node.title || "",
      bars: componentBody(renderedBars),
    }),
  );
}

function renderCanvasSparkline(
  node: CanvasSparklineNode,
  context: CanvasRendererContext,
): ComponentHTML {
  const rawData = context.resolveData(node.data);
  if (!Array.isArray(rawData) || rawData.length === 0) {
    return componentBody(
      renderEmptyState(node.title || "Sparkline", "No data points"),
    );
  }

  const capped = rawData.slice(0, 200);
  const stride = capped.length > 64 ? Math.ceil(capped.length / 64) : 1;
  const bounded: unknown[] = [];
  for (let i = 0; i < capped.length; i += stride) {
    bounded.push(capped[i]);
  }
  const values = bounded.map((it: any) => {
    if (typeof it === "number") return it;
    if (it && typeof it === "object" && node.valueField) {
      const v = Number(it[node.valueField]);
      return Number.isFinite(v) ? v : 0;
    }
    return 0;
  });
  const maxVal = Math.max(0, ...values);

  const renderedBars = values
    .map((v, i) => {
      const h = maxVal > 0 ? (v / maxVal) * 40 : 0;
      const label = (node.labelField && bounded[i] && (bounded[i] as any)[node.labelField]) || String(i + 1);
      const colStyle = "height:" + Math.max(2, Math.round(h)) + "px";
      const title = label + ": " + v;
      return renderComponent("canvas-spark-bar", {
        colStyle,
        title,
      });
    })
    .join("");

  let labelsHtml = "";
  if (node.labelField && bounded.length > 1) {
    const step = Math.max(1, Math.floor(bounded.length / 8));
    const parts: string[] = [];
    for (let i = 0; i < bounded.length; i += step) {
      const raw = (bounded[i] as any)?.[node.labelField];
      parts.push(
        renderComponent("canvas-spark-xlabel", {
          text: formatCanvasAxisValue(raw, "datetime"),
        }),
      );
    }
    labelsHtml = parts.join("");
  }

  return componentBody(
    renderComponent("canvas-sparkline", {
      id: node.id,
      title: node.title || "",
      ariaLabel: node.title || "Trend",
      bars: componentBody(renderedBars),
      labels: componentBody(labelsHtml),
    }),
  );
}

function renderCanvasLineChart(
  node: CanvasLineChartNode,
  context: CanvasRendererContext,
): ComponentHTML {
  const rawData = context.resolveData(node.data);
  if (!Array.isArray(rawData) || rawData.length === 0) {
    return componentBody(
      renderEmptyState(node.title || "Chart", "No chart data available"),
    );
  }

  const bounded = rawData.slice(0, 2000);
  const selectedKey = context.selectedPointState
    ? context.selectedPointState.get(node.id)
    : node.selectedKey;

  const points = bounded
    .map((it: any) => {
      if (!it || typeof it !== "object") return null;
      const y = Number(it[node.yField]);
      if (!Number.isFinite(y)) return null;
      const xKey = chartRowPointKey(it, node.xField);
      return { xKey, y, row: it };
    })
    .filter(Boolean) as Array<{ xKey: string; y: number; row: any }>;

  if (points.length === 0) {
    return componentBody(
      renderEmptyState(node.title || "Chart", "No numeric series data"),
    );
  }

  const width = 640;
  const height = 220;
  const padL = 52;
  const padR = 16;
  const padT = 16;
  const padB = 28;
  const plotW = width - padL - padR;
  const plotH = height - padT - padB;
  const minY = Math.min(...points.map((p) => p.y));
  const maxY = Math.max(...points.map((p) => p.y));
  const ySpan = maxY - minY || 1;

  const coords = points.map((p, i) => {
    const x =
      points.length === 1
        ? padL + plotW / 2
        : padL + (i / (points.length - 1)) * plotW;
    const y = padT + plotH - ((p.y - minY) / ySpan) * plotH;
    return { ...p, x, y };
  });

  const polyline = coords.map((p) => p.x.toFixed(1) + "," + p.y.toFixed(1)).join(" ");

  const yTickCount = 5;
  const yTicks: string[] = [];
  for (let i = 0; i < yTickCount; i++) {
    const frac = i / (yTickCount - 1);
    const yVal = maxY - frac * ySpan;
    const yPx = padT + frac * plotH;
    yTicks.push(
      renderComponent("canvas-line-ytick", {
        x: String(padL - 6),
        y: (yPx + 4).toFixed(1),
        text: formatCanvasYValue(yVal, node.yFormat),
      }),
    );
  }

  const dots = coords
    .map((p) => {
      const xLabel = formatCanvasAxisValue(p.row[node.xField], node.xFormat);
      const yLabel = formatCanvasYValue(p.row[node.yField], node.yFormat);
      const selectedClass =
        selectedKey === p.xKey
          ? renderComponent("canvas-line-point-selected-class", {})
          : "";
      return renderComponent("canvas-line-point", {
        cx: p.x.toFixed(1),
        cy: p.y.toFixed(1),
        selectedClass,
        ownerId: node.id,
        pointKey: p.xKey,
        title: xLabel + ": " + yLabel,
      });
    })
    .join("");

  const svg = renderComponent("canvas-line-svg", {
    viewBox: "0 0 " + width + " " + height,
    yTicks: componentBody(yTicks.join("")),
    points: polyline,
    dots: componentBody(dots),
  });

  const labelCount = Math.min(6, coords.length);
  const xLabels: string[] = [];
  for (let i = 0; i < labelCount; i++) {
    const idx =
      labelCount === 1
        ? 0
        : Math.round((i / (labelCount - 1)) * (coords.length - 1));
    const p = coords[idx];
    xLabels.push(
      renderComponent("canvas-line-xlabel", {
        text: formatCanvasAxisValue(p.row[node.xField], node.xFormat),
      }),
    );
  }

  return componentBody(
    renderComponent("canvas-line-chart", {
      id: node.id,
      title: node.title || "",
      ariaLabel: node.title || "Line chart",
      svg: componentBody(svg),
      xLabels: componentBody(xLabels.join("")),
    }),
  );
}

function renderCanvasSelect(
  node: CanvasControlSelect,
  context: CanvasRendererContext,
): ComponentHTML {
  const currentVal =
    context.state.get(node.id) !== undefined
      ? context.state.get(node.id)
      : node.initial !== undefined
        ? node.initial
        : "";

  const optionsHtml = (node.options || [])
    .map((opt) => {
      const isSelected = String(opt.value) === String(currentVal);
      return renderComponent("canvas-select-option", {
        value: opt.value,
        label: opt.label,
        selectedAttr: isSelected ? "selected" : "",
      });
    })
    .join("");

  return componentBody(
    renderComponent("canvas-control-select", {
      id: "ctrl-" + node.id,
      label: node.label,
      stateId: node.id,
      options: componentBody(optionsHtml),
    }),
  );
}

function renderCanvasToggle(
  node: CanvasControlToggle,
  context: CanvasRendererContext,
): ComponentHTML {
  const currentVal =
    context.state.get(node.id) !== undefined
      ? Boolean(context.state.get(node.id))
      : Boolean(node.initial);

  return componentBody(
    renderComponent("canvas-control-toggle", {
      id: "ctrl-" + node.id,
      label: node.label,
      stateId: node.id,
      checkedAttr: currentVal ? "checked" : "",
    }),
  );
}

function renderCanvasSearch(
  node: CanvasControlSearch,
  context: CanvasRendererContext,
): ComponentHTML {
  const currentVal =
    context.state.get(node.id) !== undefined
      ? String(context.state.get(node.id))
      : node.initial || "";

  return componentBody(
    renderComponent("canvas-control-search", {
      id: "ctrl-" + node.id,
      label: node.label || "",
      placeholder: node.placeholder || "Search...",
      stateId: node.id,
      value: currentVal,
    }),
  );
}

function renderCanvasLink(node: CanvasLinkNode): ComponentHTML {
  const desc = node.description
    ? renderComponent("canvas-external-link-desc", {
        description: node.description,
      })
    : "";
  const linkClass =
    node.variant === "button"
      ? "btn canvas-external-link-btn"
      : "canvas-external-link";
  return componentBody(
    renderComponent("canvas-external-link", {
      id: node.id,
      linkClass,
      href: node.href,
      label: node.label,
      descriptionBlock: componentBody(desc),
    }),
  );
}

const CANVAS_IMAGE_MIMES = new Set([
  "image/png",
  "image/jpeg",
  "image/jpg",
  "image/webp",
  "image/gif",
]);

function renderCanvasImage(
  node: CanvasImageNode,
  context: CanvasRendererContext,
): ComponentHTML {
  const sibling = context.siblingOutputs?.[node.port];
  const mime = sibling?.mime?.split(";")[0]?.toLowerCase() || "";
  if (!sibling?.digest || !CANVAS_IMAGE_MIMES.has(mime)) {
    return componentBody(
      renderEmptyState(node.alt || "Image", "Image artifact is not available"),
    );
  }
  const styles: string[] = [];
  if (node.maxWidth) styles.push("max-width:" + node.maxWidth + "px");
  if (node.maxHeight) styles.push("max-height:" + node.maxHeight + "px");
  return componentBody(
    renderComponent("canvas-image", {
      id: node.id,
      digest: sibling.digest,
      alt: node.alt,
      imgStyle: styles.join(";"),
    }),
  );
}

function renderCanvasArtifactLink(
  node: CanvasArtifactLinkNode,
  context: CanvasRendererContext,
): ComponentHTML {
  let href = "#";
  if (context.runId && context.activationId && node.port) {
    href =
      "/artifacts/view/" +
      encodeURIComponent(context.runId) +
      "/" +
      encodeURIComponent(context.activationId) +
      "/" +
      encodeURIComponent(node.port);
  }
  return componentBody(
    renderComponent("canvas-artifact-link", {
      id: node.id,
      href,
      label: node.label,
      description: node.description || "",
    }),
  );
}
