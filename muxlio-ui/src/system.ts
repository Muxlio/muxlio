// System configuration: live workspace state, CLI-guided add/remove.
let systemConfigRequest = 0;
let systemConfigPath = "";

async function loadSystemConfig(): Promise<void> {
  const reqId = ++systemConfigRequest;
  const btn = document.getElementById("refreshSystemConfigBtn") as HTMLButtonElement | null;
  if (btn) btn.disabled = true;
  try {
    const [snapshot, catalog] = await Promise.all([
      api("/v1/system/config") as Promise<RuntimeConfigSnapshot>,
      api("/v1/workspaces?limit=200").then(
        (page) => {
          const typed = page as WorkspaceCatalogPage;
          return typed && Array.isArray(typed.workspaces) ? typed : null;
        },
        (err: any) => {
          // 403/401: caller lacks workspaces:read — render config-only view without live status.
          // Other errors (network, 5xx): surface a note rather than silently showing blank badges.
          if (err?.status === 403 || err?.status === 401) return null;
          return { _error: err?.message ?? "unavailable" } as unknown as WorkspaceCatalogPage;
        },
      ) as Promise<WorkspaceCatalogPage | null>,
    ]);
    if (reqId !== systemConfigRequest) return;
    renderSystemConfig(snapshot, catalog);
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

function renderSystemConfig(
  snapshot: RuntimeConfigSnapshot,
  catalog: WorkspaceCatalogPage | null,
): void {
  const summaryEl = document.getElementById("systemSummaryCards");
  const noticeEl = document.getElementById("systemComparisonNotice");
  const contentEl = document.getElementById("systemContent");
  if (!summaryEl || !noticeEl || !contentEl) return;

  systemConfigPath = snapshot.source?.configPath || "";

  const obs = snapshot.observed;
  const eff = snapshot.effective;
  const connected = obs?.connectedWorkers ?? 0;
  const registered = obs?.registeredWorkers ?? 0;

  // Distinguish a catalog fetch error (network/5xx) from an empty-but-ok response.
  const catalogError = catalog && "_error" in catalog ? (catalog as any)._error as string : null;
  const safeCatalog = catalogError ? null : catalog;

  const catalogById = new Map<string, WorkspaceCatalogEntry>(
    (safeCatalog?.workspaces || []).map((e) => [e.workspaceId, e]),
  );
  const workspaceIds = Array.from(
    new Set([
      ...catalogById.keys(),
      ...(eff.workspaces || []).map((w) => w.workspaceId),
    ]),
  ).sort((a, b) => a.localeCompare(b));

  const cards: SummaryCard[] = [
    { label: "Version", value: snapshot.serviceVersion || "unknown" },
    { label: "Uptime", value: fmtDuration((obs?.uptimeSeconds ?? 0) * 1000) },
    {
      label: "Workers online",
      value: `${connected} / ${registered}`,
      tone: connected > 0 ? "green" : registered > 0 ? "amber" : undefined,
    },
    { label: "Workspaces", value: workspaceIds.length },
  ];
  summaryEl.innerHTML = renderSummaryCards(cards);
  noticeEl.innerHTML = catalogError
    ? renderNotice(`Workspace live status unavailable: ${catalogError}`)
    : "";

  const wsRows = workspaceIds.map((id) => {
    const entry = catalogById.get(id);
    const summary = (eff.workspaces || []).find((w) => w.workspaceId === id);
    const rawAliases = entry?.aliases?.length ? entry.aliases : (summary?.aliases || []);
    const aliasText = rawAliases.length
      ? rawAliases.join(", ") + (entry?.aliasesOmitted ? ` (+${entry.aliasesOmitted} more)` : "")
      : "";
    const aliasMarkup = aliasText
      ? renderViewTemplate("system/system-workspace-aliases", [viewValue(esc(aliasText))])
      : "";
    const digest = entry?.digest || summary?.digest
      || (entry?.digestConfigured || summary?.digestConfigured ? "configured" : "");
    const digestDisplay = digest
      ? digest.replace(/^sha256:/, "").slice(0, 16) + "…"
      : "—";
    const state = entry
      ? renderStatusBadge(
          entry.ownerConnected ? "succeeded" : "waiting",
          entry.ownerConnected ? "online" : entry.status || "offline",
        )
      : "";

    // The reserved default workspace is always present and cannot be removed.
    const removeMarkup =
      id === "default"
        ? ""
        : renderViewTemplate("system/system-workspace-remove", [
            viewValue(esc(`muxlio workspace remove ${id}`)),
            viewValue(esc(`muxlio workspace remove ${id}`)),
          ]);

    return componentBody(
      renderViewTemplate("system/system-workspace-row", [
        viewValue(esc(id)),
        viewValue(esc(entry?.workerId || summary?.workerId || "—")),
        viewValue(esc(summary?.path || "—")),
        viewValue(esc(aliasText)),
        viewValue(esc(digestDisplay)),
        viewValue(state),
        viewValue(removeMarkup),
      ]),
    );
  });

  const table = renderDataTable(
    ["ID", "Worker", "Path", "Aliases", "Digest", "State"],
    wsRows,
    {
      operational: true,
      emptyTitle: "No workspace bindings",
      emptyDescription: "Use the Add workspace button to generate the CLI command.",
    },
  );

  contentEl.innerHTML = renderViewTemplate("system/system-workspace-panel", [viewValue(table)]);

  document.getElementById("addWorkspaceBtn")?.addEventListener("click", () => {
    openAddWorkspaceModal();
  });

  // Copy buttons inside the workspace table (remove commands)
  contentEl.querySelectorAll<HTMLButtonElement>("[data-copy]").forEach((btn) => {
    btn.addEventListener("click", () => {
      navigator.clipboard?.writeText(btn.dataset.copy || "").then(() => {
        const original = btn.textContent;
        btn.textContent = "Copied";
        setTimeout(() => { btn.textContent = original; }, 1500);
      });
    });
  });
}

// ── Add workspace modal ───────────────────────────────────────────────────────

function openAddWorkspaceModal() {
  const modal = document.getElementById("addWorkspaceModal") as HTMLElement | null;
  if (!modal) return;
  const output = document.getElementById("addWsOutput") as HTMLElement | null;
  if (output) output.hidden = true;
  modal.hidden = false;
  (document.getElementById("addWsId") as HTMLInputElement | null)?.focus();
}

function closeAddWorkspaceModal() {
  const modal = document.getElementById("addWorkspaceModal") as HTMLElement | null;
  if (modal) modal.hidden = true;
}

function generateAddWorkspaceOutput() {
  const id = (document.getElementById("addWsId") as HTMLInputElement | null)?.value.trim() || "";
  const path = (document.getElementById("addWsPath") as HTMLInputElement | null)?.value.trim() || "";
  const workerId = (document.getElementById("addWsWorkerId") as HTMLInputElement | null)?.value.trim() || "local";
  const aliasRaw = (document.getElementById("addWsAliases") as HTMLInputElement | null)?.value.trim() || "";
  const digest = (document.getElementById("addWsDigest") as HTMLInputElement | null)?.value.trim() || "";

  if (!id || !path) {
    message("Workspace ID and path are required.", true);
    return;
  }

  const aliases = aliasRaw.split(",").map((s) => s.trim()).filter(Boolean);

  // CLI command
  const aliasParts = aliases.map((a) => `--alias ${a}`).join(" ");
  const digestPart = digest ? ` --digest ${digest}` : "";
  const cmd = `muxlio workspace add ${id} ${path} --worker-id ${workerId}${aliases.length ? " " + aliasParts : ""}${digestPart}`;

  // JSON fragment
  const binding: Record<string, unknown> = { workerId, path };
  if (aliases.length) binding.aliases = aliases;
  if (digest) binding.digest = digest;
  const jsonFragment = JSON.stringify({ [id]: binding }, null, 2);

  const cmdEl = document.getElementById("addWsCmdText") as HTMLElement | null;
  const jsonEl = document.getElementById("addWsJsonText") as HTMLElement | null;
  const output = document.getElementById("addWsOutput") as HTMLElement | null;

  if (cmdEl) cmdEl.textContent = cmd;
  if (jsonEl) jsonEl.textContent = jsonFragment;
  if (output) output.hidden = false;
}

document.getElementById("addWorkspaceModalClose")?.addEventListener("click", closeAddWorkspaceModal);
document.getElementById("addWorkspaceModalGenerate")?.addEventListener("click", generateAddWorkspaceOutput);
document.getElementById("addWorkspaceModal")?.addEventListener("click", (e) => {
  if (e.target === e.currentTarget) closeAddWorkspaceModal();
});
document.addEventListener("keydown", (e) => {
  if (e.key !== "Escape") return;
  const modal = document.getElementById("addWorkspaceModal") as HTMLElement | null;
  if (!modal || modal.hidden) return;
  e.preventDefault();
  closeAddWorkspaceModal();
});

document.getElementById("addWsCopyCmd")?.addEventListener("click", () => {
  const text = (document.getElementById("addWsCmdText") as HTMLElement | null)?.textContent || "";
  const btn = document.getElementById("addWsCopyCmd") as HTMLButtonElement | null;
  navigator.clipboard?.writeText(text).then(() => {
    if (btn) { btn.textContent = "Copied"; setTimeout(() => { btn.textContent = "Copy"; }, 1500); }
  });
});
document.getElementById("addWsCopyJson")?.addEventListener("click", () => {
  const text = (document.getElementById("addWsJsonText") as HTMLElement | null)?.textContent || "";
  const btn = document.getElementById("addWsCopyJson") as HTMLButtonElement | null;
  navigator.clipboard?.writeText(text).then(() => {
    if (btn) { btn.textContent = "Copied"; setTimeout(() => { btn.textContent = "Copy"; }, 1500); }
  });
});

// ── Refresh & Restart ─────────────────────────────────────────────────────────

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
    const acceptedAt = accepted?.operation?.acceptedAt;
    const deadline = accepted?.operation?.drainDeadline || "configured drain deadline";
    status.textContent = `Accepted. Draining ${accepted?.activeExecutions ?? 0} active execution(s) with drain deadline ${deadline}; uncertain attempts may need reconciliation. Reconnecting…`;
    let attempts = 0;
    const reconnect = async () => {
      attempts++;
      try {
        const receipt = await api("/v1/system/restart") as any;
        const renewed = (typeof receipt?.newInstancePid === "number" && receipt.newInstancePid !== original)
          || (Boolean(receipt?.updatedAt && acceptedAt) && new Date(receipt.updatedAt).getTime() > new Date(acceptedAt).getTime());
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
