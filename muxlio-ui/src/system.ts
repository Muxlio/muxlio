// System configuration inspection: read-only, operator-authorized view of
// effective runtime configuration, provenance, validation, and unapplied changes.
let systemConfigRequest = 0;

function systemPanel(
  title: string,
  subtitle: string,
  badge: string,
  body: string,
): string {
  return renderViewTemplate("system/system-panel", [
    viewValue(esc(title)),
    viewValue(esc(subtitle)),
    viewValue(badge),
    viewValue(body),
  ]);
}

function systemDefinitionList(rows: Array<[string, string | number | null | undefined]>): string {
  const items = rows
    .map(([label, value]) => renderDefinitionRow(label, value ?? "—"))
    .join("");
  return renderViewTemplate("system/system-definition-list", [viewValue(items)]);
}

function systemToneForStatus(status: string): string {
  switch (status) {
    case "valid":
    case "ready":
    case "pass":
    case "in_sync":
    case "ok":
    case "healthy":
    case "loaded":
      return "succeeded";
    case "unapplied_changes":
    case "warn":
    case "degraded":
    case "missing_optional":
    case "unsupported":
    case "unavailable":
      return "waiting";
    case "invalid":
    case "fail":
    case "source_invalid":
    case "source_unavailable":
    case "missing":
    case "unreadable":
    case "invalid_json":
    case "invalid_config":
    case "unhealthy":
      return "failed";
    default:
      return "";
  }
}

async function loadSystemConfig(): Promise<void> {
  const reqId = ++systemConfigRequest;
  const btn = document.getElementById("refreshSystemConfigBtn") as HTMLButtonElement | null;
  if (btn) btn.disabled = true;
  try {
    const snapshot = (await api("/v1/system/config")) as RuntimeConfigSnapshot;
    if (reqId !== systemConfigRequest) return;
    renderSystemConfig(snapshot);
  } catch (err: any) {
    if (reqId !== systemConfigRequest) return;
    const summaryEl = document.getElementById("systemSummaryCards");
    const noticeEl = document.getElementById("systemComparisonNotice");
    const contentEl = document.getElementById("systemContent");
    if (summaryEl) summaryEl.innerHTML = "";
    if (noticeEl) noticeEl.innerHTML = "";
    if (contentEl) {
      const msg =
        err?.status === 401 || err?.status === 403
          ? "Operator authorization is required to inspect runtime configuration."
          : `Unable to load runtime configuration: ${err?.message ?? "unavailable"}`;
      contentEl.innerHTML = renderNotice(msg, { error: true });
    }
  } finally {
    if (btn && reqId === systemConfigRequest) btn.disabled = false;
  }
}

function renderSystemConfig(snapshot: RuntimeConfigSnapshot): void {
  const summaryEl = document.getElementById("systemSummaryCards");
  const noticeEl = document.getElementById("systemComparisonNotice");
  const contentEl = document.getElementById("systemContent");
  if (!summaryEl || !noticeEl || !contentEl) return;

  const eff = snapshot.effective;
  const obs = snapshot.observed;
  const comp = snapshot.comparison;
  const val = snapshot.validation;

  const cards: SummaryCard[] = [
    {
      label: "Service version",
      value: snapshot.serviceVersion || "unknown",
    },
    {
      label: "Deployment mode",
      value: snapshot.deploymentMode,
    },
    {
      label: "Uptime",
      value: fmtDuration((obs?.uptimeSeconds ?? 0) * 1000),
    },
    {
      label: "Observed workers",
      value: `${obs?.connectedWorkers ?? 0} / ${obs?.registeredWorkers ?? 0}`,
    },
    {
      label: "Configuration sync",
      value: comp.unappliedChanges ? "Unapplied changes" : comp.status,
      tone: comp.unappliedChanges
        ? "amber"
        : comp.status === "source_invalid" || comp.status === "source_unavailable"
          ? "red"
          : comp.status === "in_sync"
            ? "green"
            : undefined,
    },
    {
      label: "Static validation",
      value: val.static.status,
      tone:
        val.static.status === "valid"
          ? "green"
          : val.static.status === "invalid"
            ? "red"
            : undefined,
    },
    {
      label: "Runtime checks",
      value: val.runtime.status,
      tone:
        val.runtime.status === "ready"
          ? "green"
          : val.runtime.status === "degraded"
            ? "amber"
            : undefined,
    },
  ];
  summaryEl.innerHTML = renderSummaryCards(cards);

  if (comp.status === "unapplied_changes") {
    noticeEl.innerHTML = renderNotice(
      `${comp.summary} (${comp.changedSections.join(", ")})`,
      { error: false },
    );
  } else if (comp.status === "source_invalid" || comp.status === "source_unavailable") {
    noticeEl.innerHTML = renderNotice(comp.summary, { error: true });
  } else if (comp.status === "unsupported") {
    noticeEl.innerHTML = renderNotice(comp.summary, { error: false });
  } else {
    noticeEl.innerHTML = "";
  }

  const panels: string[] = [];

  // 1. Configuration Source & Provenance
  const src = snapshot.source;
  const sourceRows: Array<[string, string | number]> = [
    ["Deployment mode", src.mode],
    ["Config path", src.configPath || "None (standalone)"],
    ["Path selection", src.configPathSource],
    ["File status", src.fileStatus],
  ];
  if (src.fileError) sourceRows.push(["Source error", src.fileError]);
  const envRows = (src.envOverrides || []).map((ov) =>
    componentBody(
      renderViewTemplate("system/system-env-override-row", [
        viewValue(esc(ov.envVar)),
        viewValue(esc(ov.field)),
        viewValue(renderStatusBadge(ov.applied ? "succeeded" : "", ov.applied ? "applied" : "ignored")),
      ]),
    ),
  );
  const provRows = Object.entries(src.fieldProvenance || {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([field, prov]) =>
      componentBody(
        renderViewTemplate("system/system-provenance-row", [
          viewValue(esc(field)),
          viewValue(esc(prov)),
        ]),
      ),
    );
  panels.push(
    systemPanel(
      "Configuration Source & Provenance",
      "Where effective settings were loaded from and active environment overrides",
      renderStatusBadge(systemToneForStatus(src.fileStatus), src.fileStatus),
      systemDefinitionList(sourceRows) +
        renderDataTable(["Environment variable", "Target field", "Status"], envRows, {
          operational: true,
          emptyTitle: "No environment overrides",
          emptyDescription: "No MUXLIO_* environment overrides were applied.",
        }) +
        renderDataTable(["Field", "Provenance"], provRows, {
          operational: true,
          emptyTitle: "No field provenance recorded",
        }),
    ),
  );

  // 2. Validation (Static vs Runtime Checks)
  const allChecks = [
    ...(val.static.checks || []).map((c) => ({ group: "static", ...c })),
    ...(val.runtime.checks || []).map((c) => ({ group: "runtime", ...c })),
  ];
  const checkRows = allChecks.map((c) =>
    componentBody(
      renderViewTemplate("system/system-check-row", [
        viewValue(esc(c.name)),
        viewValue(esc(`${c.group} · ${c.scope}`)),
        viewValue(renderStatusBadge(systemToneForStatus(c.status), c.status)),
        viewValue(esc(c.message)),
      ]),
    ),
  );
  panels.push(
    systemPanel(
      "Validation & Environment Checks",
      `${val.static.summary} ${val.runtime.summary}`,
      renderStatusBadge(
        systemToneForStatus(val.static.status === "invalid" ? "invalid" : val.runtime.status),
        `static: ${val.static.status} · runtime: ${val.runtime.status}`,
      ),
      renderDataTable(["Check", "Category", "Status", "Details"], checkRows, {
        operational: true,
        emptyTitle: "No validation checks",
      }),
    ),
  );

  // 3. Observed Runtime & Worker State (distinct from static config)
  const observedRows: Array<[string, string | number]> = [
    ["Observed at", obs?.observedAt ? date(obs.observedAt) : "—"],
    ["Registered workers", obs?.registeredWorkers ?? 0],
    ["Connected workers (2m)", obs?.connectedWorkers ?? 0],
    ["Draining workers", obs?.drainingWorkers ?? 0],
    ["Observed worker capacity", obs?.totalCapacity ?? 0],
    ["Active assignments", obs?.activeAssignments ?? 0],
  ];
  const subsystemRows = (obs?.subsystems || []).map((s) =>
    componentBody(
      renderViewTemplate("system/system-check-row", [
        viewValue(esc(s.name)),
        viewValue(esc("subsystem")),
        viewValue(renderStatusBadge(systemToneForStatus(s.status), s.status)),
        viewValue(esc(s.latestFailure || (s.consecutiveFailures ? `${s.consecutiveFailures} failures` : "OK"))),
      ]),
    ),
  );
  panels.push(
    systemPanel(
      "Observed Runtime & Worker State",
      "Live coordinator observations (separate from static startup configuration)",
      renderStatusBadge(
        (obs?.connectedWorkers ?? 0) > 0 ? "succeeded" : "waiting",
        `${obs?.connectedWorkers ?? 0} online`,
      ),
      systemDefinitionList(observedRows) +
        renderDataTable(["Subsystem", "Kind", "Status", "Details"], subsystemRows, {
          operational: true,
          emptyTitle: "No subsystem health readings",
        }),
    ),
  );

  // 4. Coordinator & Capacity Configuration
  const coordRows: Array<[string, string | number]> = [
    ["Listen address", eff.addr || "—"],
    ["Runtime directory", eff.runtimeDir || "—"],
    ["Agent home", eff.agentHome || "Not set"],
    ["Adapters directory", eff.adaptersDir || "—"],
    ["UI directory", eff.uiDir || "—"],
    ["Default workspace", eff.workspace || "None"],
    ["Worker capacity", eff.workerCapacity],
    ["Attempt timeout", eff.effectiveAttemptTimeout],
    ["Shutdown grace period", eff.effectiveShutdownGrace],
    ["Capabilities", eff.capabilities?.length ? eff.capabilities.join(", ") : "None"],
    ["Isolation backends", eff.isolationBackends?.length ? eff.isolationBackends.join(", ") : "Default"],
  ];
  panels.push(
    systemPanel(
      "Coordinator & Capacity",
      "Static runtime locations, timeouts, capabilities, and isolation backends",
      "",
      systemDefinitionList(coordRows),
    ),
  );

  // 5. Workspaces
  const wsRows = (eff.workspaces || []).map((w) =>
    componentBody(
      renderViewTemplate("system/system-workspace-row", [
        viewValue(esc(w.workspaceId)),
        viewValue(esc(w.workerId)),
        viewValue(esc(w.path)),
        viewValue(esc(w.aliases?.length ? w.aliases.join(", ") : "—")),
      ]),
    ),
  );
  panels.push(
    systemPanel(
      "Workspace Identities",
      "Operator-authorized workspace bindings",
      "",
      renderDataTable(["Workspace ID", "Worker", "Path", "Aliases"], wsRows, {
        operational: true,
        emptyTitle: "No workspace bindings",
      }),
    ),
  );

  // 6. Executors & Environment Profiles
  const execRows = (eff.executors || []).map((ex) =>
    componentBody(
      renderViewTemplate("system/system-executor-row", [
        viewValue(esc(ex.name)),
        viewValue(esc(ex.allow == null ? "default" : ex.allow ? "allowed" : "denied")),
        viewValue(esc(ex.timeoutSeconds ? `${ex.timeoutSeconds}s` : "default")),
        viewValue(esc(ex.authorizationMode || "default")),
        viewValue(esc(`env keys: ${ex.envKeys?.length ?? 0}, secret handles: ${ex.secretHandles?.length ?? 0}`)),
      ]),
    ),
  );
  const profRows = (eff.environmentProfiles || []).map((p) =>
    componentBody(
      renderViewTemplate("system/system-check-row", [
        viewValue(esc(p.name)),
        viewValue(esc(p.runtime)),
        viewValue(esc(p.networkMode || "coordinator_only")),
        viewValue(esc(p.allowedCapabilities?.join(", ") || "—")),
      ]),
    ),
  );
  panels.push(
    systemPanel(
      "Executors & Environment Profiles",
      "Allowlisted executor settings and environment profiles (secret values redacted)",
      "",
      renderDataTable(["Executor", "Allow", "Timeout", "Auth mode", "Env / Secrets"], execRows, {
        operational: true,
        emptyTitle: "No custom executor configurations",
      }) +
        renderDataTable(["Profile", "Runtime", "Network", "Allowed capabilities"], profRows, {
          operational: true,
          emptyTitle: "No environment profiles",
        }),
    ),
  );

  // 7. Security, Auth, Admission & MCP (presence-only for credentials)
  const secRows: Array<[string, string | number]> = [
    ["Operator token", eff.auth.tokenConfigured ? `Configured (${eff.auth.tokenSource})` : "Not configured"],
    ["Token file", eff.auth.tokenFileConfigured ? "Configured (contents redacted)" : "Not set"],
    ["Worker token", eff.auth.workerTokenConfigured ? "Configured" : "Not configured"],
    ["Scoped access grants", eff.auth.scopedGrantsCount],
    ["Coordinator TLS", eff.auth.tlsEnabled ? "Enabled" : "Disabled"],
    ["Protected profiles", eff.protectedProfiles.configured ? `${eff.protectedProfiles.count} configured (definitions redacted)` : "None"],
    ["WorkerEnv keys", eff.workerEnv.keys?.length ? eff.workerEnv.keys.join(", ") : "None"],
    ["Admission caps", eff.admission.configured ? `global=${eff.admission.globalCap || "unlimited"}, perRun=${eff.admission.perRunCap || "unlimited"}` : "Default (unlimited)"],
    ["MCP listener", eff.mcp.configured ? eff.mcp.listen || "Configured" : "Disabled"],
    ["MCP TLS", eff.mcp.configured ? (eff.mcp.tlsEnabled ? "Enabled" : "Disabled") : "—"],
    ["MCP token file", eff.mcp.configured ? (eff.mcp.tokenFileConfigured ? "Configured (contents redacted)" : "Not set") : "—"],
  ];
  panels.push(
    systemPanel(
      "Security, Admission & MCP",
      "Credential presence, TLS status, admission limits, and MCP listener settings",
      renderStatusBadge(eff.auth.tokenConfigured ? "succeeded" : "waiting", eff.auth.tokenConfigured ? "token active" : "no token"),
      systemDefinitionList(secRows),
    ),
  );

  contentEl.innerHTML = panels.join("");
}

document.getElementById("refreshSystemConfigBtn")?.addEventListener("click", () => {
  void loadSystemConfig();
});

document.getElementById("restartServiceBtn")?.addEventListener("click", async () => {
  const btn = document.getElementById("restartServiceBtn") as HTMLButtonElement;
  const status = document.getElementById("restartServiceStatus");
  if (!btn || !status) return;
  btn.disabled = true;
  status.textContent = "Requesting graceful restart…";
  try {
    const accepted = await api("/v1/system/restart", { method: "POST" }) as any;
    const original = accepted?.operation?.instancePid;
    const deadline = accepted?.operation?.drainDeadline || "configured drain deadline";
    status.textContent = `Accepted. Draining ${accepted?.activeExecutions ?? 0} active execution(s) with drain deadline ${deadline}; uncertain attempts may need reconciliation. Reconnecting…`;
    let attempts = 0;
    const reconnect = async () => {
      attempts++;
      try {
        const receipt = await api("/v1/system/restart") as any;
        const renewed = typeof receipt?.newInstancePid === "number" && receipt.newInstancePid !== original;
        if (receipt?.status === "ready" && (renewed || typeof receipt.newInstancePid !== "number")) {
          status.textContent = "Restarted and durable execution recovery is ready.";
          await loadSystemConfig();
          btn.disabled = false;
          return;
        }
        if (receipt?.status === "failed") {
          status.textContent = `Restart failed: ${receipt.message || "startup failed"}; reconcile uncertain attempts if needed.`;
          btn.disabled = false;
          return;
        }
        status.textContent = receipt?.status === "recovering"
          ? "New instance connected; recovering durable executions…"
          : `Restart ${receipt?.status || "unknown"}; waiting for the same runtime to recover…`;
      } catch {
        status.textContent = "Service disconnected; waiting for the same runtime to recover…";
      }
      if (attempts < 60) window.setTimeout(() => void reconnect(), 2000);
      else {
        status.textContent = "Restart outcome unknown; inspect service status and the restart receipt, then reconcile uncertain attempts if needed.";
        btn.disabled = false;
      }
    };
    window.setTimeout(() => void reconnect(), 1500);
  } catch (err: any) {
    status.textContent = err?.message || "Restart request failed";
    btn.disabled = false;
  }
});
